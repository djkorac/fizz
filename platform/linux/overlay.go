//go:build linux

package linux

import (
	"fmt"
	"image"
	"log/slog"
	"sync"

	"fizz/engine"
	"fizz/render"
	"fizz/types"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/composite"
	"github.com/jezek/xgb/shape"
	"github.com/jezek/xgb/shm"
	"github.com/jezek/xgb/xproto"
	"golang.org/x/sys/unix"
)

const (
	// parallelThreshold is the minimum number of particles to use parallel rendering.
	parallelThreshold = 8

	numBuffers     = 2
	colorDepthARGB = 32
	x11PropFormat  = 32
)

// X11Overlay implements the Overlay interface using X11.
type X11Overlay struct {
	conn     *xgb.Conn
	screen   *xproto.ScreenInfo
	window   xproto.Window
	gc       xproto.Gcontext
	pixmap   xproto.Pixmap // Back buffer for double buffering
	colormap xproto.Colormap
	visual   xproto.Visualid
	depth    byte

	posX   int
	posY   int
	width  int
	height int

	// Pre-allocated buffers to avoid allocations per frame
	clearBuf []byte
	compBuf  []byte // Compositing buffer for Draw()
	chunkBuf []byte // Reusable buffer for putSubImageChunked

	// MIT-SHM shared memory for zero-copy transfers
	// Note: SysV segments are marked IPC_RMID immediately after attach,
	// so they auto-cleanup on process exit/crash (no need to track IDs)
	shmEnabled bool
	shmSize    int // Size of shared memory segment

	// Double-buffered SHM segments to avoid race condition:
	// We write to one buffer while X server reads from the other
	shmSegs       [2]shm.Seg // X11 SHM segment IDs
	shmDatas      [2][]byte  // Mapped memory slices
	shmCurrentBuf int        // Which buffer to write to (0 or 1)

	shmClearSeg  shm.Seg // Separate segment for clearing
	shmClearData []byte

	// Parallel rendering support
	pool     *render.WorkerPool
	renderer *render.TiledRenderer

	// Dirty rectangle tracking
	shmBufDirty [2][]bool // per-SHM-buffer dirty state (double-buffered)
	pixmapDirty []bool    // non-SHM pixmap dirty state
	frameDirty  []bool    // scratch: tiles with particles this frame
	mergeDirty  []bool    // scratch: union of bufDirty and frameDirty

	mu     sync.Mutex
	quit   chan struct{}
	closed bool
}

// NewX11Overlay creates a new X11 overlay.
func NewX11Overlay() *X11Overlay {
	return &X11Overlay{
		quit: make(chan struct{}),
	}
}

// Init initializes the X11 overlay window at the specified position.
func (o *X11Overlay) Init(x, y, width, height int) error {
	if width <= 0 || height <= 0 {
		return fmt.Errorf("invalid dimensions: width=%d, height=%d", width, height)
	}

	o.posX = x
	o.posY = y
	o.width = width
	o.height = height

	// Connect to X server
	conn, err := xgb.NewConn()
	if err != nil {
		return fmt.Errorf("failed to connect to X server: %w", err)
	}
	o.conn = conn

	// Check for Composite extension (required for ARGB visuals on many X11 setups)
	if err := composite.Init(conn); err != nil {
		o.conn.Close()
		o.conn = nil
		return fmt.Errorf("composite extension not available (required for transparency): %w", err)
	}

	// Initialize shape extension
	if err := shape.Init(conn); err != nil {
		o.conn.Close()
		o.conn = nil
		return fmt.Errorf("failed to init shape extension: %w", err)
	}

	// Get screen info
	setup := xproto.Setup(conn)
	o.screen = setup.DefaultScreen(conn)

	// Find 32-bit ARGB visual
	visual, depth, err := o.findARGBVisual()
	if err != nil {
		o.conn.Close()
		o.conn = nil
		return err
	}
	o.visual = visual
	o.depth = depth

	// Create colormap for 32-bit visual
	colormapId, _ := xproto.NewColormapId(conn)
	o.colormap = colormapId
	xproto.CreateColormap(conn, xproto.ColormapAllocNone, o.colormap,
		o.screen.Root, o.visual)

	// Create window at the correct position
	windowId, _ := xproto.NewWindowId(conn)
	o.window = windowId
	mask := uint32(
		xproto.CwBackPixel |
			xproto.CwBorderPixel |
			xproto.CwOverrideRedirect |
			xproto.CwColormap,
	)
	values := []uint32{
		0, // BackPixel (transparent)
		0, // BorderPixel
		1, // OverrideRedirect (bypass WM)
		uint32(o.colormap),
	}

	xproto.CreateWindow(conn, o.depth, o.window, o.screen.Root,
		int16(x), int16(y), uint16(width), uint16(height), 0,
		xproto.WindowClassInputOutput, o.visual, mask, values)

	// Set window type and state atoms for proper behavior
	o.setWindowProperties()

	// Create GC
	gcId, _ := xproto.NewGcontextId(conn)
	o.gc = gcId
	xproto.CreateGC(conn, o.gc, xproto.Drawable(o.window), 0, nil)

	// Create pixmap for double buffering
	pixmapId, _ := xproto.NewPixmapId(conn)
	o.pixmap = pixmapId
	xproto.CreatePixmap(conn, o.depth, o.pixmap,
		xproto.Drawable(o.window), uint16(width), uint16(height))

	// Try to initialize MIT-SHM for zero-copy image transfers
	o.initSHM(width, height)

	// Initialize worker pool and tiled renderer for parallel rendering
	o.pool = render.NewWorkerPool()
	o.pool.Start()
	o.renderer = render.NewTiledRenderer(width, height, o.pool)

	// Allocate dirty tracking slices
	totalTiles := o.renderer.TotalTiles()
	o.frameDirty = make([]bool, totalTiles)
	o.mergeDirty = make([]bool, totalTiles)
	if o.shmEnabled {
		o.shmBufDirty[0] = make([]bool, totalTiles)
		o.shmBufDirty[1] = make([]bool, totalTiles)
	} else {
		o.pixmapDirty = make([]bool, totalTiles)
	}

	if !o.shmEnabled {
		// Fallback: Pre-allocate clear buffer (sized for chunk height).
		// maxPixelsPerChunk limits PutImage data to ~128KB per request
		// (32768 pixels * 4 bytes/pixel), staying within X11's max request size.
		const maxPixelsPerChunk = 32768
		chunkHeight := maxPixelsPerChunk / width
		if chunkHeight < 1 {
			chunkHeight = 1
		}
		if chunkHeight > height {
			chunkHeight = height
		}
		o.clearBuf = make([]byte, width*chunkHeight*4)
		o.chunkBuf = make([]byte, width*chunkHeight*4)

		// Pre-allocate compositing buffer for full screen
		o.compBuf = make([]byte, width*height*4)
	}

	// Set empty input region (click-through)
	shape.Rectangles(conn, shape.SoSet, shape.SkInput, 0,
		o.window, 0, 0, nil)

	// Map window
	xproto.MapWindow(conn, o.window)

	// Sync to ensure window is created
	o.conn.Sync()

	return nil
}

// findARGBVisual finds a 32-bit ARGB visual.
func (o *X11Overlay) findARGBVisual() (xproto.Visualid, byte, error) {
	for _, depth := range o.screen.AllowedDepths {
		if depth.Depth == colorDepthARGB {
			for _, visual := range depth.Visuals {
				if visual.Class == xproto.VisualClassTrueColor {
					return visual.VisualId, depth.Depth, nil
				}
			}
		}
	}
	return 0, 0, fmt.Errorf("no 32-bit ARGB visual found")
}

// initSHM initializes MIT-SHM shared memory for zero-copy image transfers.
func (o *X11Overlay) initSHM(width, height int) {
	// Initialize SHM extension
	if err := shm.Init(o.conn); err != nil {
		return // SHM not available
	}

	// Query SHM to verify it's working
	_, err := shm.QueryVersion(o.conn).Reply()
	if err != nil {
		return
	}

	// Calculate buffer size for full screen BGRA
	bufSize := width * height * render.BytesPerPixel
	o.shmSize = bufSize

	// Create two SHM segments for double-buffering compositing
	// This prevents race conditions: we write to one buffer while X reads from the other
	for i := 0; i < 2; i++ {
		shmId, err := unix.SysvShmGet(unix.IPC_PRIVATE, bufSize, unix.IPC_CREAT|0600) //nolint:mnd
		if err != nil {
			o.cleanupSHM()
			return
		}

		data, err := unix.SysvShmAttach(shmId, 0, 0)
		if err != nil {
			unix.SysvShmCtl(shmId, unix.IPC_RMID, nil)
			o.cleanupSHM()
			return
		}

		seg, err := shm.NewSegId(o.conn)
		if err != nil {
			unix.SysvShmDetach(data)
			unix.SysvShmCtl(shmId, unix.IPC_RMID, nil)
			o.cleanupSHM()
			return
		}

		shm.Attach(o.conn, seg, uint32(shmId), false)
		// Mark segment for destruction immediately - auto-cleans on process crash
		unix.SysvShmCtl(shmId, unix.IPC_RMID, nil)

		o.shmSegs[i] = seg
		o.shmDatas[i] = data
	}

	// Create separate SHM segment for clearing (pre-zeroed)
	clearShmId, err := unix.SysvShmGet(unix.IPC_PRIVATE, bufSize, unix.IPC_CREAT|0600) //nolint:mnd
	if err != nil {
		o.cleanupSHM()
		return
	}

	clearData, err := unix.SysvShmAttach(clearShmId, 0, 0)
	if err != nil {
		unix.SysvShmCtl(clearShmId, unix.IPC_RMID, nil)
		o.cleanupSHM()
		return
	}

	// Zero the clear buffer (done once at init)
	clear(clearData)

	clearSeg, err := shm.NewSegId(o.conn)
	if err != nil {
		unix.SysvShmDetach(clearData)
		unix.SysvShmCtl(clearShmId, unix.IPC_RMID, nil)
		o.cleanupSHM()
		return
	}

	// Set struct fields only after all operations that can fail have succeeded
	// to avoid double-detach in cleanupSHM() error paths
	o.shmClearData = clearData
	o.shmClearSeg = clearSeg
	shm.Attach(o.conn, clearSeg, uint32(clearShmId), false)

	// Mark clear segment for destruction immediately
	unix.SysvShmCtl(clearShmId, unix.IPC_RMID, nil)

	// Start with buffer 0
	o.shmCurrentBuf = 0

	o.shmEnabled = true
}

// cleanupSHM releases SHM resources
// Note: Segments are already marked IPC_RMID at creation, so they auto-cleanup
// when all processes detach. We just need to detach here.
func (o *X11Overlay) cleanupSHM() {
	// Detach X11 SHM segments first (requires valid connection)
	// If the X server crashed or disconnected, these calls will fail with broken pipe,
	// but we ignore errors since we're cleaning up anyway and the kernel will
	// reclaim resources when the process exits.
	for i := 0; i < 2; i++ {
		if o.shmSegs[i] != 0 && o.conn != nil {
			shm.Detach(o.conn, o.shmSegs[i])
			o.shmSegs[i] = 0
		}
	}
	if o.shmClearSeg != 0 && o.conn != nil {
		shm.Detach(o.conn, o.shmClearSeg)
		o.shmClearSeg = 0
	}

	// Detach local SysV SHM mappings (always succeeds, independent of X server)
	for i := 0; i < 2; i++ {
		if o.shmDatas[i] != nil {
			unix.SysvShmDetach(o.shmDatas[i])
			o.shmDatas[i] = nil
		}
	}
	if o.shmClearData != nil {
		unix.SysvShmDetach(o.shmClearData)
		o.shmClearData = nil
	}
	o.shmEnabled = false
}

// shmWriteBuf returns the SHM segment currently being written to.
func (o *X11Overlay) shmWriteBuf() []byte {
	return o.shmDatas[o.shmCurrentBuf][:o.shmSize]
}

// setWindowProperties sets X11 atoms for proper window behavior.
func (o *X11Overlay) setWindowProperties() {
	// Get atoms
	atomNetWmWindowType := o.internAtom("_NET_WM_WINDOW_TYPE")
	atomNetWmWindowTypeNotification := o.internAtom("_NET_WM_WINDOW_TYPE_NOTIFICATION")
	atomNetWmState := o.internAtom("_NET_WM_STATE")
	atomNetWmStateAbove := o.internAtom("_NET_WM_STATE_ABOVE")
	atomNetWmStateSticky := o.internAtom("_NET_WM_STATE_STICKY")
	atomNetWmStateSkipTaskbar := o.internAtom("_NET_WM_STATE_SKIP_TASKBAR")
	atomNetWmStateSkipPager := o.internAtom("_NET_WM_STATE_SKIP_PAGER")

	// Set window type to notification (transient overlay, appears above fullscreen apps)
	// DOCK can be forced to bottom on some DEs (GNOME/KDE)
	xproto.ChangeProperty(o.conn, xproto.PropModeReplace, o.window,
		atomNetWmWindowType, xproto.AtomAtom, x11PropFormat, 1,
		uint32ToBytes(uint32(atomNetWmWindowTypeNotification)))

	// Set state: above (always on top), sticky (all workspaces), skip taskbar/pager
	wmStates := []uint32{
		uint32(atomNetWmStateAbove),
		uint32(atomNetWmStateSticky),
		uint32(atomNetWmStateSkipTaskbar),
		uint32(atomNetWmStateSkipPager),
	}
	xproto.ChangeProperty(o.conn, xproto.PropModeReplace, o.window,
		atomNetWmState, xproto.AtomAtom, x11PropFormat, uint32(len(wmStates)),
		uint32SliceToBytes(wmStates))
}

// internAtom gets or creates an X11 atom.
func (o *X11Overlay) internAtom(name string) xproto.Atom {
	reply, err := xproto.InternAtom(o.conn, false, uint16(len(name)), name).Reply()
	if err != nil {
		slog.Error("failed to intern X11 atom", "atom", name, "error", err)
		return 0
	}
	return reply.Atom
}

// Draw renders particles to the overlay using double buffering with proper alpha compositing.
func (o *X11Overlay) Draw(particles []*engine.Particle, images map[types.EmojiID]*image.RGBA) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.closed || o.conn == nil {
		return
	}

	if o.shmEnabled {
		// SHM path with double-buffering: write to current buffer while X reads from previous
		currentSeg := o.shmSegs[o.shmCurrentBuf]
		bufDirty := o.shmBufDirty[o.shmCurrentBuf]

		if len(particles) == 0 {
			// Clear only previously dirty tiles in this buffer
			o.renderer.ClearDirtyRegion(o.shmWriteBuf(), o.width, bufDirty)

			// Upload only the dirty bounding box
			bx, by, bw, bh := o.renderer.DirtyBounds(bufDirty)
			if bw > 0 && bh > 0 {
				shm.PutImage(o.conn, xproto.Drawable(o.pixmap), o.gc,
					uint16(o.width), uint16(o.height),
					uint16(bx), uint16(by), uint16(bw), uint16(bh),
					int16(bx), int16(by), o.depth, xproto.ImageFormatZPixmap,
					0, currentSeg, 0)
				xproto.CopyArea(o.conn, xproto.Drawable(o.pixmap), xproto.Drawable(o.window),
					o.gc, int16(bx), int16(by), int16(bx), int16(by), uint16(bw), uint16(bh))
			}

			// Reset dirty state for this buffer
			clear(bufDirty)

			// Swap to other buffer for next frame
			o.shmCurrentBuf = 1 - o.shmCurrentBuf
			return
		}

		// Use parallel rendering for many particles
		if len(particles) >= parallelThreshold {
			o.drawParallelSHM(particles, images)
		} else {
			o.drawSequentialSHM(particles, images)
		}

		// Upload only the dirty bounding box via SHM
		bx, by, bw, bh := o.renderer.DirtyBounds(o.mergeDirty)
		if bw > 0 && bh > 0 {
			shm.PutImage(o.conn, xproto.Drawable(o.pixmap), o.gc,
				uint16(o.width), uint16(o.height),
				uint16(bx), uint16(by), uint16(bw), uint16(bh),
				int16(bx), int16(by), o.depth, xproto.ImageFormatZPixmap,
				0, currentSeg, 0)
		}

		// Save frameDirty as this buffer's dirty state for next time it's used
		copy(bufDirty, o.frameDirty)

		// Swap to other buffer for next frame - X server reads from current buffer
		// while we write to the other one, eliminating the race condition
		o.shmCurrentBuf = 1 - o.shmCurrentBuf
	} else {
		if len(particles) == 0 {
			// Clear only previously dirty tiles
			bx, by, bw, bh := o.renderer.DirtyBounds(o.pixmapDirty)
			if bw > 0 && bh > 0 {
				o.renderer.ClearDirtyRegion(o.compBuf, o.width, o.pixmapDirty)
				o.putSubImageChunked(xproto.Drawable(o.pixmap), bx, by, bw, bh, o.compBuf, o.width)
				xproto.CopyArea(o.conn, xproto.Drawable(o.pixmap), xproto.Drawable(o.window),
					o.gc, int16(bx), int16(by), int16(bx), int16(by), uint16(bw), uint16(bh))
			}
			clear(o.pixmapDirty)
			return
		}

		// Use parallel rendering for many particles
		if len(particles) >= parallelThreshold {
			o.drawParallelNonSHM(particles, images)
		} else {
			o.drawSequentialNonSHM(particles, images)
		}

		// Upload only dirty bounding box
		bx, by, bw, bh := o.renderer.DirtyBounds(o.mergeDirty)
		if bw > 0 && bh > 0 {
			o.putSubImageChunked(xproto.Drawable(o.pixmap), bx, by, bw, bh, o.compBuf, o.width)
		}

		// Save frameDirty for next frame
		copy(o.pixmapDirty, o.frameDirty)
	}

	// Copy only dirty region of back buffer to window
	{
		bx, by, bw, bh := o.renderer.DirtyBounds(o.mergeDirty)
		if bw > 0 && bh > 0 {
			xproto.CopyArea(o.conn, xproto.Drawable(o.pixmap), xproto.Drawable(o.window),
				o.gc, int16(bx), int16(by), int16(bx), int16(by), uint16(bw), uint16(bh))
		}
	}

	// Drain any pending X11 events to prevent queue buildup
	for {
		ev, err := o.conn.PollForEvent()
		if ev == nil && err == nil {
			break
		}
		// Discard events - we don't need them (click-through overlay)
	}
}

// drawSequentialSHM renders particles sequentially using SHM buffer.
func (o *X11Overlay) drawSequentialSHM(particles []*engine.Particle, images map[types.EmojiID]*image.RGBA) {
	bufDirty := o.shmBufDirty[o.shmCurrentBuf]

	// Bin particles to compute frameDirty
	bins := o.renderer.BinParticles(particles)
	clear(o.frameDirty)
	o.renderer.MarkBinsDirty(o.frameDirty, bins)

	// mergeDirty = bufDirty | frameDirty
	o.renderer.MergeDirty(o.mergeDirty, bufDirty, o.frameDirty)

	buf := o.shmWriteBuf()

	// Clear only dirty regions instead of entire buffer
	o.renderer.ClearDirtyRegion(buf, o.width, o.mergeDirty)

	// Composite all particles at their screen positions
	for _, p := range particles {
		img := images[p.EmojiID]
		if img == nil {
			continue
		}

		px, py, _, _ := p.Bounds()
		opacity := p.Opacity

		render.BlendSprite(buf, o.width, o.height, img, px, py, opacity)
	}
}

// drawParallelSHM renders particles in parallel using screen-space tiling with SHM buffer.
func (o *X11Overlay) drawParallelSHM(particles []*engine.Particle, images map[types.EmojiID]*image.RGBA) {
	bufDirty := o.shmBufDirty[o.shmCurrentBuf]

	// Bin particles into tiles and compute dirty masks
	bins := o.renderer.BinParticles(particles)
	clear(o.frameDirty)
	o.renderer.MarkBinsDirty(o.frameDirty, bins)
	o.renderer.MergeDirty(o.mergeDirty, bufDirty, o.frameDirty)

	buf := o.shmWriteBuf()

	// Clear only dirty regions instead of entire buffer
	o.renderer.ClearDirtyRegion(buf, o.width, o.mergeDirty)

	// Submit tile rendering tasks
	for i := range bins {
		bin := &bins[i]
		o.pool.Submit(func(b *render.TileBin) func() {
			return func() {
				render.RenderTile(o.renderer, b, images)
			}
		}(bin))
	}

	// Wait for all tiles to complete
	o.pool.Wait()

	// Copy tile buffers to main SHM buffer
	for _, bin := range bins {
		render.CopyTileToMain(o.renderer, buf, o.width, bin.TileX, bin.TileY)
	}
}

// drawSequentialNonSHM renders particles sequentially without SHM.
func (o *X11Overlay) drawSequentialNonSHM(particles []*engine.Particle, images map[types.EmojiID]*image.RGBA) {
	// Bin particles to compute frameDirty
	bins := o.renderer.BinParticles(particles)
	clear(o.frameDirty)
	o.renderer.MarkBinsDirty(o.frameDirty, bins)

	// mergeDirty = pixmapDirty | frameDirty
	o.renderer.MergeDirty(o.mergeDirty, o.pixmapDirty, o.frameDirty)

	// Clear only dirty regions of the full-screen compositing buffer
	o.renderer.ClearDirtyRegion(o.compBuf, o.width, o.mergeDirty)

	// Composite all particles into the full-screen buffer
	for _, p := range particles {
		img := images[p.EmojiID]
		if img == nil {
			continue
		}

		px, py, _, _ := p.Bounds()
		opacity := p.Opacity

		render.BlendSprite(o.compBuf, o.width, o.height, img, px, py, opacity)
	}
}

// drawParallelNonSHM renders particles in parallel without SHM.
func (o *X11Overlay) drawParallelNonSHM(particles []*engine.Particle, images map[types.EmojiID]*image.RGBA) {
	// Bin particles into tiles and compute dirty masks
	bins := o.renderer.BinParticles(particles)
	clear(o.frameDirty)
	o.renderer.MarkBinsDirty(o.frameDirty, bins)
	o.renderer.MergeDirty(o.mergeDirty, o.pixmapDirty, o.frameDirty)

	// Clear only dirty regions of the full-screen compositing buffer
	o.renderer.ClearDirtyRegion(o.compBuf, o.width, o.mergeDirty)

	// Submit tile rendering tasks
	for i := range bins {
		bin := &bins[i]
		o.pool.Submit(func(b *render.TileBin) func() {
			return func() {
				render.RenderTile(o.renderer, b, images)
			}
		}(bin))
	}

	// Wait for all tiles to complete
	o.pool.Wait()

	// Copy tile buffers to main buffer
	for _, bin := range bins {
		render.CopyTileToMain(o.renderer, o.compBuf, o.width, bin.TileX, bin.TileY)
	}
}

// putSubImageChunked sends a sub-rectangle from a full-screen buffer to a drawable,
// chunked to avoid X11 request size limits. bufWidth is the stride of the full buffer.
func (o *X11Overlay) putSubImageChunked(drawable xproto.Drawable, x, y, w, h int, buf []byte, bufWidth int) {
	const maxPixelsPerChunk = 32768
	chunkHeight := maxPixelsPerChunk / w
	if chunkHeight < 1 {
		chunkHeight = 1
	}
	if chunkHeight > h {
		chunkHeight = h
	}

	for cy := 0; cy < h; cy += chunkHeight {
		ch := chunkHeight
		if cy+ch > h {
			ch = h - cy
		}

		// Extract chunk data from full-screen buffer, reusing pre-allocated chunkBuf
		needed := w * ch * render.BytesPerPixel
		if len(o.chunkBuf) < needed {
			o.chunkBuf = make([]byte, needed)
		}
		chunkData := o.chunkBuf[:needed]
		for row := 0; row < ch; row++ {
			srcOff := ((y+cy+row)*bufWidth + x) * render.BytesPerPixel
			dstOff := row * w * render.BytesPerPixel
			copy(chunkData[dstOff:dstOff+w*render.BytesPerPixel], buf[srcOff:srcOff+w*render.BytesPerPixel])
		}

		xproto.PutImage(o.conn, xproto.ImageFormatZPixmap, drawable,
			o.gc, uint16(w), uint16(ch), int16(x), int16(y+cy), 0, o.depth, chunkData)
	}
}

// clearPixmap clears the pixmap using chunked updates to avoid X11 request size limits
// Uses SHM for zero-copy transfer when available.
func (o *X11Overlay) clearPixmap() {
	if o.shmEnabled {
		// Use ShmPutImage with pre-zeroed clear segment
		shm.PutImage(o.conn, xproto.Drawable(o.pixmap), o.gc,
			uint16(o.width), uint16(o.height),
			0, 0, uint16(o.width), uint16(o.height),
			0, 0, o.depth, xproto.ImageFormatZPixmap,
			0, o.shmClearSeg, 0)
		return
	}

	// Fallback: chunked PutImage over socket
	// X11 max request is typically 256KB, so we use 128KB chunks to be safe
	const maxPixelsPerChunk = 32768
	chunkHeight := maxPixelsPerChunk / o.width
	if chunkHeight < 1 {
		chunkHeight = 1
	}
	if chunkHeight > o.height {
		chunkHeight = o.height
	}

	for y := 0; y < o.height; y += chunkHeight {
		h := chunkHeight
		if y+h > o.height {
			h = o.height - y
		}
		// Use pre-allocated buffer (already zeroed from previous clear or init)
		bufSize := o.width * h * render.BytesPerPixel
		xproto.PutImage(o.conn, xproto.ImageFormatZPixmap, xproto.Drawable(o.pixmap),
			o.gc, uint16(o.width), uint16(h), 0, int16(y), 0, o.depth, o.clearBuf[:bufSize])
	}
}

// Clear clears the overlay.
func (o *X11Overlay) Clear() {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.closed || o.conn == nil {
		return
	}

	// Clear pixmap using chunked updates and copy to window
	o.clearPixmap()
	xproto.CopyArea(o.conn, xproto.Drawable(o.pixmap), xproto.Drawable(o.window),
		o.gc, 0, 0, 0, 0, uint16(o.width), uint16(o.height))

	// Zero the in-memory compositing buffers. The dirty-rect optimization uploads
	// the bounding box of dirty tiles, which may span non-dirty tiles. Those
	// non-dirty tiles must be transparent so stale pixels from a previous render
	// are not uploaded the next time the bounding box covers them.
	if o.shmEnabled {
		clear(o.shmDatas[0][:o.shmSize])
		clear(o.shmDatas[1][:o.shmSize])
	} else {
		clear(o.compBuf)
	}

	// Reset all dirty state
	clear(o.shmBufDirty[0])
	clear(o.shmBufDirty[1])
	clear(o.pixmapDirty)
}

// Close releases resources.
func (o *X11Overlay) Close() {
	// Set closed flag under lock to prevent new Draw/Clear operations
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	o.closed = true
	o.mu.Unlock()

	close(o.quit)

	// Stop worker pool
	if o.pool != nil {
		o.pool.Stop()
	}

	// Now safe to destroy resources - no concurrent access possible
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.conn != nil {
		// Clean up SHM resources first (while connection is still valid)
		if o.shmEnabled {
			o.cleanupSHM()
		}

		if o.pixmap != 0 {
			xproto.FreePixmap(o.conn, o.pixmap)
		}
		if o.gc != 0 {
			xproto.FreeGC(o.conn, o.gc)
		}
		if o.window != 0 {
			xproto.DestroyWindow(o.conn, o.window)
		}
		if o.colormap != 0 {
			xproto.FreeColormap(o.conn, o.colormap)
		}
		o.conn.Close()
		o.conn = nil
	}
}


//nolint:mnd // Standard bitwise operations for byte packing
func putUint32(b []byte, v uint32) {
	b[0] = byte(v)
	b[1] = byte(v >> 8)
	b[2] = byte(v >> 16)
	b[3] = byte(v >> 24)
}

func uint32ToBytes(v uint32) []byte {
	b := make([]byte, 4)
	putUint32(b, v)
	return b
}

func uint32SliceToBytes(vs []uint32) []byte {
	b := make([]byte, len(vs)*4)
	for i, v := range vs {
		putUint32(b[i*4:(i+1)*4], v)
	}
	return b
}
