//go:build linux

package linux

import (
	"bytes"
	"fmt"
	"image"
	_ "image/png"
	"log/slog"
	"os"
	"sync"

	"fizz/assets"
	"fizz/config"
	"fizz/platform"
	"fizz/render"
	"fizz/search"
	"fizz/types"
	"fizz/ui"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// Column count does not scale.
const emojiCols = ui.EmojiCols

// X11 evdev keycodes.
const (
	xkKeycodeBackspace = 22
	xkKeycodeEscape    = 9
)

// X11 modifier masks for hotkey grabs.
const (
	ModMaskControl = xproto.ModMaskControl // Ctrl
	ModMask1       = xproto.ModMask1       // Alt
	ModMask2       = xproto.ModMask2       // Num Lock
	ModMaskLock    = xproto.ModMaskLock     // Caps Lock
)

// Colors (RGB format, matching ui package constants).
const (
	popupBgColor   = ui.ColorPopupBgDark
	searchBgColor  = ui.ColorPopupBgMedium
	searchTxtColor = ui.ColorTextWhite
	scrollbarColor = ui.ColorPopupBgLight
	scrollbarThumb = ui.ColorGray
)

// Popup layout constants.
const (
	minScrollThumbPx = 20 // Minimum scrollbar thumb height in pixels
	placeholderGray = 0x888888
)

// X11 protocol constants.
const (
	x11Format8          = 8  // 8-bit property format (byte strings)
	x11Format32         = 32 // 32-bit property format (atoms, cardinals, client messages)
	x11ButtonScrollUp   = 4  // X11 button code for scroll up
	x11ButtonScrollDown = 5  // X11 button code for scroll down
	wmHintsFields       = 9  // ICCCM WM_HINTS CARD32 count
	wmSizeHintsFields   = 18 // ICCCM WM_SIZE_HINTS CARD32 count
)

// Pixel and color bit-manipulation constants.
const (
	byteMask = 0xFF // Mask for a single byte
	shift8   = 8    // Byte / green-channel bit offset
	shift16  = 16   // Red-channel / second-byte bit offset
	shift24  = 24   // Alpha-channel / third-byte bit offset
)

// ASCII constants.
const asciiCaseOffset = 32 // Distance between upper and lower case

// X11Popup implements the Popup interface using X11.
type X11Popup struct {
	conn   *xgb.Conn
	screen *xproto.ScreenInfo
	window xproto.Window
	gc     xproto.Gcontext
	pixmap xproto.Pixmap

	textRenderer *ui.TextRenderer

	// Scaled layout dimensions (physical pixels)
	scaleFactor  int
	popupWidth   int
	popupHeight  int
	searchBarH   int
	emojiSize    int
	emojiSpacing int
	starSize     int
	popupPadding int
	scrollbarW   int

	allEmojis    []assets.Emoji                // Immutable after init; safe to read without lock
	searchIndex  *search.Index                 // Pre-built search index
	scaledImages map[types.EmojiID]*image.RGBA // Pre-scaled images keyed by hash
	starFilled   *image.RGBA                   // Filled star icon
	starOutline  *image.RGBA                   // Outline star icon
	favorites    map[string]bool               // Current favorites
	searchText   string                        // Current search query
	filteredIdx  []int                         // Indices into allEmojis for current view
	scrollOffset int                           // Scroll offset in rows
	iconData     []byte                        // PNG icon data for window icon

	// Primary monitor bounds for positioning
	monitorX, monitorY, monitorW, monitorH int

	// WM protocol atoms
	wmDeleteWindow xproto.Atom
	wmProtocols    xproto.Atom

	emojiClick       chan uint16
	favoriteToggle   chan string
	dismiss          chan struct{}
	quit             chan struct{}
	visible          bool
	showSeq          uint64 // incremented on Show(); FocusOut handlers compare against it to discard stale events
	closed           bool
	closeOnFocusLoss bool
	alwaysOnTop      bool
	mu               sync.Mutex
	wg               sync.WaitGroup

	// Bind mode state
	bindMode     bool
	bindEmojiIdx int
	bindHadPrior bool

	// Hotkey data
	hotkeys           map[string]config.HotkeyBinding // emoji name -> binding
	hotkeyBind        chan platform.HotkeyBindEvent
	globalHotkey      chan string
	registeredHotkeys []config.HotkeyBinding
	hotkeyLookup      map[string]string // "modmask:keycode" -> emoji name

	// Atoms for always-on-top, skip taskbar, and focus
	wmState            xproto.Atom
	wmStateAbove       xproto.Atom
	wmStateSkipTaskbar xproto.Atom
	netActiveWindow    xproto.Atom

	// Keyboard mapping from X server (layout-aware)
	keyboardMapping *xproto.GetKeyboardMappingReply
	minKeycode      xproto.Keycode

	// Single frame buffer for compositing (BGRA, popupWidth*popupHeight*4)
	frameBuf []byte

	// XDG Desktop Portal GlobalShortcuts (Wayland)
	portal *portalShortcuts
}

// NewX11Popup creates a new X11 popup.
func NewX11Popup(emojis []assets.Emoji, favorites []string, iconData []byte, scaleFactor int) *X11Popup {
	favMap := make(map[string]bool)
	for _, f := range favorites {
		favMap[f] = true
	}

	sf := scaleFactor
	p := &X11Popup{
		scaleFactor:      sf,
		popupWidth:       ui.PopupWidth * sf,
		popupHeight:      ui.PopupHeight * sf,
		searchBarH:       ui.SearchBarHeight * sf,
		emojiSize:        ui.EmojiSize * sf,
		emojiSpacing:     ui.EmojiSpacing * sf,
		starSize:         ui.StarSize * sf,
		popupPadding:     ui.PopupPadding * sf,
		scrollbarW:       ui.ScrollbarWidth * sf,
		allEmojis:        emojis,
		searchIndex:      search.NewIndex(emojis),
		favorites:        favMap,
		iconData:         iconData,
		emojiClick:       make(chan uint16, 10),
		favoriteToggle:   make(chan string, 10),
		dismiss:          make(chan struct{}, 1),
		quit:             make(chan struct{}),
		closeOnFocusLoss: true, // Default to closing on focus loss
		alwaysOnTop:      true, // Default to always on top
		hotkeys:          make(map[string]config.HotkeyBinding),
		hotkeyBind:       make(chan platform.HotkeyBindEvent, 10),
		globalHotkey:     make(chan string, 10),
		hotkeyLookup:     make(map[string]string),
	}

	// Initialize filtered view (favorites first, then all emojis when search is empty)
	p.filteredIdx = ui.FilterEmojis(p.allEmojis, p.searchIndex, p.favorites, p.searchText)
	p.scrollOffset = 0

	// Load star icons — use pre-rendered 32px assets on HiDPI
	starFilledData := assets.StarFilledPNG
	starOutlineData := assets.StarOutlinePNG
	if sf > 1 {
		starFilledData = assets.StarFilled32PNG
		starOutlineData = assets.StarOutline32PNG
	}
	if img, _, err := image.Decode(bytes.NewReader(starFilledData)); err == nil {
		p.starFilled = render.EnsureRGBA(img)
	}
	if img, _, err := image.Decode(bytes.NewReader(starOutlineData)); err == nil {
		p.starOutline = render.EnsureRGBA(img)
	}

	return p
}

// Init initializes the popup window.
func (p *X11Popup) Init() error {
	conn, err := xgb.NewConn()
	if err != nil {
		return fmt.Errorf("failed to connect to X server: %w", err)
	}
	p.conn = conn

	setup := xproto.Setup(conn)
	p.screen = setup.DefaultScreen(conn)

	// Fetch keyboard mapping from X server (layout-aware)
	p.minKeycode = setup.MinKeycode
	maxKeycode := setup.MaxKeycode
	keymapReply, err := xproto.GetKeyboardMapping(conn, p.minKeycode, byte(maxKeycode-p.minKeycode+1)).Reply()
	if err != nil {
		conn.Close()
		return fmt.Errorf("failed to get keyboard mapping: %w", err)
	}
	p.keyboardMapping = keymapReply

	// Create window - regular managed window
	windowId, _ := xproto.NewWindowId(conn)
	p.window = windowId
	mask := uint32(
		xproto.CwBackPixel |
			xproto.CwBorderPixel |
			xproto.CwEventMask,
	)
	values := []uint32{
		popupBgColor & render.RGBMask,
		popupBgColor & render.RGBMask,
		uint32(xproto.EventMaskExposure |
			xproto.EventMaskButtonPress |
			xproto.EventMaskButtonRelease |
			xproto.EventMaskKeyPress |
			xproto.EventMaskKeyRelease |
			xproto.EventMaskFocusChange |
			xproto.EventMaskStructureNotify),
	}

	// Calculate initial position at bottom-right corner
	posX, posY := p.popupPosition()
	initX := int16(posX)
	initY := int16(posY)

	xproto.CreateWindow(conn, p.screen.RootDepth, p.window, p.screen.Root,
		initX, initY, uint16(p.popupWidth), uint16(p.popupHeight), 0,
		xproto.WindowClassInputOutput, p.screen.RootVisual, mask, values)

	// Set up WM_DELETE_WINDOW protocol to handle close requests gracefully
	p.wmProtocols = p.internAtom("WM_PROTOCOLS")
	p.wmDeleteWindow = p.internAtom("WM_DELETE_WINDOW")
	xproto.ChangeProperty(conn, xproto.PropModeReplace, p.window,
		p.wmProtocols, xproto.AtomAtom, x11Format32, 1,
		uint32ToBytes(uint32(p.wmDeleteWindow)))

	// Set window hints for utility window (no taskbar, minimal decoration)
	p.setWindowHints()

	// Initialize text renderer with Go Mono TTF
	p.textRenderer = ui.NewTextRenderer(13 * p.scaleFactor)

	// Create GC for pixmap operations (CopyArea)
	gcId, _ := xproto.NewGcontextId(conn)
	p.gc = gcId
	xproto.CreateGC(conn, p.gc, xproto.Drawable(p.window), 0, nil)

	// Create pixmap for double buffering
	pixmapId, _ := xproto.NewPixmapId(conn)
	p.pixmap = pixmapId
	xproto.CreatePixmap(conn, p.screen.RootDepth, p.pixmap,
		xproto.Drawable(p.window), uint16(p.popupWidth), uint16(p.popupHeight))

	// Allocate single frame buffer for compositing
	p.frameBuf = make([]byte, p.popupWidth*p.popupHeight*4)

	// Start event loop
	p.wg.Add(1)
	go p.eventLoop()

	// Initialize XDG Desktop Portal GlobalShortcuts on Wayland
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if ps := newPortalShortcuts(p.globalHotkey); ps != nil {
			p.portal = ps
		}
	}

	return nil
}

// popupPosition returns the clamped bottom-right popup position.
func (p *X11Popup) popupPosition() (x, y int) {
	x = p.monitorX + p.monitorW - p.popupWidth - ui.PopupEdgeMargin
	y = p.monitorY + p.monitorH - p.popupHeight - ui.PopupEdgeMargin
	if x < p.monitorX {
		x = p.monitorX
	}
	if y < p.monitorY {
		y = p.monitorY
	}
	return x, y
}

// setWindowHints sets EWMH hints for a utility/popup window.
func (p *X11Popup) setWindowHints() {
	// Get atoms
	wmWindowType := p.internAtom("_NET_WM_WINDOW_TYPE")
	wmWindowTypeUtil := p.internAtom("_NET_WM_WINDOW_TYPE_UTILITY")
	p.wmState = p.internAtom("_NET_WM_STATE")
	p.wmStateSkipTaskbar = p.internAtom("_NET_WM_STATE_SKIP_TASKBAR")
	wmStateSkipPager := p.internAtom("_NET_WM_STATE_SKIP_PAGER")
	p.wmStateAbove = p.internAtom("_NET_WM_STATE_ABOVE")
	p.netActiveWindow = p.internAtom("_NET_ACTIVE_WINDOW")
	wmName := p.internAtom("_NET_WM_NAME")
	wmIcon := p.internAtom("_NET_WM_ICON")
	utf8String := p.internAtom("UTF8_STRING")

	// Set window type to utility (floating, no taskbar by default)
	xproto.ChangeProperty(p.conn, xproto.PropModeReplace, p.window,
		wmWindowType, xproto.AtomAtom, x11Format32, 1,
		uint32ToBytes(uint32(wmWindowTypeUtil)))

	// Set state to skip taskbar, pager, and optionally always on top
	states := []xproto.Atom{p.wmStateSkipTaskbar, wmStateSkipPager}
	if p.alwaysOnTop {
		states = append(states, p.wmStateAbove)
	}
	stateData := make([]byte, len(states)*4)
	for i, state := range states {
		putUint32(stateData[i*4:(i+1)*4], uint32(state))
	}
	xproto.ChangeProperty(p.conn, xproto.PropModeReplace, p.window,
		p.wmState, xproto.AtomAtom, x11Format32, uint32(len(states)), stateData)

	// Set window title
	title := "Fizz"
	xproto.ChangeProperty(p.conn, xproto.PropModeReplace, p.window,
		wmName, utf8String, x11Format8, uint32(len(title)), []byte(title))

	// Also set classic WM_NAME
	xproto.ChangeProperty(p.conn, xproto.PropModeReplace, p.window,
		xproto.AtomWmName, xproto.AtomString, x11Format8, uint32(len(title)), []byte(title))

	// Set window icon
	p.setWindowIcon(wmIcon)

	// Set fixed size hints (non-resizable)
	p.setFixedSizeHints()

	// Set input hints (accepts keyboard input)
	p.setInputHints()
}

// setWindowIcon sets the _NET_WM_ICON property from PNG data.
func (p *X11Popup) setWindowIcon(wmIcon xproto.Atom) {
	if len(p.iconData) == 0 {
		return
	}

	// Decode PNG
	img, _, err := image.Decode(bytes.NewReader(p.iconData))
	if err != nil {
		return
	}

	bounds := img.Bounds()
	width := bounds.Dx()
	height := bounds.Dy()

	// _NET_WM_ICON format: width, height, then ARGB pixels (each as uint32)
	iconDataLen := 2 + width*height
	data := make([]byte, iconDataLen*4)

	// Write width and height
	putUint32(data[0:4], uint32(width))
	putUint32(data[4:8], uint32(height))

	// Write ARGB pixels
	offset := 8
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, a := img.At(x, y).RGBA()
			// Convert from 16-bit to 8-bit and pack as ARGB
			argb := (uint32(a>>shift8) << shift24) |
				(uint32(r>>shift8) << shift16) |
				(uint32(g>>shift8) << shift8) |
				uint32(b>>shift8)
			putUint32(data[offset:offset+4], argb)
			offset += 4
		}
	}

	xproto.ChangeProperty(p.conn, xproto.PropModeReplace, p.window,
		wmIcon, xproto.AtomCardinal, x11Format32, uint32(iconDataLen), data)
}

// setInputHints sets WM_HINTS to indicate the window accepts keyboard input.
func (p *X11Popup) setInputHints() {
	// WM_HINTS structure (ICCCM)
	// flags, input, initial_state, icon_pixmap, icon_window, icon_x, icon_y, icon_mask, window_group
	const InputHint = 1 << 0

	hints := make([]byte, wmHintsFields*4)
	putUint32(hints[0:4], InputHint) // flags: InputHint
	putUint32(hints[4:8], 1)         // input: True (window accepts keyboard input)

	xproto.ChangeProperty(p.conn, xproto.PropModeReplace, p.window,
		xproto.AtomWmHints, xproto.AtomWmHints, x11Format32, wmHintsFields, hints)
}

// setFixedSizeHints sets WM_NORMAL_HINTS to make the window fixed size and position.
func (p *X11Popup) setFixedSizeHints() {
	// WM_SIZE_HINTS structure (ICCCM)
	const (
		PPosition = 1 << 2 // Program-specified position
		PMinSize  = 1 << 4
		PMaxSize  = 1 << 5
	)

	// Calculate position for hints
	posX, posY := p.popupPosition()

	hints := make([]byte, wmSizeHintsFields*4)
	putUint32(hints[0:4], PPosition|PMinSize|PMaxSize) // flags

	// x, y position (indices 1, 2)
	putUint32(hints[1*4:2*4], uint32(posX))
	putUint32(hints[2*4:3*4], uint32(posY))

	// min_width, min_height (indices 5, 6)
	putUint32(hints[5*4:6*4], uint32(p.popupWidth))
	putUint32(hints[6*4:7*4], uint32(p.popupHeight))

	// max_width, max_height (indices 7, 8)
	putUint32(hints[7*4:8*4], uint32(p.popupWidth))
	putUint32(hints[8*4:9*4], uint32(p.popupHeight))

	xproto.ChangeProperty(p.conn, xproto.PropModeReplace, p.window,
		xproto.AtomWmNormalHints, xproto.AtomWmSizeHints, x11Format32, wmSizeHintsFields, hints)
}

// internAtom gets or creates an X11 atom.
func (p *X11Popup) internAtom(name string) xproto.Atom {
	reply, err := xproto.InternAtom(p.conn, false, uint16(len(name)), name).Reply()
	if err != nil {
		slog.Error("failed to intern X11 atom", "atom", name, "error", err)
		return 0
	}
	return reply.Atom
}


// SetMonitorBounds sets the primary monitor bounds for positioning.
func (p *X11Popup) SetMonitorBounds(x, y, w, h int) {
	p.mu.Lock()
	p.monitorX = x
	p.monitorY = y
	p.monitorW = w
	p.monitorH = h
	p.mu.Unlock()
}

// Show displays the popup at the bottom-right of the primary monitor.
func (p *X11Popup) Show() error {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.closed || p.conn == nil {
		return fmt.Errorf("popup not initialized or closed")
	}

	// Reset search and bind mode state when showing
	p.showSeq++
	p.searchText = ""
	p.bindMode = false
	p.filteredIdx = ui.FilterEmojis(p.allEmojis, p.searchIndex, p.favorites, p.searchText)
	p.scrollOffset = 0

	// Position popup at bottom-right corner of the monitor, above the taskbar
	popupX, popupY := p.popupPosition()

	// Move and show window
	xproto.ConfigureWindow(p.conn, p.window,
		xproto.ConfigWindowX|xproto.ConfigWindowY|xproto.ConfigWindowStackMode,
		[]uint32{uint32(popupX), uint32(popupY), xproto.StackModeAbove})

	xproto.MapWindow(p.conn, p.window)
	p.conn.Sync()

	// Note: Focus will be set in MapNotifyEvent handler after window is fully mapped
	// This avoids race conditions with the window manager

	return nil
}

// fillRect fills a rectangle in dst with a solid color in BGRA byte order.
func (p *X11Popup) fillRect(dst []byte, x, y, w, h int, color uint32) {
	// Clamp to buffer bounds.
	if x < 0 {
		w += x
		x = 0
	}
	if y < 0 {
		h += y
		y = 0
	}
	if x+w > p.popupWidth {
		w = p.popupWidth - x
	}
	if y+h > p.popupHeight {
		h = p.popupHeight - y
	}
	if w <= 0 || h <= 0 {
		return
	}

	b := byte(color & byteMask)
	g := byte((color >> shift8) & byteMask)
	r := byte((color >> shift16) & byteMask)

	for dy := range h {
		rowOff := (y+dy)*p.popupWidth*render.BytesPerPixel + x*render.BytesPerPixel
		for dx := range w {
			idx := rowOff + dx*render.BytesPerPixel
			dst[idx] = b
			dst[idx+1] = g
			dst[idx+2] = r
			dst[idx+3] = 0xFF
		}
	}
}

// putFrameBuf uploads frameBuf to the pixmap, chunked to stay within X11 max request size.
// Since frameBuf has stride == popupWidth, rows are contiguous and can be sent as slices.
func (p *X11Popup) putFrameBuf() {
	const maxPixelsPerChunk = 32768
	chunkHeight := maxPixelsPerChunk / p.popupWidth
	if chunkHeight < 1 {
		chunkHeight = 1
	}
	if chunkHeight > p.popupHeight {
		chunkHeight = p.popupHeight
	}

	rowBytes := p.popupWidth * render.BytesPerPixel
	for cy := 0; cy < p.popupHeight; cy += chunkHeight {
		ch := chunkHeight
		if cy+ch > p.popupHeight {
			ch = p.popupHeight - cy
		}
		off := cy * rowBytes
		end := off + ch*rowBytes
		xproto.PutImage(p.conn, xproto.ImageFormatZPixmap, xproto.Drawable(p.pixmap),
			p.gc, uint16(p.popupWidth), uint16(ch), 0, int16(cy), 0, p.screen.RootDepth, p.frameBuf[off:end])
	}
}

// render renders the popup content to the pixmap and copies to window.
func (p *X11Popup) render() {
	if p.conn == nil || p.closed {
		return
	}

	// Fill entire background into frameBuf
	p.fillRect(p.frameBuf, 0, 0, p.popupWidth, p.popupHeight, popupBgColor)

	// Draw search bar background
	p.fillRect(p.frameBuf, p.popupPadding, p.popupPadding, p.popupWidth-2*p.popupPadding, p.searchBarH, searchBgColor)

	// Draw emoji grid into frameBuf
	p.drawEmojiGrid()

	// Draw scrollbar into frameBuf
	p.drawScrollbar()

	// Draw search text into frameBuf (client-side TTF rendering)
	p.drawSearchText()

	// Draw bind mode overlay
	if p.bindMode {
		p.fillRectAlpha(p.frameBuf, 0, 0, p.popupWidth, p.popupHeight, 0x000000, 180)
		m := p.textRenderer.Metrics()
		stride := p.popupWidth * render.BytesPerPixel
		msg := "Press hotkey (Esc to cancel)"
		if p.bindHadPrior {
			msg = "Press hotkey or Esc to unbind"
		}
		textW := len(msg) * m.CharWidth
		tx := (p.popupWidth - textW) / 2
		ty := (p.popupHeight - m.Height) / 2
		p.textRenderer.DrawText(p.frameBuf, stride, tx, ty, msg, ui.ColorTextWhite)
	}

	// Upload frameBuf to pixmap in chunks to stay within X11 request size limits
	p.putFrameBuf()

	// Copy to window
	xproto.CopyArea(p.conn, xproto.Drawable(p.pixmap), xproto.Drawable(p.window),
		p.gc, 0, 0, 0, 0, uint16(p.popupWidth), uint16(p.popupHeight))
}

// drawSearchText renders search text or placeholder into frameBuf.
func (p *X11Popup) drawSearchText() {
	m := p.textRenderer.Metrics()
	searchX := p.popupPadding + ui.SearchTextPadX*p.scaleFactor
	searchY := p.popupPadding + (p.searchBarH-m.Height)/2 // Top of text line, centered
	stride := p.popupWidth * render.BytesPerPixel

	if p.searchText == "" {
		p.textRenderer.DrawText(p.frameBuf, stride, searchX, searchY, "Start typing to search...", placeholderGray)
	} else {
		p.textRenderer.DrawText(p.frameBuf, stride, searchX, searchY, p.searchText, searchTxtColor)
		// Draw cursor after text
		cursorX := searchX + len(p.searchText)*m.CharWidth + 2
		p.fillRect(p.frameBuf, cursorX, searchY, 2, m.Height, searchTxtColor)
	}
}

// drawEmojiGrid draws the emoji grid with stars and hotkey badges.
func (p *X11Popup) drawEmojiGrid() {
	gridTop := p.popupPadding + p.searchBarH + p.popupPadding
	gridHeight := p.popupHeight - gridTop - p.popupPadding

	// Calculate visible rows
	cellSize := p.emojiSize + p.emojiSpacing
	visibleRows := gridHeight / cellSize
	m := p.textRenderer.Metrics()
	stride := p.popupWidth * render.BytesPerPixel

	startRow := p.scrollOffset
	endIdx := len(p.filteredIdx)

	for row := 0; row < visibleRows; row++ {
		for col := 0; col < emojiCols; col++ {
			idx := (startRow+row)*emojiCols + col
			if idx >= endIdx {
				return
			}

			emojiIdx := p.filteredIdx[idx]
			emoji := p.allEmojis[emojiIdx]

			x := p.popupPadding + col*cellSize
			y := gridTop + row*cellSize

			// Draw emoji with optional star overlay
			var starImg *image.RGBA
			if p.favorites[emoji.Name] {
				starImg = p.starFilled
			} else {
				starImg = p.starOutline
			}

			// Calculate overlay offset relative to emoji top-left
			ovX := p.emojiSize - p.starSize - 2
			ovY := 2

			// Draw emoji image from pre-scaled images
			if img := p.scaledImages[types.EmojiID(emoji.Hash)]; img != nil {
				p.drawEmoji(img, x, y, p.emojiSize, p.emojiSize, starImg, ovX, ovY)
			}

			// Draw hotkey badge if bound
			if binding, ok := p.hotkeys[emoji.Name]; ok {
				label := binding.Label()
				badgeW := len(label)*m.CharWidth + 4
				badgeH := m.Height + 2
				badgeY := y + p.emojiSize - badgeH
				p.fillRectAlpha(p.frameBuf, x, badgeY, badgeW, badgeH, 0x000000, 200)
				p.textRenderer.DrawText(p.frameBuf, stride, x+2, badgeY+1, label, ui.ColorTextWhite)
			}
		}
	}
}

// drawScrollbar draws a visual scrollbar on the right edge of the emoji grid into frameBuf.
func (p *X11Popup) drawScrollbar() {
	gridTop := p.popupPadding + p.searchBarH + p.popupPadding
	gridHeight := p.popupHeight - gridTop - p.popupPadding
	cellSize := p.emojiSize + p.emojiSpacing
	visibleRows := gridHeight / cellSize
	totalRows := (len(p.filteredIdx) + emojiCols - 1) / emojiCols

	// Only show scrollbar if there's content to scroll
	if totalRows <= visibleRows {
		return
	}

	scrollbarX := p.popupWidth - p.popupPadding - p.scrollbarW
	scrollbarY := gridTop

	// Draw scrollbar track
	p.fillRect(p.frameBuf, scrollbarX, scrollbarY, p.scrollbarW, gridHeight, scrollbarColor)

	// Calculate thumb size and position
	thumbHeight := gridHeight * visibleRows / totalRows
	if thumbHeight < minScrollThumbPx {
		thumbHeight = minScrollThumbPx
	}

	scrollableRange := totalRows - visibleRows
	thumbTravel := gridHeight - thumbHeight
	thumbY := scrollbarY
	if scrollableRange > 0 {
		thumbY = scrollbarY + (p.scrollOffset * thumbTravel / scrollableRange)
	}

	// Draw scrollbar thumb
	p.fillRect(p.frameBuf, scrollbarX, thumbY, p.scrollbarW, thumbHeight, scrollbarThumb)
}

// drawEmoji composites an emoji directly into frameBuf at the given position.
func (p *X11Popup) drawEmoji(img *image.RGBA, x, y, w, h int, overlay *image.RGBA, ovX, ovY int) {
	// Guard against layout bugs that would cause an out-of-bounds write.
	if x < 0 || y < 0 || x+w > p.popupWidth || y+h > p.popupHeight {
		slog.Warn("draw emoji bounds check failed",
			"x", x, "y", y, "w", w, "h", h,
			"popupWidth", p.popupWidth, "popupHeight", p.popupHeight,
		)
		return
	}

	bounds := img.Bounds()
	srcW := bounds.Dx()
	srcH := bounds.Dy()

	stride := p.popupWidth * render.BytesPerPixel

	if srcW != w || srcH != h {
		slog.Warn("draw emoji size mismatch, not pre-scaled", "srcW", srcW, "srcH", srcH, "dstW", w, "dstH", h)
		return
	}

	for dy := range h {
		srcRowOff := dy * img.Stride
		dstRowOff := (y+dy)*stride + x*render.BytesPerPixel
		for dx := range w {
			srcIdx := srcRowOff + dx*render.BytesPerPixel
			dstIdx := dstRowOff + dx*render.BytesPerPixel

			r := uint32(img.Pix[srcIdx])
			g := uint32(img.Pix[srcIdx+1])
			b := uint32(img.Pix[srcIdx+2])
			a := uint32(img.Pix[srcIdx+3])

			r, g, b, a = render.BlendOverlay(r, g, b, a, overlay, dx, dy, ovX, ovY)

			if a == render.AlphaOpaque {
				p.frameBuf[dstIdx+2] = uint8(r)
				p.frameBuf[dstIdx+1] = uint8(g)
				p.frameBuf[dstIdx] = uint8(b)
				p.frameBuf[dstIdx+3] = 0xFF
			} else if a > 0 {
				alpha := uint32(a)
				invAlpha := render.AlphaOpaque - alpha
				p.frameBuf[dstIdx+2] = uint8((r*alpha + uint32(p.frameBuf[dstIdx+2])*invAlpha + render.AlphaRound) / render.AlphaOpaque)
				p.frameBuf[dstIdx+1] = uint8((g*alpha + uint32(p.frameBuf[dstIdx+1])*invAlpha + render.AlphaRound) / render.AlphaOpaque)
				p.frameBuf[dstIdx] = uint8((b*alpha + uint32(p.frameBuf[dstIdx])*invAlpha + render.AlphaRound) / render.AlphaOpaque)
				p.frameBuf[dstIdx+3] = 0xFF
			}
		}
	}
}

// getEmojiAt returns the emoji index at the given position, or -1 if none.
func (p *X11Popup) getEmojiAt(mx, my int) (emojiGlobalIdx int, isStarClick bool) {
	gridTop := p.popupPadding + p.searchBarH + p.popupPadding
	cellSize := p.emojiSize + p.emojiSpacing

	if my < gridTop || my >= p.popupHeight-p.popupPadding {
		return -1, false
	}

	if mx < p.popupPadding {
		return -1, false
	}

	col := (mx - p.popupPadding) / cellSize
	row := (my - gridTop) / cellSize

	if col < 0 || col >= emojiCols {
		return -1, false
	}

	idx := (p.scrollOffset+row)*emojiCols + col
	if idx >= len(p.filteredIdx) {
		return -1, false
	}

	// Check if click was on star area
	cellX := p.popupPadding + col*cellSize
	cellY := gridTop + row*cellSize
	starX := cellX + p.emojiSize - p.starSize - 2
	starY := cellY + 2

	if mx >= starX && mx < starX+p.starSize && my >= starY && my < starY+p.starSize {
		return p.filteredIdx[idx], true
	}

	return p.filteredIdx[idx], false
}

// Hide hides the popup.
func (p *X11Popup) Hide() {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.closed && p.conn != nil && p.visible {
		xproto.UnmapWindow(p.conn, p.window)
		p.conn.Sync()
		p.visible = false
	}
}

// Close releases resources.
func (p *X11Popup) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	portal := p.portal
	p.portal = nil
	p.mu.Unlock()

	// Close portal before X11 resources
	if portal != nil {
		portal.close()
	}

	close(p.quit)

	// Free X11 resources and close the connection before waiting for
	// goroutines. The inner event reader goroutine may be blocked on
	// conn.WaitForEvent(), which only unblocks when the connection is
	// closed. Resource cleanup must happen first while conn is still open.
	p.mu.Lock()
	if p.conn != nil {
		// Ungrab global hotkeys (skip if portal was active — no X11 grabs were made)
		if portal == nil {
			for _, b := range p.registeredHotkeys {
				kc := p.charToKeycode(b.Key[0])
				if kc == 0 {
					continue
				}
				mods := p.hotkeyMods(b)
				for _, extra := range []uint16{0, ModMask2, ModMaskLock, ModMask2 | ModMaskLock} {
					xproto.UngrabKey(p.conn, kc, p.screen.Root, mods|extra)
				}
			}
		}
		p.registeredHotkeys = nil

		if p.pixmap != 0 {
			xproto.FreePixmap(p.conn, p.pixmap)
		}
		if p.gc != 0 {
			xproto.FreeGC(p.conn, p.gc)
		}
		if p.window != 0 {
			xproto.DestroyWindow(p.conn, p.window)
		}
		p.conn.Close()
		p.conn = nil
	}
	p.mu.Unlock()

	p.wg.Wait()
}

// OnEmojiClick returns the emoji click channel.
func (p *X11Popup) OnEmojiClick() <-chan uint16 {
	return p.emojiClick
}

// OnDismiss returns the dismiss channel.
func (p *X11Popup) OnDismiss() <-chan struct{} {
	return p.dismiss
}

// OnFavoriteToggle returns the favorite toggle channel.
func (p *X11Popup) OnFavoriteToggle() <-chan string {
	return p.favoriteToggle
}

// UpdateFavorites updates the favorites map and re-renders.
func (p *X11Popup) UpdateFavorites(favorites []string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.favorites = make(map[string]bool)
	for _, f := range favorites {
		p.favorites[f] = true
	}

	// Save scroll position before updating filtered list
	savedScroll := p.scrollOffset
	p.filteredIdx = ui.FilterEmojis(p.allEmojis, p.searchIndex, p.favorites, p.searchText)
	p.scrollOffset = ui.ClampScrollScaled(
		savedScroll,
		len(p.filteredIdx),
		p.popupHeight,
		p.popupPadding,
		p.searchBarH,
		p.emojiSize,
		p.emojiSpacing,
	)

	if p.visible && !p.closed {
		p.render()
	}
}

// SetCloseOnFocusLoss sets whether the popup should automatically close when it loses focus.
func (p *X11Popup) SetCloseOnFocusLoss(close bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeOnFocusLoss = close
}

// SetAlwaysOnTop sets whether the popup should stay on top of other windows.
func (p *X11Popup) SetAlwaysOnTop(onTop bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if p.alwaysOnTop == onTop {
		return
	}
	p.alwaysOnTop = onTop
	p.applyAlwaysOnTop()
}

// SetScaledImages sets pre-scaled images for better rendering quality.
func (p *X11Popup) SetScaledImages(images map[types.EmojiID]*image.RGBA) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.scaledImages = images
}

// requestFocus requests focus using EWMH _NET_ACTIVE_WINDOW protocol.
// This is more reliable than direct SetInputFocus as window managers honor it.
// Must be called with mutex held.
func (p *X11Popup) requestFocus() {
	if p.conn == nil || p.closed {
		return
	}

	// Send _NET_ACTIVE_WINDOW client message to root window
	// data[0] = source indication (2 = pager/other)
	// data[1] = timestamp (0 = current time)
	// data[2] = currently active window (0 = none)
	event := xproto.ClientMessageEvent{
		Format: x11Format32,
		Window: p.window,
		Type:   p.netActiveWindow,
		Data: xproto.ClientMessageDataUnionData32New([]uint32{
			2, // source indication: pager or other (not normal app, to bypass focus stealing prevention)
			0, // timestamp
			0, // currently active window
			0,
			0,
		}),
	}

	xproto.SendEvent(p.conn, false, p.screen.Root,
		uint32(xproto.EventMaskSubstructureRedirect|xproto.EventMaskSubstructureNotify),
		string(event.Bytes()))

	// Also try direct SetInputFocus as a fallback
	xproto.SetInputFocus(p.conn, xproto.InputFocusPointerRoot, p.window, xproto.TimeCurrentTime)
}

// applyAlwaysOnTop sends a client message to set/unset always-on-top state.
// Must be called with mutex held.
func (p *X11Popup) applyAlwaysOnTop() {
	if p.conn == nil || p.closed {
		return
	}

	// Send client message to window manager to set _NET_WM_STATE_ABOVE
	// action: 0 = remove, 1 = add
	action := uint32(0)
	if p.alwaysOnTop {
		action = 1
	}

	event := xproto.ClientMessageEvent{
		Format: x11Format32,
		Window: p.window,
		Type:   p.wmState,
		Data: xproto.ClientMessageDataUnionData32New([]uint32{
			action,
			uint32(p.wmStateAbove),
			0,
			1, // source indication: normal application
			0,
		}),
	}

	xproto.SendEvent(p.conn, false, p.screen.Root,
		uint32(xproto.EventMaskSubstructureRedirect|xproto.EventMaskSubstructureNotify),
		string(event.Bytes()))
}

// applySkipTaskbar sends a client message to add the skip-taskbar state.
// This ensures the window doesn't appear in the taskbar even on first show.
// Must be called with mutex held.
func (p *X11Popup) applySkipTaskbar() {
	if p.conn == nil || p.closed {
		return
	}

	// Send client message to window manager to add _NET_WM_STATE_SKIP_TASKBAR
	// action: 1 = add
	event := xproto.ClientMessageEvent{
		Format: x11Format32,
		Window: p.window,
		Type:   p.wmState,
		Data: xproto.ClientMessageDataUnionData32New([]uint32{
			1, // action: add
			uint32(p.wmStateSkipTaskbar),
			0,
			1, // source indication: normal application
			0,
		}),
	}

	xproto.SendEvent(p.conn, false, p.screen.Root,
		uint32(xproto.EventMaskSubstructureRedirect|xproto.EventMaskSubstructureNotify),
		string(event.Bytes()))
}

// eventLoop handles X11 events.
func (p *X11Popup) eventLoop() {
	defer p.wg.Done()

	events := make(chan xgb.Event, 1)

	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer close(events)
		for {
			p.mu.Lock()
			closed := p.closed
			conn := p.conn
			p.mu.Unlock()

			if closed || conn == nil {
				return
			}

			ev, err := conn.WaitForEvent()
			if ev == nil && err == nil {
				// Connection closed - check if we're shutting down
				p.mu.Lock()
				closed := p.closed
				p.mu.Unlock()
				if !closed {
					slog.Error("X11 connection closed unexpectedly")
				}
				return
			}
			if err != nil {
				slog.Debug("X11 protocol error", "error", err)
			}
			if ev != nil {
				select {
				case events <- ev:
				case <-p.quit:
					return
				}
			}
		}
	}()

	for {
		select {
		case <-p.quit:
			return
		case ev, ok := <-events:
			if !ok {
				return
			}
			p.handleEvent(ev)
		}
	}
}

// handleEvent processes a single X11 event.
func (p *X11Popup) handleEvent(ev xgb.Event) {
	switch e := ev.(type) {
	case xproto.ExposeEvent:
		if e.Count == 0 {
			p.mu.Lock()
			if p.visible && !p.closed {
				p.render()
			}
			p.mu.Unlock()
		}

	case xproto.ButtonPressEvent:
		p.mu.Lock()
		if !p.visible || p.closed || p.bindMode {
			p.mu.Unlock()
			return
		}

		x := int(e.EventX)
		y := int(e.EventY)

		// Check for scroll wheel (button 4 = scroll up, button 5 = scroll down)
		if e.Detail == x11ButtonScrollUp {
			if p.scrollOffset > 0 {
				p.scrollOffset--
				p.render()
			}
			p.mu.Unlock()
			return
		} else if e.Detail == x11ButtonScrollDown {
			gridTop := p.popupPadding + p.searchBarH + p.popupPadding
			gridHeight := p.popupHeight - gridTop - p.popupPadding
			cellSize := p.emojiSize + p.emojiSpacing
			visibleRows := gridHeight / cellSize
			totalRows := (len(p.filteredIdx) + emojiCols - 1) / emojiCols
			maxScroll := totalRows - visibleRows
			if maxScroll < 0 {
				maxScroll = 0
			}

			if p.scrollOffset < maxScroll {
				p.scrollOffset++
				p.render()
			}
			p.mu.Unlock()
			return
		}

		// Right-click: enter bind mode
		if e.Detail == 3 {
			if !p.bindMode {
				emojiIdx, _ := p.getEmojiAt(x, y)
				if emojiIdx >= 0 {
					// Grab keyboard to capture the next key press for hotkey binding.
					// The grab is released in handleKeyPress once a key is assigned or
					// binding is cancelled (Escape/right-click).
					cookie := xproto.GrabKeyboard(p.conn, true, p.window, xproto.TimeCurrentTime,
						xproto.GrabModeAsync, xproto.GrabModeAsync)
					reply, err := cookie.Reply()
					if err != nil || reply == nil || reply.Status != xproto.GrabStatusSuccess {
						p.mu.Unlock()
						return
					}
					p.bindMode = true
					p.bindEmojiIdx = emojiIdx
					_, p.bindHadPrior = p.hotkeys[p.allEmojis[emojiIdx].Name]
					p.render()
					if p.portal != nil {
						p.portal.setBindMode(true)
						portal := p.portal
						p.mu.Unlock()
						go portal.unbindAll()
						return
					}
				}
			}
			p.mu.Unlock()
			return
		}

		// Check if an emoji or star was clicked
		emojiIdx, isStarClick := p.getEmojiAt(x, y)
		var emojiName string
		var emojiHash uint16
		if emojiIdx >= 0 {
			if isStarClick {
				emojiName = p.allEmojis[emojiIdx].Name
			} else {
				emojiHash = p.allEmojis[emojiIdx].Hash
			}
		}
		p.mu.Unlock()

		if emojiIdx >= 0 {
			if isStarClick {
				// Toggle favorite
				select {
				case p.favoriteToggle <- emojiName:
				default:
				}
			} else {
				// Emoji clicked - send hash
				select {
				case p.emojiClick <- emojiHash:
				default:
				}
			}
		}

	case xproto.FocusOutEvent:
		// Filter out spurious focus events
		// NotifyGrab (1) and NotifyUngrab (2) are from pointer/keyboard grabs
		// NotifyPointer (5) is from pointer warping
		// We only care about NotifyNormal (0) and NotifyWhileGrabbed (3)
		if e.Mode != xproto.NotifyModeNormal && e.Mode != xproto.NotifyModeWhileGrabbed {
			return
		}
		// NotifyInferior means focus moved to a child window (not applicable here, but filter anyway)
		if e.Detail == xproto.NotifyDetailInferior {
			return
		}

		p.mu.Lock()
		visible := p.visible
		closed := p.closed
		closeOnFocus := p.closeOnFocusLoss
		seq := p.showSeq
		wasCancellingBind := false
		if p.bindMode {
			p.bindMode = false
			wasCancellingBind = true
			xproto.UngrabKeyboard(p.conn, xproto.TimeCurrentTime)
			if p.portal != nil {
				p.portal.setBindMode(false)
			}
			if visible && !closed {
				p.render()
			}
		}
		portal := p.portal
		var rebindBindings []config.HotkeyBinding
		if wasCancellingBind && portal != nil {
			rebindBindings = make([]config.HotkeyBinding, 0, len(p.hotkeys))
			for _, b := range p.hotkeys {
				rebindBindings = append(rebindBindings, b)
			}
		}
		p.mu.Unlock()

		if len(rebindBindings) > 0 {
			go portal.bindShortcuts(rebindBindings)
		}

		if visible && !closed && closeOnFocus {
			p.mu.Lock()
			stale := p.showSeq != seq
			p.mu.Unlock()
			if stale {
				return
			}
			p.Hide()
			select {
			case p.dismiss <- struct{}{}:
			default:
			}
		}

	case xproto.KeyPressEvent:
		// Check if this is a global hotkey event on the root window
		if e.Event == p.screen.Root {
			p.handleGlobalHotkey(e)
			return
		}

		p.mu.Lock()
		if !p.visible || p.closed {
			p.mu.Unlock()
			return
		}

		// Bind mode key handling
		if p.bindMode {
			p.handleBindModeKey(e.Detail, e.State)
			p.mu.Unlock()
			return
		}

		// Handle key press for search
		keycode := e.Detail
		state := e.State

		// Convert keycode to character using X server's keyboard mapping
		char := p.keycodeToChar(keycode, state)

		if keycode == xkKeycodeBackspace {
			if len(p.searchText) > 0 {
				p.searchText = p.searchText[:len(p.searchText)-1]
				p.filteredIdx = ui.FilterEmojis(p.allEmojis, p.searchIndex, p.favorites, p.searchText)
				p.scrollOffset = 0
				p.render()
			}
		} else if keycode == xkKeycodeEscape {
			p.mu.Unlock()
			p.Hide()
			select {
			case p.dismiss <- struct{}{}:
			default:
			}
			return
		} else if char >= 0x20 && char <= 0x7E {
			if len(p.searchText) < ui.MaxSearchLen {
				p.searchText += string(char)
				p.filteredIdx = ui.FilterEmojis(p.allEmojis, p.searchIndex, p.favorites, p.searchText)
				p.scrollOffset = 0
				p.render()
			}
		}

		p.mu.Unlock()

	case xproto.ClientMessageEvent:
		// Handle WM_DELETE_WINDOW - just hide the popup instead of closing the app
		if e.Type == p.wmProtocols {
			data := e.Data.Data32
			if len(data) > 0 && xproto.Atom(data[0]) == p.wmDeleteWindow {
				p.Hide()
				select {
				case p.dismiss <- struct{}{}:
				default:
				}
			}
		}

	case xproto.UnmapNotifyEvent:
		// Window was unmapped (hidden) - update visible state
		// Only handle events for our own window
		if e.Window != p.window {
			return
		}
		p.mu.Lock()
		p.visible = false
		p.mu.Unlock()

	case xproto.MapNotifyEvent:
		// Window was mapped (shown) - set focus, apply window states, and render
		// Only handle events for our own window
		if e.Window != p.window {
			return
		}
		p.mu.Lock()
		if !p.closed && p.conn != nil {
			p.visible = true
			// Apply skip-taskbar state via client message to ensure it takes effect
			// This is needed because some window managers don't honor the property
			// set before mapping, especially on first show
			p.applySkipTaskbar()
			// Request focus via EWMH protocol (more reliable with modern WMs)
			p.requestFocus()
			// Apply always-on-top state after focus is set
			p.applyAlwaysOnTop()
			p.render()
			p.conn.Sync()
		}
		p.mu.Unlock()

	case xproto.MappingNotifyEvent:
		// Keyboard layout changed - refresh the mapping
		if e.Request == xproto.MappingKeyboard {
			p.mu.Lock()
			if !p.closed && p.conn != nil {
				p.refreshKeyboardMapping()
			}
			p.mu.Unlock()
		}
	}
}

// keycodeToChar converts X11 keycode to character using the X server's keyboard mapping.
// This properly supports all keyboard layouts (AZERTY, QWERTZ, Dvorak, etc.)
func (p *X11Popup) keycodeToChar(keycode xproto.Keycode, state uint16) rune {
	if p.keyboardMapping == nil {
		return 0
	}

	// Calculate index into keysym array
	keycodeIndex := int(keycode - p.minKeycode)
	keysymsPerKeycode := int(p.keyboardMapping.KeysymsPerKeycode)

	if keycodeIndex < 0 || keycodeIndex*keysymsPerKeycode >= len(p.keyboardMapping.Keysyms) {
		return 0
	}

	// Determine which keysym index to use based on modifiers
	// Index 0 = unshifted, Index 1 = shifted
	// Index 2/3 = Mode_switch (AltGr) variants
	shift := state&xproto.ModMaskShift != 0
	capsLock := state&xproto.ModMaskLock != 0
	// Mod5 is typically AltGr/Mode_switch
	modeSwitch := state&xproto.ModMask5 != 0

	keysymIndex := 0
	if modeSwitch {
		keysymIndex = 2
		if shift {
			keysymIndex = 3
		}
	} else if shift {
		keysymIndex = 1
	}

	// Ensure we don't exceed the keysyms per keycode
	if keysymIndex >= keysymsPerKeycode {
		keysymIndex = 0
	}

	offset := keycodeIndex*keysymsPerKeycode + keysymIndex
	keysym := p.keyboardMapping.Keysyms[offset]

	// If the shifted keysym is NoSymbol, fall back to unshifted
	if keysym == 0 && keysymIndex > 0 {
		keysym = p.keyboardMapping.Keysyms[keycodeIndex*keysymsPerKeycode]
	}

	// Convert keysym to rune
	return p.keysymToRune(keysym, shift, capsLock)
}

// keysymToRune converts an X11 keysym to a printable ASCII rune.
// Non-ASCII keysyms return 0 since the search index only contains ASCII names.
func (p *X11Popup) keysymToRune(keysym xproto.Keysym, shift, capsLock bool) rune {
	// Printable ASCII range (0x0020-0x007E)
	if keysym >= 0x0020 && keysym <= 0x007E {
		r := rune(keysym)
		if capsLock && !shift && r >= 'a' && r <= 'z' {
			return r - asciiCaseOffset // CapsLock alone: lowercase -> uppercase
		}
		if capsLock && shift && r >= 'A' && r <= 'Z' {
			return r + asciiCaseOffset // CapsLock + Shift cancel: uppercase -> lowercase
		}
		return r
	}

	return 0
}

// refreshKeyboardMapping re-fetches the keyboard mapping from the X server.
// Called when a MappingNotify event indicates the keyboard layout changed.
func (p *X11Popup) refreshKeyboardMapping() {
	setup := xproto.Setup(p.conn)
	maxKeycode := setup.MaxKeycode

	keymapReply, err := xproto.GetKeyboardMapping(p.conn, p.minKeycode, byte(maxKeycode-p.minKeycode+1)).Reply()
	if err != nil {
		return // Keep using the old mapping on error
	}
	p.keyboardMapping = keymapReply
}

// OnHotkeyBind returns the hotkey bind event channel.
func (p *X11Popup) OnHotkeyBind() <-chan platform.HotkeyBindEvent {
	return p.hotkeyBind
}

// OnGlobalHotkey returns the global hotkey channel.
func (p *X11Popup) OnGlobalHotkey() <-chan string {
	return p.globalHotkey
}

// UpdateHotkeys updates badge display and registers/re-registers global hotkeys.
func (p *X11Popup) UpdateHotkeys(bindings []config.HotkeyBinding) {
	p.mu.Lock()

	if p.conn == nil || p.closed {
		p.mu.Unlock()
		return
	}

	// Update badge map
	p.hotkeys = make(map[string]config.HotkeyBinding, len(bindings))
	for _, b := range bindings {
		p.hotkeys[b.EmojiName] = b
	}

	// Portal mode: skip XGrabKey, delegate to portal async
	if p.portal != nil {
		bindingsCopy := make([]config.HotkeyBinding, len(bindings))
		copy(bindingsCopy, bindings)
		if p.visible && !p.closed {
			p.render()
		}
		portal := p.portal
		p.mu.Unlock()
		go portal.bindShortcuts(bindingsCopy)
		return
	}

	// X11 mode: ungrab previous hotkeys, grab new ones.
	// Each key must be grabbed/ungrabbed with all combinations of NumLock (Mod2)
	// and CapsLock (Lock) because X11 treats lock modifiers as part of the grab state.
	for _, b := range p.registeredHotkeys {
		kc := p.charToKeycode(b.Key[0])
		if kc == 0 {
			continue
		}
		mods := p.hotkeyMods(b)
		for _, extra := range []uint16{0, ModMask2, ModMaskLock, ModMask2 | ModMaskLock} {
			xproto.UngrabKey(p.conn, kc, p.screen.Root, mods|extra)
		}
	}

	// Grab new hotkeys
	p.registeredHotkeys = make([]config.HotkeyBinding, len(bindings))
	copy(p.registeredHotkeys, bindings)
	p.hotkeyLookup = make(map[string]string, len(bindings)*4)

	for _, b := range bindings {
		kc := p.charToKeycode(b.Key[0])
		if kc == 0 {
			slog.Debug("hotkey keycode not found", "key", b.Key)
			continue
		}
		mods := p.hotkeyMods(b)
		for _, extra := range []uint16{0, ModMask2, ModMaskLock, ModMask2 | ModMaskLock} {
			xproto.GrabKey(p.conn, true, p.screen.Root, mods|extra, kc,
				xproto.GrabModeAsync, xproto.GrabModeAsync)
			key := fmt.Sprintf("%d:%d", mods|extra, kc)
			p.hotkeyLookup[key] = b.EmojiName
		}
	}

	if p.visible && !p.closed {
		p.render()
	}
	p.mu.Unlock()
}

// hotkeyMods returns the X11 modifier mask for a hotkey binding.
func (p *X11Popup) hotkeyMods(b config.HotkeyBinding) uint16 {
	var mods uint16
	if b.Ctrl {
		mods |= ModMaskControl
	}
	if b.Alt {
		mods |= ModMask1
	}
	return mods
}

// charToKeycode converts an ASCII char to an X11 keycode by scanning the keyboard mapping.
func (p *X11Popup) charToKeycode(ch byte) xproto.Keycode {
	if p.keyboardMapping == nil {
		return 0
	}

	// Keysym for printable ASCII is the char value (possibly lowercase)
	target := xproto.Keysym(ch)
	// Also check uppercase variant
	targetUpper := target
	if ch >= 'a' && ch <= 'z' {
		targetUpper = xproto.Keysym(ch - asciiCaseOffset)
	}

	keysymsPerKeycode := int(p.keyboardMapping.KeysymsPerKeycode)
	numKeycodes := len(p.keyboardMapping.Keysyms) / keysymsPerKeycode

	for i := 0; i < numKeycodes; i++ {
		for j := 0; j < keysymsPerKeycode; j++ {
			ks := p.keyboardMapping.Keysyms[i*keysymsPerKeycode+j]
			if ks == target || ks == targetUpper {
				return xproto.Keycode(int(p.minKeycode) + i)
			}
		}
	}
	return 0
}

// handleBindModeKey processes a keypress while in bind mode. Must be called with mu held.
func (p *X11Popup) handleBindModeKey(keycode xproto.Keycode, state uint16) {
	emojiName := p.allEmojis[p.bindEmojiIdx].Name

	if keycode == xkKeycodeEscape {
		p.bindMode = false
		xproto.UngrabKeyboard(p.conn, xproto.TimeCurrentTime)
		if p.portal != nil {
			p.portal.setBindMode(false)
		}
		p.render()
		if p.bindHadPrior {
			// Unbind: main.go will call UpdateHotkeys which rebinds via portal
			select {
			case p.hotkeyBind <- platform.HotkeyBindEvent{EmojiName: emojiName, Unbind: true}:
			default:
			}
		} else if p.portal != nil {
			// Cancel on unbound emoji: rebind existing hotkeys via portal
			bindings := make([]config.HotkeyBinding, 0, len(p.hotkeys))
			for _, b := range p.hotkeys {
				bindings = append(bindings, b)
			}
			portal := p.portal
			go portal.bindShortcuts(bindings)
		}
		return
	}

	ctrl := state&ModMaskControl != 0
	alt := state&ModMask1 != 0

	if !ctrl && !alt {
		return
	}

	// Convert keycode to char (ignore modifier state for base char)
	char := p.keycodeToChar(keycode, 0)
	if char < 0x20 || char > 0x7E {
		return
	}

	key := string(char)
	if char >= 'A' && char <= 'Z' {
		key = string(char + asciiCaseOffset) // store lowercase
	}

	p.bindMode = false
	xproto.UngrabKeyboard(p.conn, xproto.TimeCurrentTime)
	if p.portal != nil {
		p.portal.setBindMode(false)
	}
	binding := &config.HotkeyBinding{
		Ctrl:      ctrl,
		Alt:       alt,
		Key:       key,
		EmojiName: emojiName,
	}
	p.render()

	select {
	case p.hotkeyBind <- platform.HotkeyBindEvent{EmojiName: emojiName, Binding: binding}:
	default:
	}
}

// handleGlobalHotkey dispatches a global hotkey event from the root window.
func (p *X11Popup) handleGlobalHotkey(e xproto.KeyPressEvent) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Strip NumLock (Mod2) and CapsLock (Lock) from state to normalize
	cleanState := e.State & ^uint16(ModMask2|ModMaskLock)
	key := fmt.Sprintf("%d:%d", cleanState, e.Detail)

	if name, ok := p.hotkeyLookup[key]; ok {
		select {
		case p.globalHotkey <- name:
		default:
		}
	}
}

// fillRectAlpha draws a semi-transparent rectangle over existing content.
func (p *X11Popup) fillRectAlpha(dst []byte, x, y, w, h int, color uint32, alpha uint8) {
	if x < 0 {
		w += x
		x = 0
	}
	if y < 0 {
		h += y
		y = 0
	}
	if x+w > p.popupWidth {
		w = p.popupWidth - x
	}
	if y+h > p.popupHeight {
		h = p.popupHeight - y
	}
	if w <= 0 || h <= 0 {
		return
	}

	sb := uint32(color & byteMask)
	sg := uint32((color >> shift8) & byteMask)
	sr := uint32((color >> shift16) & byteMask)
	a := uint32(alpha)
	inv := 255 - a

	for dy := range h {
		rowOff := (y+dy)*p.popupWidth*render.BytesPerPixel + x*render.BytesPerPixel
		for dx := range w {
			idx := rowOff + dx*render.BytesPerPixel
			dst[idx] = uint8((sb*a + uint32(dst[idx])*inv + 127) / 255)
			dst[idx+1] = uint8((sg*a + uint32(dst[idx+1])*inv + 127) / 255)
			dst[idx+2] = uint8((sr*a + uint32(dst[idx+2])*inv + 127) / 255)
			dst[idx+3] = 0xFF
		}
	}
}
