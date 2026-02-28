//go:build windows

package windows

import (
	"bytes"
	"fmt"
	"log/slog"
	"runtime"

	"image"
	_ "image/png"
	"sync"
	"syscall"
	"unsafe"

	"fizz/assets"
	"fizz/config"
	"fizz/platform"
	"fizz/render"
	"fizz/search"
	"fizz/types"
	"fizz/ui"
)

var (
	procSetWindowLongPtrW        = user32.NewProc("SetWindowLongPtrW")
	procGetWindowLongPtrW        = user32.NewProc("GetWindowLongPtrW")
	procSetFocus                 = user32.NewProc("SetFocus")
	procSetForegroundWindow      = user32.NewProc("SetForegroundWindow")
	procMoveWindow               = user32.NewProc("MoveWindow")
	procInvalidateRect           = user32.NewProc("InvalidateRect")
	procBeginPaint               = user32.NewProc("BeginPaint")
	procEndPaint                 = user32.NewProc("EndPaint")
	procGetCursorPos             = user32.NewProc("GetCursorPos")
	procSetCapture               = user32.NewProc("SetCapture")
	procReleaseCapture           = user32.NewProc("ReleaseCapture")
	procSetWindowPos             = user32.NewProc("SetWindowPos")
	procSendMessageW             = user32.NewProc("SendMessageW")
	procCreateIconFromResourceEx = user32.NewProc("CreateIconFromResourceEx")
	procDestroyIcon              = user32.NewProc("DestroyIcon")
	procLoadImageW               = user32.NewProc("LoadImageW")
	procGetClientRect            = user32.NewProc("GetClientRect")
	procAdjustWindowRect         = user32.NewProc("AdjustWindowRect")
	procCreateIconIndirect       = user32.NewProc("CreateIconIndirect")
	procLoadCursorW              = user32.NewProc("LoadCursorW")
	procGetKeyState              = user32.NewProc("GetKeyState")
	procMapVirtualKeyW           = user32.NewProc("MapVirtualKeyW")
	procRegisterHotKey           = user32.NewProc("RegisterHotKey")
	procUnregisterHotKey         = user32.NewProc("UnregisterHotKey")
	procPostMessageW             = user32.NewProc("PostMessageW")
	procGetDIBits                = gdi32.NewProc("GetDIBits")
	procCreateBitmap             = gdi32.NewProc("CreateBitmap")
	procBitBlt                   = gdi32.NewProc("BitBlt")
)

const (
	WM_PAINT        = 0x000F
	WM_LBUTTONDOWN  = 0x0201
	WM_RBUTTONDOWN  = 0x0204
	WM_KEYDOWN      = 0x0100
	WM_CHAR         = 0x0102
	WM_KILLFOCUS    = 0x0008
	WM_DESTROY      = 0x0002
	WM_CLOSE        = 0x0010
	WM_MOUSEWHEEL   = 0x020A
	WM_ERASEBKGND   = 0x0014
	WM_SETICON      = 0x0080
	WM_HOTKEY       = 0x0312
	WM_APP          = 0x8000

	// Custom app messages
	wmAppShow     = WM_APP + 1 // Show the popup (posted from non-pump goroutines)
	wmAppSetZOrder = WM_APP + 2 // Update always-on-top z-order

	VK_ESCAPE  = 0x1B
	VK_BACK    = 0x08
	VK_CONTROL = 0x11
	VK_MENU    = 0x12

	MAPVK_VK_TO_CHAR = 2

	MOD_ALT      = 0x0001
	MOD_CONTROL  = 0x0002
	MOD_NOREPEAT = 0x4000

	GWLP_USERDATA = ^uintptr(20) // -21
	GWLP_WNDPROC  = ^uintptr(3)  // -4

	HWND_TOPMOST   = ^uintptr(0)     // -1
	HWND_NOTOPMOST = ^uintptr(0) - 1 // -2
	SWP_NOMOVE     = 0x0002
	SWP_NOSIZE     = 0x0001
	SWP_NOACTIVATE = 0x0010

	// Window styles for normal window with title bar
	WS_OVERLAPPED  = 0x00000000
	WS_CAPTION     = 0x00C00000
	WS_SYSMENU     = 0x00080000
	WS_MINIMIZEBOX = 0x00020000

	// System metrics
	SM_CYCAPTION = 4
	SM_CYFRAME   = 33
	SM_CXFRAME   = 32

	// Icon constants
	ICON_SMALL      = 0
	ICON_BIG        = 1
	IMAGE_ICON      = 1
	LR_DEFAULTCOLOR = 0x00000000

	// Cursor
	IDC_ARROW = 32512

	// ShowWindow commands
	SW_HIDE   = 0
	SW_SHOWNA = 8

	// Color constants (0xRRGGBB format, written as BGRA into DIB sections)
	popupBgColorWin      = ui.ColorPopupBgDark
	searchBgColorWin     = ui.ColorPopupBgMedium
	searchTxtColorWin    = ui.ColorTextWhite
	searchPlaceholderWin = ui.ColorGray
	starFillColorWin     = ui.ColorStarYellow
	starOutlineClrWin    = ui.ColorGray
	scrollbarColorWin    = ui.ColorPopupBgLight
	scrollbarThumbWin    = ui.ColorGray
)

const emojiCols = ui.EmojiCols

type PAINTSTRUCT struct {
	HDC         syscall.Handle
	FErase      int32
	RcPaint     RECT
	FRestore    int32
	FIncUpdate  int32
	RgbReserved [32]byte
}

// Win32Popup implements the Popup interface for Windows
type Win32Popup struct {
	hwnd      syscall.Handle
	ownerHwnd syscall.Handle
	hdc       syscall.Handle
	memDC     syscall.Handle
	hBitmap   syscall.Handle
	hIcon     syscall.Handle
	pixels    unsafe.Pointer

	textRenderer *ui.TextRenderer

	allEmojis   []assets.Emoji // Immutable after init; safe to read without lock
	searchIndex *search.Index
	scaledImages map[types.EmojiID]*image.RGBA
	starFilled   *image.RGBA
	starOutline  *image.RGBA
	favorites    map[string]bool
	searchText   string
	filteredIdx  []int
	scrollOffset int
	iconData     []byte

	scaleFactor  int
	searchBarH   int
	emojiSize    int
	emojiSpacing int
	starSize     int
	popupPadding int
	scrollbarW   int

	width        int
	height       int
	clientWidth  int
	clientHeight int
	monitorX     int
	monitorY     int
	monitorW     int
	monitorH     int

	emojiClick       chan uint16
	favoriteToggle   chan string
	dismiss          chan struct{}
	done             chan struct{}
	pumpReady        chan struct{}
	initDone         chan error
	pumpThreadID     uintptr
	visible          bool
	closed           bool
	started          bool
	closeOnFocusLoss bool
	alwaysOnTop      bool

	// Show parameters staged by Show(), consumed by wmAppShow on the pump thread.
	showX, showY     int
	showZOrder       uintptr

	mu               sync.Mutex

	oldWndProc uintptr

	// Bind mode state
	bindMode     bool
	bindEmojiIdx int
	bindHadPrior bool

	// Hotkey data
	hotkeys              map[string]config.HotkeyBinding // emoji name -> binding
	hotkeyBind           chan platform.HotkeyBindEvent
	globalHotkey         chan string
	hotkeyIDToEmoji      map[int]string          // hotkey ID -> emoji name, pump thread only
	pendingHotkeys       []config.HotkeyBinding // set by UpdateHotkeys, consumed by pump
	hotkeyUpdatePending  bool
}

// defWndProc is a minimal window procedure for the hidden owner window
func defWndProc(hwnd syscall.Handle, msg uint32, wParam, lParam uintptr) uintptr {
	ret, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wParam, lParam)
	return ret
}

// popupFromHwnd retrieves the Win32Popup pointer stored in GWLP_USERDATA.
func popupFromHwnd(hwnd syscall.Handle) *Win32Popup {
	ptr, _, _ := procGetWindowLongPtrW.Call(uintptr(hwnd), GWLP_USERDATA)
	if ptr == 0 {
		return nil
	}
	return (*Win32Popup)(unsafe.Pointer(ptr))
}

// NewWin32Popup creates a new Windows popup
func NewWin32Popup(emojis []assets.Emoji, favorites []string, iconData []byte, scaleFactor int) *Win32Popup {
	favMap := make(map[string]bool)
	for _, f := range favorites {
		favMap[f] = true
	}

	sf := scaleFactor
	p := &Win32Popup{
		allEmojis:        emojis,
		searchIndex:      search.NewIndex(emojis),
		favorites:        favMap,
		iconData:         iconData,
		clientWidth:      ui.PopupWidth * sf,
		clientHeight:     ui.PopupHeight * sf,
		scaleFactor:      sf,
		searchBarH:       ui.SearchBarHeight * sf,
		emojiSize:        ui.EmojiSize * sf,
		emojiSpacing:     ui.EmojiSpacing * sf,
		starSize:         ui.StarSize * sf,
		popupPadding:     ui.PopupPadding * sf,
		scrollbarW:       ui.ScrollbarWidth * sf,
		emojiClick:       make(chan uint16, 10),
		favoriteToggle:   make(chan string, 10),
		dismiss:          make(chan struct{}, 1),
		done:             make(chan struct{}),
		pumpReady:        make(chan struct{}),
		initDone:         make(chan error, 1),
		closeOnFocusLoss: true, // Default to closing on focus loss
		alwaysOnTop:      true, // Default to always on top
		hotkeys:          make(map[string]config.HotkeyBinding),
		hotkeyBind:       make(chan platform.HotkeyBindEvent, 10),
		globalHotkey:     make(chan string, 10),
	}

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

// Init initializes the popup window. Window creation and the message pump run
// on a dedicated OS thread so that DestroyWindow is called from the same thread
// that created the window, as required by Win32.
func (p *Win32Popup) Init() error {
	p.mu.Lock()
	p.started = true
	p.mu.Unlock()
	go p.messagePump()
	return <-p.initDone
}

// createWindow creates the Win32 popup window and GDI resources.
// Must be called from the OS thread that will run the message pump.
func (p *Win32Popup) createWindow() error {
	hInstance, _, _ := procGetModuleHandleW.Call(0)

	// Calculate window size to get desired client area
	// Window style: overlapped window with caption and system menu, no resize/maximize/minimize
	windowStyle := uintptr(WS_OVERLAPPED | WS_CAPTION | WS_SYSMENU)
	exStyle := uintptr(WS_EX_TOPMOST)

	// Calculate required window size for desired client area
	rect := RECT{0, 0, int32(p.clientWidth), int32(p.clientHeight)}
	procAdjustWindowRect.Call(uintptr(unsafe.Pointer(&rect)), windowStyle, 0)
	p.width = int(rect.Right - rect.Left)
	p.height = int(rect.Bottom - rect.Top)

	// Create a hidden owner window - windows owned by another window don't appear in taskbar
	ownerClassName, _ := syscall.UTF16PtrFromString("FizzOwner")
	ownerWc := WNDCLASSEXW{
		CbSize:        uint32(unsafe.Sizeof(WNDCLASSEXW{})),
		LpfnWndProc:   syscall.NewCallback(defWndProc),
		HInstance:     syscall.Handle(hInstance),
		LpszClassName: ownerClassName,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&ownerWc)))

	ownerHwnd, _, _ := procCreateWindowExW.Call(
		0,
		uintptr(unsafe.Pointer(ownerClassName)),
		0,
		WS_OVERLAPPED,
		0, 0, 0, 0,
		0, 0,
		hInstance,
		0,
	)
	p.ownerHwnd = syscall.Handle(ownerHwnd)

	// Load icon and cursor before creating window so we can set them on the class
	hIcon := p.loadIcon()
	hCursor, _, _ := procLoadCursorW.Call(0, IDC_ARROW)

	className, _ := syscall.UTF16PtrFromString("FizzPopup")
	wc := WNDCLASSEXW{
		CbSize:        uint32(unsafe.Sizeof(WNDCLASSEXW{})),
		LpfnWndProc:   syscall.NewCallback(popupWndProc),
		HInstance:     syscall.Handle(hInstance),
		LpszClassName: className,
		HCursor:       syscall.Handle(hCursor),
		HbrBackground: syscall.Handle(1), // COLOR_WINDOW stock brush
		HIcon:         hIcon,
		HIconSm:       hIcon,
	}

	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	windowName, _ := syscall.UTF16PtrFromString("Fizz")

	hwnd, _, err := procCreateWindowExW.Call(
		exStyle,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(windowName)),
		windowStyle,
		0, 0,
		uintptr(p.width), uintptr(p.height),
		uintptr(ownerHwnd), // Owner window - prevents taskbar appearance
		0,
		hInstance,
		0,
	)
	if hwnd == 0 {
		return fmt.Errorf("CreateWindowEx failed: %v", err)
	}
	p.hwnd = syscall.Handle(hwnd)
	p.hIcon = hIcon

	procSetWindowLongPtrW.Call(uintptr(p.hwnd), GWLP_USERDATA, uintptr(unsafe.Pointer(p)))

	hdc, _, err := procGetDC.Call(hwnd)
	if hdc == 0 {
		procDestroyWindow.Call(hwnd)
		return fmt.Errorf("GetDC failed: %v", err)
	}
	p.hdc = syscall.Handle(hdc)

	memDC, _, err := procCreateCompatibleDC.Call(hdc)
	if memDC == 0 {
		procReleaseDC.Call(hwnd, hdc)
		procDestroyWindow.Call(hwnd)
		return fmt.Errorf("CreateCompatibleDC failed: %v", err)
	}
	p.memDC = syscall.Handle(memDC)

	bmi := BITMAPINFO{
		BmiHeader: BITMAPINFOHEADER{
			BiSize:        uint32(unsafe.Sizeof(BITMAPINFOHEADER{})),
			BiWidth:       int32(p.clientWidth),
			BiHeight:      -int32(p.clientHeight),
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
	p.hBitmap = syscall.Handle(hBitmap)
	p.pixels = pixels

	procSelectObject.Call(uintptr(memDC), hBitmap)

	// Initialize text renderer with Go Mono TTF
	p.textRenderer = ui.NewTextRenderer(13 * p.scaleFactor)

	p.render()

	// Clear Windows' "app starting" (IDC_APPSTARTING) cursor feedback.
	// GUI-subsystem processes show a spinning cursor until a window is
	// shown; without this cycle the first real Show() inherits that
	// cursor for several seconds.
	procShowWindow.Call(hwnd, SW_SHOWNA)
	procShowWindow.Call(hwnd, SW_HIDE)

	return nil
}

// destroyWindow frees GDI resources and destroys the Win32 windows.
// Must be called from the same OS thread that created them.
func (p *Win32Popup) destroyWindow() {
	if p.memDC != 0 {
		procDeleteDC.Call(uintptr(p.memDC))
	}
	if p.hBitmap != 0 {
		procDeleteObject.Call(uintptr(p.hBitmap))
	}
	if p.hdc != 0 {
		procReleaseDC.Call(uintptr(p.hwnd), uintptr(p.hdc))
	}
	if p.hwnd != 0 {
		procDestroyWindow.Call(uintptr(p.hwnd))
	}
	if p.ownerHwnd != 0 {
		procDestroyWindow.Call(uintptr(p.ownerHwnd))
	}
	if p.hIcon != 0 {
		procDestroyIcon.Call(uintptr(p.hIcon))
	}
}

// loadIcon loads the window icon from ICO data and returns the handle
func (p *Win32Popup) loadIcon() syscall.Handle {
	if len(p.iconData) < 22 { // Minimum ICO header size
		return 0
	}

	// ICO file format:
	// 0-1: Reserved (0)
	// 2-3: Image type (1 = icon)
	// 4-5: Number of images
	// 6+: Image directory entries (16 bytes each)
	//   0: Width
	//   1: Height
	//   2: Color count
	//   3: Reserved
	//   4-5: Color planes
	//   6-7: Bits per pixel
	//   8-11: Image data size
	//   12-15: Offset to image data

	numImages := int(p.iconData[4]) | int(p.iconData[5])<<8
	if numImages == 0 {
		return 0
	}

	// Find the best icon (prefer 32x32, fall back to first)
	bestIdx := 0
	bestSize := 0
	for i := 0; i < numImages; i++ {
		entryOffset := 6 + i*16
		if entryOffset+16 > len(p.iconData) {
			break
		}
		width := int(p.iconData[entryOffset])
		if width == 0 {
			width = 256
		}
		// Prefer 32x32 for window icons
		if width == 32 {
			bestIdx = i
			break
		}
		if width > bestSize {
			bestSize = width
			bestIdx = i
		}
	}

	// Get the image data offset and size
	entryOffset := 6 + bestIdx*16
	imageSize := int(p.iconData[entryOffset+8]) | int(p.iconData[entryOffset+9])<<8 |
		int(p.iconData[entryOffset+10])<<16 | int(p.iconData[entryOffset+11])<<24
	imageOffset := int(p.iconData[entryOffset+12]) | int(p.iconData[entryOffset+13])<<8 |
		int(p.iconData[entryOffset+14])<<16 | int(p.iconData[entryOffset+15])<<24

	if imageOffset+imageSize > len(p.iconData) {
		return 0
	}

	// Extract the icon image data (DIB format)
	iconImageData := p.iconData[imageOffset : imageOffset+imageSize]

	// Create icon using CreateIconFromResourceEx
	hIcon, _, _ := procCreateIconFromResourceEx.Call(
		uintptr(unsafe.Pointer(&iconImageData[0])),
		uintptr(len(iconImageData)),
		1,          // fIcon = TRUE (icon, not cursor)
		0x00030000, // version
		0, 0,       // use default size
		LR_DEFAULTCOLOR,
	)

	return syscall.Handle(hIcon)
}

func popupWndProc(hwnd syscall.Handle, msg uint32, wParam, lParam uintptr) uintptr {
	popup := popupFromHwnd(hwnd)
	if popup == nil {
		ret, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wParam, lParam)
		return ret
	}

	switch msg {
	case WM_ERASEBKGND:
		return 1

	case WM_PAINT:
		popup.onPaint()
		return 0

	case WM_LBUTTONDOWN:
		x := int(int16(lParam))
		y := int(int16(lParam >> 16))
		popup.onClick(x, y)
		return 0

	case WM_RBUTTONDOWN:
		x := int(int16(lParam))
		y := int(int16(lParam >> 16))
		popup.onRightClick(x, y)
		return 0

	case WM_MOUSEWHEEL:
		delta := int16((wParam >> 16) & 0xFFFF)
		popup.onScroll(delta)
		return 0

	case WM_KEYDOWN:
		popup.mu.Lock()
		if popup.bindMode {
			popup.handleBindModeKey(wParam)
			popup.mu.Unlock()
			return 0
		}
		popup.mu.Unlock()

		if wParam == VK_ESCAPE {
			popup.Hide()
			select {
			case popup.dismiss <- struct{}{}:
			default:
			}
		} else if wParam == VK_BACK {
			popup.mu.Lock()
			if !popup.visible || popup.closed {
				popup.mu.Unlock()
				return 0
			}
			if len(popup.searchText) > 0 {
				popup.searchText = popup.searchText[:len(popup.searchText)-1]
				popup.filteredIdx = ui.FilterEmojis(popup.allEmojis, popup.searchIndex, popup.favorites, popup.searchText)
				popup.scrollOffset = 0
				popup.render()
				popup.invalidate()
			}
			popup.mu.Unlock()
		}
		return 0

	case WM_CHAR:
		popup.mu.Lock()
		inBind := popup.bindMode
		popup.mu.Unlock()
		if inBind {
			return 0
		}

		char := rune(wParam)
		if char >= 0x20 && char <= 0x7E {
			popup.mu.Lock()
			if !popup.visible || popup.closed {
				popup.mu.Unlock()
				return 0
			}
			if len(popup.searchText) >= ui.MaxSearchLen {
				popup.mu.Unlock()
				return 0
			}
			popup.searchText += string(char)
			popup.filteredIdx = ui.FilterEmojis(popup.allEmojis, popup.searchIndex, popup.favorites, popup.searchText)
			popup.scrollOffset = 0
			popup.render()
			popup.invalidate()
			popup.mu.Unlock()
		}
		return 0

	case WM_HOTKEY:
		popup.mu.Lock()
		name, ok := popup.hotkeyIDToEmoji[int(wParam)]
		popup.mu.Unlock()
		if ok {
			select {
			case popup.globalHotkey <- name:
			default:
			}
		}
		return 0

	case WM_KILLFOCUS:
		popup.mu.Lock()
		visible := popup.visible
		closed := popup.closed
		closeOnFocus := popup.closeOnFocusLoss
		inBind := popup.bindMode
		if inBind {
			popup.bindMode = false
			// Re-register global hotkeys that were unregistered for bind mode
			popup.queueHotkeyReregistration()
			popup.render()
			popup.invalidate()
		}
		popup.mu.Unlock()
		if visible && !closed && closeOnFocus {
			popup.Hide()
			select {
			case popup.dismiss <- struct{}{}:
			default:
			}
		}
		return 0

	case WM_CLOSE:
		// Hide window instead of destroying it when X button is clicked
		popup.Hide()
		select {
		case popup.dismiss <- struct{}{}:
		default:
		}
		return 0

	case wmAppShow:
		popup.mu.Lock()
		if popup.closed {
			popup.mu.Unlock()
			return 0
		}
		popup.visible = true
		showHwnd := popup.hwnd
		x, y := popup.showX, popup.showY
		w, h := popup.width, popup.height
		z := popup.showZOrder
		popup.mu.Unlock()

		procSetWindowPos.Call(
			uintptr(showHwnd), z,
			uintptr(x), uintptr(y),
			uintptr(w), uintptr(h),
			0,
		)
		procShowWindow.Call(uintptr(showHwnd), SW_SHOW)
		procSetForegroundWindow.Call(uintptr(showHwnd))
		procSetFocus.Call(uintptr(showHwnd))
		return 0

	case wmAppSetZOrder:
		popup.mu.Lock()
		z := HWND_NOTOPMOST
		if popup.alwaysOnTop {
			z = HWND_TOPMOST
		}
		zHwnd := popup.hwnd
		popup.mu.Unlock()

		procSetWindowPos.Call(
			uintptr(zHwnd), z,
			0, 0, 0, 0,
			SWP_NOMOVE|SWP_NOSIZE|SWP_NOACTIVATE,
		)
		return 0
	}

	ret, _, _ := procDefWindowProcW.Call(uintptr(hwnd), uintptr(msg), wParam, lParam)
	return ret
}

func (p *Win32Popup) invalidate() {
	procInvalidateRect.Call(uintptr(p.hwnd), 0, 0)
}

func (p *Win32Popup) onScroll(delta int16) {
	p.mu.Lock()
	defer p.mu.Unlock()

	if !p.visible || p.closed || p.bindMode {
		return
	}

	gridTop := p.popupPadding + p.searchBarH + p.popupPadding
	gridHeight := p.clientHeight - gridTop - p.popupPadding
	cellSize := p.emojiSize + p.emojiSpacing
	visibleRows := gridHeight / cellSize
	totalRows := (len(p.filteredIdx) + emojiCols - 1) / emojiCols
	maxScroll := totalRows - visibleRows
	if maxScroll < 0 {
		maxScroll = 0
	}

	if delta > 0 && p.scrollOffset > 0 {
		p.scrollOffset--
		p.render()
		p.invalidate()
	} else if delta < 0 && p.scrollOffset < maxScroll {
		p.scrollOffset++
		p.render()
		p.invalidate()
	}
}

func (p *Win32Popup) messagePump() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer close(p.done)

	if err := p.createWindow(); err != nil {
		close(p.pumpReady)
		p.initDone <- err
		return
	}

	tid, _, _ := procGetCurrentThreadId.Call()
	p.pumpThreadID = tid
	close(p.pumpReady)
	p.initDone <- nil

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

		// Process pending hotkey registration on the pump thread
		p.mu.Lock()
		if p.hotkeyUpdatePending {
			p.hotkeyUpdatePending = false
			bindings := p.pendingHotkeys
			p.pendingHotkeys = nil
			p.mu.Unlock()
			p.applyHotkeyRegistration(bindings)
		} else {
			p.mu.Unlock()
		}
	}

	// Unregister all global hotkeys on the pump thread before destroying
	for id := range p.hotkeyIDToEmoji {
		procUnregisterHotKey.Call(uintptr(p.hwnd), uintptr(id))
	}

	p.destroyWindow()
}

func (p *Win32Popup) render() {
	if p.pixels == nil || p.closed {
		return
	}

	pixelSlice := unsafe.Slice((*byte)(p.pixels), p.clientWidth*p.clientHeight*4)

	// Fill background
	p.fillRect(pixelSlice, 0, 0, p.clientWidth, p.clientHeight, popupBgColorWin)

	// Draw search bar background (full width)
	p.fillRect(pixelSlice, p.popupPadding, p.popupPadding,
		p.clientWidth-2*p.popupPadding, p.searchBarH, searchBgColorWin)

	// Draw search text or placeholder
	p.drawSearchText(pixelSlice)

	// Draw emoji grid
	p.drawEmojiGrid(pixelSlice)

	// Draw scrollbar
	p.drawScrollbar(pixelSlice)

	// Draw bind mode overlay
	if p.bindMode {
		p.fillRectAlpha(pixelSlice, 0, 0, p.clientWidth, p.clientHeight, 0x000000, 180)
		m := p.textRenderer.Metrics()
		msg := "Press hotkey (Esc to cancel)"
		if p.bindHadPrior {
			msg = "Press hotkey or Esc to unbind"
		}
		textW := len(msg) * m.CharWidth
		tx := (p.clientWidth - textW) / 2
		ty := (p.clientHeight - m.Height) / 2
		p.textRenderer.DrawText(pixelSlice, p.clientWidth*4, tx, ty, msg, ui.ColorTextWhite)
	}
}

// drawSearchText draws the search text or placeholder into dst.
func (p *Win32Popup) drawSearchText(dst []byte) {
	m := p.textRenderer.Metrics()
	searchX := p.popupPadding + ui.SearchTextPadX*p.scaleFactor
	searchY := p.popupPadding + (p.searchBarH-m.Height)/2
	stride := p.clientWidth * 4

	if p.searchText == "" {
		p.textRenderer.DrawText(dst, stride, searchX, searchY, "Start typing to search...", searchPlaceholderWin)
	} else {
		p.textRenderer.DrawText(dst, stride, searchX, searchY, p.searchText, searchTxtColorWin)
		// Draw cursor after text
		cursorX := searchX + len(p.searchText)*m.CharWidth + 2
		p.fillRect(dst, cursorX, searchY, 2, m.Height, searchTxtColorWin)
	}
}

// drawEmojiGrid draws the emoji grid with stars and hotkey badges
func (p *Win32Popup) drawEmojiGrid(dst []byte) {
	gridTop := p.popupPadding + p.searchBarH + p.popupPadding
	gridHeight := p.clientHeight - gridTop - p.popupPadding
	cellSize := p.emojiSize + p.emojiSpacing
	visibleRows := gridHeight / cellSize
	m := p.textRenderer.Metrics()
	stride := p.clientWidth * 4

	for row := 0; row < visibleRows; row++ {
		for col := 0; col < emojiCols; col++ {
			idx := (p.scrollOffset+row)*emojiCols + col
			if idx >= len(p.filteredIdx) {
				return
			}

			emojiIdx := p.filteredIdx[idx]
			emoji := p.allEmojis[emojiIdx]

			x := p.popupPadding + col*cellSize
			y := gridTop + row*cellSize

			img := p.scaledImages[types.EmojiID(emoji.Hash)]

			var starImg *image.RGBA
			if p.favorites[emoji.Name] {
				starImg = p.starFilled
			} else {
				starImg = p.starOutline
			}
			ovX := p.emojiSize - p.starSize - 2
			ovY := 2

			if img != nil {
				p.drawEmoji(dst, img, x, y, p.emojiSize, p.emojiSize, starImg, ovX, ovY)
			}

			// Draw hotkey badge if bound
			if binding, ok := p.hotkeys[emoji.Name]; ok {
				label := binding.Label()
				badgeW := len(label)*m.CharWidth + 4
				badgeH := m.Height + 2
				badgeY := y + p.emojiSize - badgeH
				p.fillRectAlpha(dst, x, badgeY, badgeW, badgeH, 0x000000, 200)
				p.textRenderer.DrawText(dst, stride, x+2, badgeY+1, label, ui.ColorTextWhite)
			}
		}
	}
}

// drawScrollbar draws a visual scrollbar on the right edge
func (p *Win32Popup) drawScrollbar(dst []byte) {
	gridTop := p.popupPadding + p.searchBarH + p.popupPadding
	gridHeight := p.clientHeight - gridTop - p.popupPadding
	cellSize := p.emojiSize + p.emojiSpacing
	visibleRows := gridHeight / cellSize
	totalRows := (len(p.filteredIdx) + emojiCols - 1) / emojiCols

	// Only show scrollbar if there's content to scroll
	if totalRows <= visibleRows {
		return
	}

	scrollbarX := p.clientWidth - p.popupPadding - p.scrollbarW
	scrollbarY := gridTop

	// Draw scrollbar track
	p.fillRect(dst, scrollbarX, scrollbarY, p.scrollbarW, gridHeight, scrollbarColorWin)

	// Calculate thumb size and position
	thumbHeight := gridHeight * visibleRows / totalRows
	if thumbHeight < 20 {
		thumbHeight = 20 // Minimum thumb size
	}

	scrollableRange := totalRows - visibleRows
	thumbTravel := gridHeight - thumbHeight
	thumbY := scrollbarY
	if scrollableRange > 0 {
		thumbY = scrollbarY + (p.scrollOffset * thumbTravel / scrollableRange)
	}

	// Draw scrollbar thumb
	p.fillRect(dst, scrollbarX, thumbY, p.scrollbarW, thumbHeight, scrollbarThumbWin)
}

func (p *Win32Popup) fillRect(dst []byte, x, y, w, h int, color uint32) {
	// Clamp to buffer bounds.
	if x < 0 {
		w += x
		x = 0
	}
	if y < 0 {
		h += y
		y = 0
	}
	if x+w > p.clientWidth {
		w = p.clientWidth - x
	}
	if y+h > p.clientHeight {
		h = p.clientHeight - y
	}
	if w <= 0 || h <= 0 {
		return
	}

	b := byte(color & 0xFF)
	g := byte((color >> 8) & 0xFF)
	r := byte((color >> 16) & 0xFF)

	for dy := 0; dy < h; dy++ {
		rowOff := (y+dy)*p.clientWidth*4 + x*4
		for dx := 0; dx < w; dx++ {
			idx := rowOff + dx*4
			dst[idx] = b
			dst[idx+1] = g
			dst[idx+2] = r
			dst[idx+3] = 0xFF
		}
	}
}

func (p *Win32Popup) drawEmoji(dst []byte, img *image.RGBA, x, y, w, h int, overlay *image.RGBA, ovX, ovY int) {
	// Guard against layout bugs that would cause an out-of-bounds write.
	if x < 0 || y < 0 || x+w > p.clientWidth || y+h > p.clientHeight {
		slog.Warn("draw emoji bounds check failed",
			"x", x, "y", y, "w", w, "h", h,
			"clientWidth", p.clientWidth, "clientHeight", p.clientHeight,
		)
		return
	}

	bounds := img.Bounds()
	srcW := bounds.Dx()
	srcH := bounds.Dy()

	stride := p.clientWidth * 4

	if srcW != w || srcH != h {
		slog.Warn("draw emoji size mismatch, not pre-scaled", "srcW", srcW, "srcH", srcH, "dstW", w, "dstH", h)
		return
	}

	for dy := 0; dy < h; dy++ {
		srcRowOff := dy * img.Stride
		dstRowOff := (y+dy)*stride + x*4
		for dx := 0; dx < w; dx++ {
			srcIdx := srcRowOff + dx*4
			dstIdx := dstRowOff + dx*4

			r := uint32(img.Pix[srcIdx])
			g := uint32(img.Pix[srcIdx+1])
			b := uint32(img.Pix[srcIdx+2])
			a := uint32(img.Pix[srcIdx+3])

			r, g, b, a = render.BlendOverlay(r, g, b, a, overlay, dx, dy, ovX, ovY)

			if a == render.AlphaOpaque {
				dst[dstIdx+2] = uint8(r)
				dst[dstIdx+1] = uint8(g)
				dst[dstIdx] = uint8(b)
				dst[dstIdx+3] = 0xFF
			} else if a > 0 {
				invAlpha := render.AlphaOpaque - a
				dst[dstIdx] = uint8((b*a + uint32(dst[dstIdx])*invAlpha + render.AlphaRound) / render.AlphaOpaque)
				dst[dstIdx+1] = uint8((g*a + uint32(dst[dstIdx+1])*invAlpha + render.AlphaRound) / render.AlphaOpaque)
				dst[dstIdx+2] = uint8((r*a + uint32(dst[dstIdx+2])*invAlpha + render.AlphaRound) / render.AlphaOpaque)
				dst[dstIdx+3] = 0xFF
			}
		}
	}
}

func (p *Win32Popup) onPaint() {
	p.mu.Lock()
	defer p.mu.Unlock()

	var ps PAINTSTRUCT
	procBeginPaint.Call(uintptr(p.hwnd), uintptr(unsafe.Pointer(&ps)))

	procBitBlt.Call(
		uintptr(ps.HDC),
		0, 0,
		uintptr(p.clientWidth), uintptr(p.clientHeight),
		uintptr(p.memDC),
		0, 0,
		0x00CC0020, // SRCCOPY
	)

	procEndPaint.Call(uintptr(p.hwnd), uintptr(unsafe.Pointer(&ps)))
}

// getEmojiAt returns the emoji index at the given position, or -1 if none
func (p *Win32Popup) getEmojiAt(mx, my int) (emojiGlobalIdx int, isStarClick bool) {
	gridTop := p.popupPadding + p.searchBarH + p.popupPadding
	cellSize := p.emojiSize + p.emojiSpacing

	if my < gridTop || my >= p.clientHeight-p.popupPadding {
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

func (p *Win32Popup) onClick(x, y int) {
	p.mu.Lock()
	if !p.visible || p.closed || p.bindMode {
		p.mu.Unlock()
		return
	}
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
			select {
			case p.favoriteToggle <- emojiName:
			default:
			}
		} else {
			select {
			case p.emojiClick <- emojiHash:
			default:
			}
		}
	}
}

func (p *Win32Popup) Show() error {
	p.mu.Lock()

	if p.closed || p.hwnd == 0 {
		p.mu.Unlock()
		return fmt.Errorf("popup not initialized or closed")
	}

	// Reset search and bind mode state when showing
	p.searchText = ""
	p.bindMode = false
	p.filteredIdx = ui.FilterEmojis(p.allEmojis, p.searchIndex, p.favorites, p.searchText)
	p.scrollOffset = 0
	p.render()

	// Position at bottom-right of the primary monitor
	popupX := p.monitorX + p.monitorW - p.width - ui.PopupEdgeMargin
	popupY := p.monitorY + p.monitorH - p.height - ui.PopupEdgeMargin

	if popupX < p.monitorX {
		popupX = p.monitorX
	}
	if popupY < p.monitorY {
		popupY = p.monitorY
	}

	// Stage show parameters and post to the pump thread. The Win32 calls
	// (ShowWindow, SetForegroundWindow, etc.) run on the pump thread,
	// serialized with WM_KILLFOCUS/WM_PAINT, eliminating both the
	// cross-thread deadlock and the Show/Hide race.
	p.showX = popupX
	p.showY = popupY
	p.showZOrder = HWND_NOTOPMOST
	if p.alwaysOnTop {
		p.showZOrder = HWND_TOPMOST
	}
	hwnd := p.hwnd
	p.mu.Unlock()

	procPostMessageW.Call(uintptr(hwnd), wmAppShow, 0, 0)

	return nil
}

// SetMonitorBounds sets the primary monitor bounds for positioning
func (p *Win32Popup) SetMonitorBounds(x, y, w, h int) {
	p.mu.Lock()
	p.monitorX = x
	p.monitorY = y
	p.monitorW = w
	p.monitorH = h
	p.mu.Unlock()
}

func (p *Win32Popup) Hide() {
	p.mu.Lock()
	if p.hwnd == 0 || !p.visible {
		p.mu.Unlock()
		return
	}
	// Set visible = false BEFORE calling ShowWindow to avoid deadlock.
	// ShowWindow can trigger WM_KILLFOCUS synchronously, which would
	// try to call Hide() again. By setting visible = false first and
	// releasing the lock, the recursive call will return early.
	p.visible = false
	hwnd := p.hwnd
	p.mu.Unlock()

	procShowWindow.Call(uintptr(hwnd), 0)
}

func (p *Win32Popup) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	started := p.started
	p.mu.Unlock()

	if !started {
		return
	}

	// Post WM_QUIT to the pump's OS thread to unblock GetMessageW.
	// The pump goroutine handles resource cleanup (including hotkey
	// unregistration) on the creating thread.
	<-p.pumpReady
	procPostThreadMessageW.Call(p.pumpThreadID, WM_QUIT, 0, 0)
	<-p.done
}

func (p *Win32Popup) OnEmojiClick() <-chan uint16 {
	return p.emojiClick
}

func (p *Win32Popup) OnDismiss() <-chan struct{} {
	return p.dismiss
}

func (p *Win32Popup) OnFavoriteToggle() <-chan string {
	return p.favoriteToggle
}

func (p *Win32Popup) UpdateFavorites(favorites []string) {
	p.mu.Lock()
	defer p.mu.Unlock()

	p.favorites = make(map[string]bool)
	for _, f := range favorites {
		p.favorites[f] = true
	}

	// Save scroll position before updating filtered list
	savedScroll := p.scrollOffset
	p.filteredIdx = ui.FilterEmojis(p.allEmojis, p.searchIndex, p.favorites, p.searchText)
	p.scrollOffset = ui.ClampScrollScaled(savedScroll, len(p.filteredIdx), p.clientHeight, p.popupPadding, p.searchBarH, p.emojiSize, p.emojiSpacing)

	if p.visible && !p.closed {
		p.render()
		p.invalidate()
	}
}

// SetCloseOnFocusLoss sets whether the popup should automatically close when it loses focus
func (p *Win32Popup) SetCloseOnFocusLoss(close bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closeOnFocusLoss = close
}

// SetAlwaysOnTop sets whether the popup should stay on top of other windows
func (p *Win32Popup) SetAlwaysOnTop(onTop bool) {
	p.mu.Lock()

	if p.alwaysOnTop == onTop {
		p.mu.Unlock()
		return
	}
	p.alwaysOnTop = onTop

	hwnd := p.hwnd
	p.mu.Unlock()

	if hwnd != 0 {
		procPostMessageW.Call(uintptr(hwnd), wmAppSetZOrder, 0, 0)
	}
}

// SetScaledImages sets pre-scaled images for better rendering quality
func (p *Win32Popup) SetScaledImages(images map[types.EmojiID]*image.RGBA) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.scaledImages = images
}

// OnHotkeyBind returns the hotkey bind event channel.
func (p *Win32Popup) OnHotkeyBind() <-chan platform.HotkeyBindEvent {
	return p.hotkeyBind
}

// OnGlobalHotkey returns the global hotkey channel.
func (p *Win32Popup) OnGlobalHotkey() <-chan string {
	return p.globalHotkey
}

// UpdateHotkeys updates badge display and registers/re-registers global hotkeys.
// Registration is deferred to the message pump thread via a pending queue.
func (p *Win32Popup) UpdateHotkeys(bindings []config.HotkeyBinding) {
	p.mu.Lock()

	// Update badge map
	p.hotkeys = make(map[string]config.HotkeyBinding, len(bindings))
	for _, b := range bindings {
		p.hotkeys[b.EmojiName] = b
	}

	// Queue registration for pump thread
	p.pendingHotkeys = make([]config.HotkeyBinding, len(bindings))
	copy(p.pendingHotkeys, bindings)
	p.hotkeyUpdatePending = true

	if p.visible && !p.closed {
		p.render()
		p.invalidate()
	}

	hwnd := p.hwnd
	p.mu.Unlock()

	// Wake the message pump to process the pending registration
	if hwnd != 0 {
		procPostMessageW.Call(uintptr(hwnd), 0, 0, 0) // WM_NULL
	}
}

// applyHotkeyRegistration registers global hotkeys. Must be called from the pump thread.
func (p *Win32Popup) applyHotkeyRegistration(bindings []config.HotkeyBinding) {
	// Unregister previous hotkeys
	for id := range p.hotkeyIDToEmoji {
		procUnregisterHotKey.Call(uintptr(p.hwnd), uintptr(id))
	}

	// Register new hotkeys with a map from ID to emoji name
	p.hotkeyIDToEmoji = make(map[int]string, len(bindings))
	for i, b := range bindings {
		id := i + 1
		mods := uintptr(MOD_NOREPEAT)
		if b.Ctrl {
			mods |= MOD_CONTROL
		}
		if b.Alt {
			mods |= MOD_ALT
		}
		// VK for ASCII printable chars is the uppercase char value
		vk := uintptr(b.Key[0])
		if vk >= 'a' && vk <= 'z' {
			vk -= 0x20
		}
		ret, _, _ := procRegisterHotKey.Call(uintptr(p.hwnd), uintptr(id), mods, vk)
		if ret == 0 {
			slog.Error("RegisterHotKey failed", "hotkey", b.Label())
		} else {
			p.hotkeyIDToEmoji[id] = b.EmojiName
		}
	}
}

// queueHotkeyReregistration queues re-registration of current hotkeys via the pump thread.
// Must be called with mu held.
func (p *Win32Popup) queueHotkeyReregistration() {
	bindings := make([]config.HotkeyBinding, 0, len(p.hotkeys))
	for _, b := range p.hotkeys {
		bindings = append(bindings, b)
	}
	p.pendingHotkeys = bindings
	p.hotkeyUpdatePending = true
}

// onRightClick handles right-click to enter bind mode.
func (p *Win32Popup) onRightClick(x, y int) {
	p.mu.Lock()
	if !p.visible || p.closed || p.bindMode {
		p.mu.Unlock()
		return
	}
	emojiIdx, _ := p.getEmojiAt(x, y)
	if emojiIdx < 0 {
		p.mu.Unlock()
		return
	}
	p.bindMode = true
	p.bindEmojiIdx = emojiIdx
	_, p.bindHadPrior = p.hotkeys[p.allEmojis[emojiIdx].Name]

	// Unregister global hotkeys while in bind mode so keys aren't intercepted
	p.pendingHotkeys = nil
	p.hotkeyUpdatePending = true

	p.render()
	p.invalidate()
	p.mu.Unlock()
}

// handleBindModeKey processes a keypress while in bind mode. Must be called with mu held.
func (p *Win32Popup) handleBindModeKey(vk uintptr) {
	emojiName := p.allEmojis[p.bindEmojiIdx].Name

	if vk == VK_ESCAPE {
		p.bindMode = false
		if p.bindHadPrior {
			// Unbind — main.go will call UpdateHotkeys with updated list
			p.render()
			p.invalidate()
			select {
			case p.hotkeyBind <- platform.HotkeyBindEvent{EmojiName: emojiName, Unbind: true}:
			default:
			}
		} else {
			// Cancel — re-register existing hotkeys
			p.queueHotkeyReregistration()
			p.render()
			p.invalidate()
		}
		return
	}

	// Skip modifier-only keypresses (VK_LSHIFT..VK_RMENU = 0xA0..0xA5)
	if vk == VK_CONTROL || vk == VK_MENU || vk == 0xA0 || vk == 0xA1 || vk == 0xA2 || vk == 0xA3 || vk == 0xA4 || vk == 0xA5 {
		return
	}

	// Check modifiers
	ctrl := false
	alt := false
	ret, _, _ := procGetKeyState.Call(VK_CONTROL)
	if int16(ret) < 0 {
		ctrl = true
	}
	ret, _, _ = procGetKeyState.Call(VK_MENU)
	if int16(ret) < 0 {
		alt = true
	}

	// Require at least one modifier
	if !ctrl && !alt {
		return
	}

	// Convert VK to printable char
	ch, _, _ := procMapVirtualKeyW.Call(vk, MAPVK_VK_TO_CHAR)
	if ch < 0x20 || ch > 0x7E {
		return
	}

	key := string(rune(ch))
	if ch >= 'A' && ch <= 'Z' {
		key = string(rune(ch + 0x20)) // store as lowercase
	}

	p.bindMode = false
	binding := &config.HotkeyBinding{
		Ctrl:      ctrl,
		Alt:       alt,
		Key:       key,
		EmojiName: emojiName,
	}
	// Bind — main.go will call UpdateHotkeys with updated list
	p.render()
	p.invalidate()

	select {
	case p.hotkeyBind <- platform.HotkeyBindEvent{EmojiName: emojiName, Binding: binding}:
	default:
	}
}

// fillRectAlpha draws a semi-transparent rectangle over existing content.
func (p *Win32Popup) fillRectAlpha(dst []byte, x, y, w, h int, color uint32, alpha uint8) {
	if x < 0 {
		w += x
		x = 0
	}
	if y < 0 {
		h += y
		y = 0
	}
	if x+w > p.clientWidth {
		w = p.clientWidth - x
	}
	if y+h > p.clientHeight {
		h = p.clientHeight - y
	}
	if w <= 0 || h <= 0 {
		return
	}

	sb := uint32(color & 0xFF)
	sg := uint32((color >> 8) & 0xFF)
	sr := uint32((color >> 16) & 0xFF)
	a := uint32(alpha)
	inv := 255 - a

	for dy := 0; dy < h; dy++ {
		rowOff := (y+dy)*p.clientWidth*4 + x*4
		for dx := 0; dx < w; dx++ {
			idx := rowOff + dx*4
			dst[idx] = uint8((sb*a + uint32(dst[idx])*inv + 127) / 255)
			dst[idx+1] = uint8((sg*a + uint32(dst[idx+1])*inv + 127) / 255)
			dst[idx+2] = uint8((sr*a + uint32(dst[idx+2])*inv + 127) / 255)
			dst[idx+3] = 0xFF
		}
	}
}
