//go:build windows

package windows

import (
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"unsafe"

	"fizz/assets"
	"fizz/platform"

	"golang.org/x/sys/windows"
)

var (
	procEnumDisplayMonitors         = user32.NewProc("EnumDisplayMonitors")
	procGetMonitorInfoW             = user32.NewProc("GetMonitorInfoW")
	procEnumDisplaySettingsW        = user32.NewProc("EnumDisplaySettingsW")
	procGetDisplayConfigBufferSizes = user32.NewProc("GetDisplayConfigBufferSizes")
	procQueryDisplayConfig          = user32.NewProc("QueryDisplayConfig")
	procDisplayConfigGetDeviceInfo  = user32.NewProc("DisplayConfigGetDeviceInfo")
)

// DEVMODEW structure (partial - only fields we need)
type DEVMODEW struct {
	DmDeviceName       [32]uint16
	DmSpecVersion      uint16
	DmDriverVersion    uint16
	DmSize             uint16
	DmDriverExtra      uint16
	DmFields           uint32
	_                  [16]byte // Union: position, orientation, etc.
	DmColor            int16
	DmDuplex           int16
	DmYResolution      int16
	DmTTOption         int16
	DmCollate          int16
	DmFormName         [32]uint16
	DmLogPixels        uint16
	DmBitsPerPel       uint32
	DmPelsWidth        uint32
	DmPelsHeight       uint32
	DmDisplayFlags     uint32
	DmDisplayFrequency uint32
	// ... more fields we don't need
}

const ENUM_CURRENT_SETTINGS = 0xFFFFFFFF

// RECT structure for monitor bounds
type RECT struct {
	Left, Top, Right, Bottom int32
}

// MONITORINFOEXW structure for monitor information
type MONITORINFOEXW struct {
	CbSize    uint32
	RcMonitor RECT
	RcWork    RECT
	DwFlags   uint32
	SzDevice  [32]uint16
}

const MONITORINFOF_PRIMARY = 0x00000001

const WM_DISPLAYCHANGE = 0x007E

// monitorWatcher is the singleton Platform used by monitorWndProc.
var monitorWatcher *Platform

// Platform implements the Platform interface for Windows
type Platform struct {
	monitors     []platform.Monitor
	monitorCh    chan struct{}
	monitorHwnd  syscall.Handle
	pumpReady    chan struct{}
	pumpDone     chan struct{}
	pumpThreadID uintptr
	closeOnce    sync.Once
}

// NewPlatform creates a new Windows platform
func NewPlatform() *Platform {
	p := &Platform{
		monitorCh: make(chan struct{}, 1),
		pumpReady: make(chan struct{}),
		pumpDone:  make(chan struct{}),
	}
	p.detectMonitors()
	monitorWatcher = p
	p.startMonitorWatcher()
	return p
}

// startMonitorWatcher launches the message pump goroutine and waits for it to be ready.
func (p *Platform) startMonitorWatcher() {
	go p.monitorMessagePump()
	<-p.pumpReady
}

// monitorMessagePump runs a Win32 message loop on a locked OS thread to receive WM_DISPLAYCHANGE.
func (p *Platform) monitorMessagePump() {
	runtime.LockOSThread()
	defer close(p.pumpDone)

	tid, _, _ := procGetCurrentThreadId.Call()
	p.pumpThreadID = tid

	hInstance, _, _ := procGetModuleHandleW.Call(0)
	className, _ := syscall.UTF16PtrFromString("FizzMonitorWatcher")

	wc := WNDCLASSEXW{
		CbSize:        uint32(unsafe.Sizeof(WNDCLASSEXW{})),
		LpfnWndProc:   syscall.NewCallback(monitorWndProc),
		HInstance:     syscall.Handle(hInstance),
		LpszClassName: className,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))

	hwnd, _, _ := procCreateWindowExW.Call(
		0,                                  // dwExStyle
		uintptr(unsafe.Pointer(className)), // lpClassName
		0,                                  // lpWindowName
		WS_POPUP,                           // dwStyle
		0, 0, 0, 0,                         // x, y, w, h
		0,         // hWndParent (not HWND_MESSAGE — need broadcast)
		0,         // hMenu
		hInstance, // hInstance
		0,         // lpParam
	)
	p.monitorHwnd = syscall.Handle(hwnd)
	close(p.pumpReady)

	var msg MSG
	for {
		ret, _, _ := procGetMessageW.Call(
			uintptr(unsafe.Pointer(&msg)),
			0, 0, 0,
		)
		if ret == 0 || ret == ^uintptr(0) {
			break // WM_QUIT or error
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&msg)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&msg)))
	}

	if p.monitorHwnd != 0 {
		procDestroyWindow.Call(uintptr(p.monitorHwnd))
	}
}

// monitorWndProc handles window messages for the monitor watcher window.
func monitorWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	if msg == WM_DISPLAYCHANGE {
		if p := monitorWatcher; p != nil {
			select {
			case p.monitorCh <- struct{}{}:
			default:
			}
		}
	}
	ret, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return ret
}

// MonitorChanges returns a channel that signals on monitor connect/disconnect/reconfigure.
func (p *Platform) MonitorChanges() <-chan struct{} {
	return p.monitorCh
}

// Close releases platform resources.
func (p *Platform) Close() {
	p.closeOnce.Do(func() {
		if p.pumpThreadID != 0 {
			procPostThreadMessageW.Call(p.pumpThreadID, WM_QUIT, 0, 0)
			<-p.pumpDone
		}
		close(p.monitorCh)
	})
}

// getRefreshRate gets the refresh rate for a display device
func getRefreshRate(deviceName []uint16) int {
	var devMode DEVMODEW
	devMode.DmSize = uint16(unsafe.Sizeof(devMode))

	ret, _, _ := procEnumDisplaySettingsW.Call(
		uintptr(unsafe.Pointer(&deviceName[0])),
		ENUM_CURRENT_SETTINGS,
		uintptr(unsafe.Pointer(&devMode)),
	)
	if ret != 0 && devMode.DmDisplayFrequency > 0 {
		return int(devMode.DmDisplayFrequency)
	}
	return 60 // Default fallback
}

const (
	qdcOnlyActivePaths                    = 0x00000002
	displayconfigDeviceInfoGetSourceName  = 1
	displayconfigDeviceInfoGetTargetName  = 2
	displayconfigModeInfoSize             = 64
)

type displayConfigLUID struct {
	LowPart  uint32
	HighPart int32
}

type displayConfigPathSourceInfo struct {
	AdapterId   displayConfigLUID
	Id          uint32
	ModeInfoIdx uint32
	StatusFlags uint32
}

type displayConfigPathTargetInfo struct {
	AdapterId        displayConfigLUID
	Id               uint32
	ModeInfoIdx      uint32
	OutputTechnology uint32
	Rotation         uint32
	Scaling          uint32
	RefreshRate      [2]uint32
	ScanLineOrdering uint32
	TargetAvailable  int32
	StatusFlags      uint32
}

type displayConfigPathInfo struct {
	SourceInfo displayConfigPathSourceInfo
	TargetInfo displayConfigPathTargetInfo
	Flags      uint32
}

type displayConfigDeviceInfoHeader struct {
	InfoType  uint32
	Size      uint32
	AdapterId displayConfigLUID
	Id        uint32
}

type displayConfigSourceDeviceName struct {
	Header            displayConfigDeviceInfoHeader
	ViewGdiDeviceName [32]uint16
}

type displayConfigTargetDeviceName struct {
	Header                    displayConfigDeviceInfoHeader
	Flags                     uint32
	OutputTechnology          uint32
	EdidManufactureId         uint16
	EdidProductCodeId         uint16
	ConnectorInstance         uint32
	MonitorFriendlyDeviceName [64]uint16
	MonitorDevicePath         [128]uint16
}

// getDisplayFriendlyNames returns a map from GDI device name (e.g. \\.\DISPLAY1) to friendly monitor name.
func getDisplayFriendlyNames() map[string]string {
	result := make(map[string]string)

	var numPaths, numModes uint32
	ret, _, _ := procGetDisplayConfigBufferSizes.Call(
		qdcOnlyActivePaths,
		uintptr(unsafe.Pointer(&numPaths)),
		uintptr(unsafe.Pointer(&numModes)),
	)
	if ret != 0 || numPaths == 0 {
		return result
	}

	paths := make([]displayConfigPathInfo, numPaths)
	modes := make([]byte, uintptr(numModes)*displayconfigModeInfoSize)

	ret, _, _ = procQueryDisplayConfig.Call(
		qdcOnlyActivePaths,
		uintptr(unsafe.Pointer(&numPaths)),
		uintptr(unsafe.Pointer(&paths[0])),
		uintptr(unsafe.Pointer(&numModes)),
		uintptr(unsafe.Pointer(&modes[0])),
		0,
	)
	if ret != 0 {
		return result
	}

	for i := uint32(0); i < numPaths; i++ {
		path := paths[i]

		var sourceName displayConfigSourceDeviceName
		sourceName.Header.InfoType = displayconfigDeviceInfoGetSourceName
		sourceName.Header.Size = uint32(unsafe.Sizeof(sourceName))
		sourceName.Header.AdapterId = path.SourceInfo.AdapterId
		sourceName.Header.Id = path.SourceInfo.Id

		ret, _, _ = procDisplayConfigGetDeviceInfo.Call(uintptr(unsafe.Pointer(&sourceName)))
		if ret != 0 {
			continue
		}

		var targetName displayConfigTargetDeviceName
		targetName.Header.InfoType = displayconfigDeviceInfoGetTargetName
		targetName.Header.Size = uint32(unsafe.Sizeof(targetName))
		targetName.Header.AdapterId = path.TargetInfo.AdapterId
		targetName.Header.Id = path.TargetInfo.Id

		ret, _, _ = procDisplayConfigGetDeviceInfo.Call(uintptr(unsafe.Pointer(&targetName)))
		if ret != 0 {
			continue
		}

		gdiName := windows.UTF16ToString(sourceName.ViewGdiDeviceName[:])
		friendlyName := windows.UTF16ToString(targetName.MonitorFriendlyDeviceName[:])

		if gdiName != "" && friendlyName != "" {
			result[gdiName] = friendlyName
		}
	}

	return result
}

// detectMonitors enumerates all connected monitors
func (p *Platform) detectMonitors() {
	// Default fallback
	w, _, _ := procGetSystemMetrics.Call(SM_CXSCREEN)
	h, _, _ := procGetSystemMetrics.Call(SM_CYSCREEN)
	p.monitors = []platform.Monitor{{
		Name:        "Primary",
		X:           0,
		Y:           0,
		Width:       int(w),
		Height:      int(h),
		IsPrimary:   true,
		RefreshRate: 60,
		WorkX:       0,
		WorkY:       0,
		WorkW:       int(w),
		WorkH:       int(h),
	}}

	// Collect monitors via EnumDisplayMonitors callback
	var monitors []platform.Monitor
	monitorIndex := 0

	callback := syscall.NewCallback(func(hMonitor uintptr, hdcMonitor uintptr, lprcMonitor *RECT, dwData uintptr) uintptr {
		var info MONITORINFOEXW
		info.CbSize = uint32(unsafe.Sizeof(info))

		ret, _, _ := procGetMonitorInfoW.Call(hMonitor, uintptr(unsafe.Pointer(&info)))
		if ret == 0 {
			return 1 // Continue enumeration
		}

		// Convert device name from UTF16
		name := windows.UTF16ToString(info.SzDevice[:])
		if name == "" {
			name = fmt.Sprintf("Monitor%d", monitorIndex)
		}

		mon := platform.Monitor{
			Name:        name,
			X:           int(info.RcMonitor.Left),
			Y:           int(info.RcMonitor.Top),
			Width:       int(info.RcMonitor.Right - info.RcMonitor.Left),
			Height:      int(info.RcMonitor.Bottom - info.RcMonitor.Top),
			IsPrimary:   (info.DwFlags & MONITORINFOF_PRIMARY) != 0,
			RefreshRate: getRefreshRate(info.SzDevice[:]),
			WorkX:       int(info.RcWork.Left),
			WorkY:       int(info.RcWork.Top),
			WorkW:       int(info.RcWork.Right - info.RcWork.Left),
			WorkH:       int(info.RcWork.Bottom - info.RcWork.Top),
		}
		monitors = append(monitors, mon)
		monitorIndex++

		return 1 // Continue enumeration
	})

	procEnumDisplayMonitors.Call(0, 0, callback, 0)

	if len(monitors) > 0 {
		friendlyNames := getDisplayFriendlyNames()
		for i := range monitors {
			if friendly, ok := friendlyNames[monitors[i].Name]; ok {
				monitors[i].DisplayName = friendly
			}
		}
		p.monitors = monitors
	}
}

// GetPrimaryMonitor returns the bounds of the primary monitor
func (p *Platform) GetPrimaryMonitor() (x, y, width, height int) {
	for _, mon := range p.monitors {
		if mon.IsPrimary {
			return mon.X, mon.Y, mon.Width, mon.Height
		}
	}
	// Fallback to first monitor
	if len(p.monitors) > 0 {
		return p.monitors[0].X, p.monitors[0].Y, p.monitors[0].Width, p.monitors[0].Height
	}
	return 0, 0, 1920, 1080
}

// GetAllMonitors returns information about all connected monitors
func (p *Platform) GetAllMonitors() []platform.Monitor {
	p.detectMonitors()
	return p.monitors
}

// CreateOverlayForMonitor creates a transparent overlay window for a specific monitor
func (p *Platform) CreateOverlayForMonitor(mon platform.Monitor) (platform.Overlay, error) {
	overlay := NewWin32Overlay()
	if err := overlay.Init(mon.X, mon.Y, mon.Width, mon.Height); err != nil {
		return nil, fmt.Errorf("failed to create overlay for %s: %w", mon.Name, err)
	}
	return overlay, nil
}

// GetPrimaryWorkArea returns the work area bounds of the primary monitor
func (p *Platform) GetPrimaryWorkArea() (x, y, w, h int) {
	for _, mon := range p.monitors {
		if mon.IsPrimary {
			return mon.WorkX, mon.WorkY, mon.WorkW, mon.WorkH
		}
	}
	if len(p.monitors) > 0 {
		m := p.monitors[0]
		return m.WorkX, m.WorkY, m.WorkW, m.WorkH
	}
	return 0, 0, 1920, 1080
}

// GetScaleFactor returns the display scale factor.
// Uses GetDpiForMonitor from shcore.dll (Windows 8.1+), takes max across monitors.
func (p *Platform) GetScaleFactor() int {
	shcore := windows.NewLazySystemDLL("shcore.dll")
	procGetDpiForMonitor := shcore.NewProc("GetDpiForMonitor")
	if err := procGetDpiForMonitor.Find(); err != nil {
		// shcore.dll or GetDpiForMonitor not available (pre-8.1)
		return 1
	}

	maxDpi := uint32(96)

	callback := syscall.NewCallback(func(hMonitor uintptr, hdcMonitor uintptr, lprcMonitor *RECT, dwData uintptr) uintptr {
		var dpiX, dpiY uint32
		// MDT_EFFECTIVE_DPI = 0
		ret, _, _ := procGetDpiForMonitor.Call(hMonitor, 0,
			uintptr(unsafe.Pointer(&dpiX)), uintptr(unsafe.Pointer(&dpiY)))
		if ret == 0 && dpiX > maxDpi { // S_OK = 0
			maxDpi = dpiX
		}
		return 1
	})
	procEnumDisplayMonitors.Call(0, 0, callback, 0)

	if maxDpi >= 144 {
		return 2
	}
	return 1
}

// CreatePopup creates a new emoji picker popup
func (p *Platform) CreatePopup(emojis []assets.Emoji, favorites []string, iconData []byte, scaleFactor int) (platform.Popup, error) {
	popup := NewWin32Popup(emojis, favorites, iconData, scaleFactor)
	x, y, w, h := p.GetPrimaryWorkArea()
	popup.SetMonitorBounds(x, y, w, h)
	if err := popup.Init(); err != nil {
		return nil, fmt.Errorf("failed to create popup: %w", err)
	}
	return popup, nil
}
