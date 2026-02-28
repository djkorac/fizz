//go:build windows

package windows

import (
	"fmt"
	"image"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"fizz/engine"
	"fizz/render"
	"fizz/types"

	"golang.org/x/sys/windows"
)

var (
	user32   = windows.NewLazySystemDLL("user32.dll")
	gdi32    = windows.NewLazySystemDLL("gdi32.dll")
	kernel32 = windows.NewLazySystemDLL("kernel32.dll")

	procCreateWindowExW     = user32.NewProc("CreateWindowExW")
	procDefWindowProcW      = user32.NewProc("DefWindowProcW")
	procRegisterClassExW    = user32.NewProc("RegisterClassExW")
	procGetMessageW         = user32.NewProc("GetMessageW")
	procTranslateMessage    = user32.NewProc("TranslateMessage")
	procDispatchMessageW    = user32.NewProc("DispatchMessageW")
	procDestroyWindow       = user32.NewProc("DestroyWindow")
	procShowWindow          = user32.NewProc("ShowWindow")
	procUpdateLayeredWindow = user32.NewProc("UpdateLayeredWindow")
	procGetDC               = user32.NewProc("GetDC")
	procReleaseDC           = user32.NewProc("ReleaseDC")
	procGetSystemMetrics    = user32.NewProc("GetSystemMetrics")
	procPostThreadMessageW  = user32.NewProc("PostThreadMessageW")

	procGetCurrentThreadId = kernel32.NewProc("GetCurrentThreadId")

	procCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	procCreateDIBSection   = gdi32.NewProc("CreateDIBSection")
	procSelectObject       = gdi32.NewProc("SelectObject")
	procDeleteDC           = gdi32.NewProc("DeleteDC")
	procDeleteObject       = gdi32.NewProc("DeleteObject")

	procGetModuleHandleW = kernel32.NewProc("GetModuleHandleW")

	registerOverlayClassOnce sync.Once
	overlayClassName         *uint16
)

const (
	WS_EX_LAYERED     = 0x00080000
	WS_EX_TRANSPARENT = 0x00000020
	WS_EX_TOPMOST     = 0x00000008
	WS_EX_TOOLWINDOW  = 0x00000080
	WS_POPUP          = 0x80000000

	SW_SHOW = 5

	SM_CXSCREEN = 0
	SM_CYSCREEN = 1

	ULW_ALPHA = 0x02

	AC_SRC_OVER  = 0x00
	AC_SRC_ALPHA = 0x01

	DIB_RGB_COLORS = 0

	BI_RGB = 0

	WM_QUIT = 0x0012
)

type WNDCLASSEXW struct {
	CbSize        uint32
	Style         uint32
	LpfnWndProc   uintptr
	CbClsExtra    int32
	CbWndExtra    int32
	HInstance     syscall.Handle
	HIcon         syscall.Handle
	HCursor       syscall.Handle
	HbrBackground syscall.Handle
	LpszMenuName  *uint16
	LpszClassName *uint16
	HIconSm       syscall.Handle
}

type POINT struct {
	X, Y int32
}

type SIZE struct {
	CX, CY int32
}

type BLENDFUNCTION struct {
	BlendOp             byte
	BlendFlags          byte
	SourceConstantAlpha byte
	AlphaFormat         byte
}

type BITMAPINFOHEADER struct {
	BiSize          uint32
	BiWidth         int32
	BiHeight        int32
	BiPlanes        uint16
	BiBitCount      uint16
	BiCompression   uint32
	BiSizeImage     uint32
	BiXPelsPerMeter int32
	BiYPelsPerMeter int32
	BiClrUsed       uint32
	BiClrImportant  uint32
}

type BITMAPINFO struct {
	BmiHeader BITMAPINFOHEADER
}

type MSG struct {
	HWnd    syscall.Handle
	Message uint32
	WParam  uintptr
	LParam  uintptr
	Time    uint32
	Pt      POINT
}

// parallelThreshold is the minimum number of particles to use parallel rendering
const parallelThreshold = 8

// Win32Overlay implements the Overlay interface for Windows
type Win32Overlay struct {
	hwnd    syscall.Handle
	hdc     syscall.Handle
	memDC   syscall.Handle
	hBitmap syscall.Handle
	pixels  unsafe.Pointer

	posX   int
	posY   int
	width  int
	height int

	// Parallel rendering support
	pool     *render.WorkerPool
	renderer *render.TiledRenderer

	// Dirty rectangle tracking
	bufDirty   []bool // tiles dirty in the buffer from last frame
	frameDirty []bool // scratch: tiles with particles this frame
	mergeDirty []bool // scratch: union for clearing

	mu           sync.Mutex
	done         chan struct{}
	pumpReady    chan struct{}
	initDone     chan error
	pumpThreadID uintptr
	closed       bool
	started      bool
}

// NewWin32Overlay creates a new Windows overlay
func NewWin32Overlay() *Win32Overlay {
	return &Win32Overlay{
		done:      make(chan struct{}),
		pumpReady: make(chan struct{}),
		initDone:  make(chan error, 1),
	}
}

// Init initializes the Win32 overlay window at the specified position. Window
// creation and the message pump run on a dedicated OS thread so that
// DestroyWindow is called from the same thread that created the window, as
// required by Win32.
func (o *Win32Overlay) Init(x, y, width, height int) error {
	o.posX = x
	o.posY = y
	o.width = width
	o.height = height

	o.mu.Lock()
	o.started = true
	o.mu.Unlock()
	go o.messagePump()
	return <-o.initDone
}

// createWindow creates the Win32 overlay window and GDI resources.
// Must be called from the OS thread that will run the message pump.
func (o *Win32Overlay) createWindow() error {
	// Get module handle
	hInstance, _, _ := procGetModuleHandleW.Call(0)

	// Register window class once
	registerOverlayClassOnce.Do(func() {
		overlayClassName, _ = syscall.UTF16PtrFromString("FizzOverlay")
		wc := WNDCLASSEXW{
			CbSize:        uint32(unsafe.Sizeof(WNDCLASSEXW{})),
			LpfnWndProc:   syscall.NewCallback(overlayWndProc),
			HInstance:     syscall.Handle(hInstance),
			LpszClassName: overlayClassName,
		}
		procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	})

	// Create layered window
	windowName, _ := syscall.UTF16PtrFromString("FizzOverlay")
	exStyle := uint32(WS_EX_LAYERED | WS_EX_TRANSPARENT | WS_EX_TOPMOST | WS_EX_TOOLWINDOW)

	hwnd, _, err := procCreateWindowExW.Call(
		uintptr(exStyle),
		uintptr(unsafe.Pointer(overlayClassName)),
		uintptr(unsafe.Pointer(windowName)),
		WS_POPUP,
		uintptr(o.posX), uintptr(o.posY),
		uintptr(o.width), uintptr(o.height),
		0, 0,
		hInstance,
		0,
	)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowEx failed: %v", err)
	}
	o.hwnd = syscall.Handle(hwnd)

	// Get DC
	hdc, _, err := procGetDC.Call(hwnd)
	if hdc == 0 {
		procDestroyWindow.Call(hwnd)
		return fmt.Errorf("GetDC failed: %v", err)
	}
	o.hdc = syscall.Handle(hdc)

	// Create compatible DC
	memDC, _, err := procCreateCompatibleDC.Call(hdc)
	if memDC == 0 {
		procReleaseDC.Call(hwnd, hdc)
		procDestroyWindow.Call(hwnd)
		return fmt.Errorf("CreateCompatibleDC failed: %v", err)
	}
	o.memDC = syscall.Handle(memDC)

	// Create DIB section
	bmi := BITMAPINFO{
		BmiHeader: BITMAPINFOHEADER{
			BiSize:        uint32(unsafe.Sizeof(BITMAPINFOHEADER{})),
			BiWidth:       int32(o.width),
			BiHeight:      -int32(o.height), // Top-down DIB
			BiPlanes:      1,
			BiBitCount:    32,
			BiCompression: BI_RGB,
		},
	}

	var pixels unsafe.Pointer
	hBitmap, _, err := procCreateDIBSection.Call(
		uintptr(memDC),
		uintptr(unsafe.Pointer(&bmi)),
		DIB_RGB_COLORS,
		uintptr(unsafe.Pointer(&pixels)),
		0, 0,
	)
	if hBitmap == 0 {
		procDeleteDC.Call(memDC)
		procReleaseDC.Call(hwnd, hdc)
		procDestroyWindow.Call(hwnd)
		return fmt.Errorf("CreateDIBSection failed: %v", err)
	}
	o.hBitmap = syscall.Handle(hBitmap)
	o.pixels = pixels

	// Select bitmap into DC
	procSelectObject.Call(uintptr(memDC), hBitmap)

	// Initialize worker pool and tiled renderer for parallel rendering
	o.pool = render.NewWorkerPool()
	o.pool.Start()
	o.renderer = render.NewTiledRenderer(o.width, o.height, o.pool)

	// Allocate dirty tracking slices
	totalTiles := o.renderer.TotalTiles()
	o.bufDirty = make([]bool, totalTiles)
	o.frameDirty = make([]bool, totalTiles)
	o.mergeDirty = make([]bool, totalTiles)

	// Show window
	procShowWindow.Call(hwnd, SW_SHOW)

	return nil
}

// destroyWindow frees GDI resources and destroys the Win32 window.
// Must be called from the same OS thread that created it.
func (o *Win32Overlay) destroyWindow() {
	if o.pool != nil {
		o.pool.Stop()
	}
	if o.memDC != 0 {
		procDeleteDC.Call(uintptr(o.memDC))
	}
	if o.hBitmap != 0 {
		procDeleteObject.Call(uintptr(o.hBitmap))
	}
	if o.hdc != 0 {
		procReleaseDC.Call(uintptr(o.hwnd), uintptr(o.hdc))
	}
	if o.hwnd != 0 {
		procDestroyWindow.Call(uintptr(o.hwnd))
	}
}

func overlayWndProc(hwnd syscall.Handle, msg uint32, wParam, lParam uintptr) uintptr {
	ret, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wParam, lParam)
	return ret
}

// messagePump runs the Windows message loop on a locked OS thread.
// It creates the window, runs the loop, and destroys the window on exit,
// ensuring all Win32 operations happen on the same OS thread.
func (o *Win32Overlay) messagePump() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(o.done)

	if err := o.createWindow(); err != nil {
		close(o.pumpReady)
		o.initDone <- err
		return
	}

	tid, _, _ := procGetCurrentThreadId.Call()
	o.pumpThreadID = tid
	close(o.pumpReady)
	o.initDone <- nil

	var msg MSG
	for {
		ret, _, _ := procGetMessageW.Call(
			uintptr(unsafe.Pointer(&msg)),
			0, 0, 0,
		)
		if ret == 0 || ret == uintptr(^uintptr(0)) { // 0 = WM_QUIT, -1 = error
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}

	o.destroyWindow()
}

// Draw renders particles to the overlay
func (o *Win32Overlay) Draw(particles []*engine.Particle, images map[types.EmojiID]*image.RGBA) {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.closed || o.pixels == nil {
		return
	}

	pixelSlice := unsafe.Slice((*byte)(o.pixels), o.width*o.height*4)

	if len(particles) == 0 {
		// Clear only previously dirty tiles, then skip upload if nothing was dirty
		_, _, bw, bh := o.renderer.DirtyBounds(o.bufDirty)
		if bw == 0 && bh == 0 {
			return
		}
		o.renderer.ClearDirtyRegion(pixelSlice, o.width, o.bufDirty)
		clear(o.bufDirty)
	} else if len(particles) >= parallelThreshold {
		o.drawParallel(pixelSlice, particles, images)
	} else {
		o.drawSequential(pixelSlice, particles, images)
	}

	// Update layered window
	ptSrc := POINT{0, 0}
	ptDst := POINT{int32(o.posX), int32(o.posY)}
	size := SIZE{int32(o.width), int32(o.height)}
	blend := BLENDFUNCTION{
		BlendOp:             AC_SRC_OVER,
		BlendFlags:          0,
		SourceConstantAlpha: 255,
		AlphaFormat:         AC_SRC_ALPHA,
	}

	procUpdateLayeredWindow.Call(
		uintptr(o.hwnd),
		uintptr(o.hdc),
		uintptr(unsafe.Pointer(&ptDst)),
		uintptr(unsafe.Pointer(&size)),
		uintptr(o.memDC),
		uintptr(unsafe.Pointer(&ptSrc)),
		0,
		uintptr(unsafe.Pointer(&blend)),
		ULW_ALPHA,
	)
}

// drawSequential renders particles sequentially (used for small particle counts)
func (o *Win32Overlay) drawSequential(dst []byte, particles []*engine.Particle, images map[types.EmojiID]*image.RGBA) {
	// Bin particles to compute frameDirty
	bins := o.renderer.BinParticles(particles)
	clear(o.frameDirty)
	o.renderer.MarkBinsDirty(o.frameDirty, bins)

	// mergeDirty = bufDirty | frameDirty
	o.renderer.MergeDirty(o.mergeDirty, o.bufDirty, o.frameDirty)

	// Clear only dirty regions instead of entire buffer
	o.renderer.ClearDirtyRegion(dst, o.width, o.mergeDirty)

	// Render each particle
	for _, p := range particles {
		img := images[p.EmojiID]
		if img == nil {
			continue
		}

		px, py, _, _ := p.Bounds()
		opacity := p.Opacity

		render.BlendSprite(dst, o.width, o.height, img, px, py, opacity)
	}

	// Save frameDirty for next frame
	copy(o.bufDirty, o.frameDirty)
}

// drawParallel renders particles using screen-space tiling for parallelism
func (o *Win32Overlay) drawParallel(dst []byte, particles []*engine.Particle, images map[types.EmojiID]*image.RGBA) {
	// Bin particles into tiles and compute dirty masks
	bins := o.renderer.BinParticles(particles)
	clear(o.frameDirty)
	o.renderer.MarkBinsDirty(o.frameDirty, bins)
	o.renderer.MergeDirty(o.mergeDirty, o.bufDirty, o.frameDirty)

	// Clear only dirty regions instead of entire buffer
	o.renderer.ClearDirtyRegion(dst, o.width, o.mergeDirty)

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
		render.CopyTileToMain(o.renderer, dst, o.width, bin.TileX, bin.TileY)
	}

	// Save frameDirty for next frame
	copy(o.bufDirty, o.frameDirty)
}

// Clear clears the overlay
func (o *Win32Overlay) Clear() {
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.closed || o.pixels == nil {
		return
	}

	// Clear to transparent
	pixelSlice := unsafe.Slice((*byte)(o.pixels), o.width*o.height*4)
	clear(pixelSlice)

	// Reset dirty state
	clear(o.bufDirty)

	// Update window
	ptSrc := POINT{0, 0}
	ptDst := POINT{int32(o.posX), int32(o.posY)}
	size := SIZE{int32(o.width), int32(o.height)}
	blend := BLENDFUNCTION{
		BlendOp:             AC_SRC_OVER,
		BlendFlags:          0,
		SourceConstantAlpha: 255,
		AlphaFormat:         AC_SRC_ALPHA,
	}

	procUpdateLayeredWindow.Call(
		uintptr(o.hwnd),
		uintptr(o.hdc),
		uintptr(unsafe.Pointer(&ptDst)),
		uintptr(unsafe.Pointer(&size)),
		uintptr(o.memDC),
		uintptr(unsafe.Pointer(&ptSrc)),
		0,
		uintptr(unsafe.Pointer(&blend)),
		ULW_ALPHA,
	)
}

// Close releases resources
func (o *Win32Overlay) Close() {
	o.mu.Lock()
	if o.closed {
		o.mu.Unlock()
		return
	}
	o.closed = true
	started := o.started
	o.mu.Unlock()

	if !started {
		return
	}

	// Post WM_QUIT to the pump's OS thread to unblock GetMessageW.
	// The pump goroutine handles resource cleanup on the creating thread.
	<-o.pumpReady
	procPostThreadMessageW.Call(o.pumpThreadID, WM_QUIT, 0, 0)
	<-o.done
}
