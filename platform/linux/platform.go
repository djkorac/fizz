//go:build linux

package linux

import (
	"bytes"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"fizz/assets"
	"fizz/platform"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/randr"
	"github.com/jezek/xgb/xproto"
)

const (
	defaultWidth   = 1920
	defaultHeight  = 1080
	defaultRefresh = 60

	highDPIThreshold = 144 // For the GetScaleFactor check
	debounceTimeout  = 200 * time.Millisecond
)

// Platform implements the Platform interface for Linux/X11.
type Platform struct {
	monitors  []platform.Monitor
	monitorCh chan struct{}
	randrConn *xgb.Conn
	randrDone chan struct{}
	closeOnce sync.Once
}

// NewPlatform creates a new Linux platform.
func NewPlatform() *Platform {
	p := &Platform{
		monitorCh: make(chan struct{}, 1),
	}
	p.detectMonitors()
	p.startMonitorWatcher()
	return p
}

// startMonitorWatcher opens a dedicated X11 connection and subscribes to RANDR events.
func (p *Platform) startMonitorWatcher() {
	conn, err := xgb.NewConn()
	if err != nil {
		slog.Error("monitor watcher X11 connection failed", "error", err)
		return
	}
	if err := randr.Init(conn); err != nil {
		slog.Error("monitor watcher RANDR unavailable, hotplug detection disabled", "error", err)
		conn.Close()
		return
	}

	root := xproto.Setup(conn).DefaultScreen(conn).Root
	err = randr.SelectInputChecked(conn, root,
		randr.NotifyMaskScreenChange|randr.NotifyMaskCrtcChange|randr.NotifyMaskOutputChange).Check()
	if err != nil {
		slog.Error("monitor watcher RANDR input selection failed", "error", err)
		conn.Close()
		return
	}

	p.randrConn = conn
	p.randrDone = make(chan struct{})
	go p.randrEventLoop()
}

// randrEventLoop reads RANDR events and signals the monitor channel.
func (p *Platform) randrEventLoop() {
	defer close(p.randrDone)
	var debounce *time.Timer
	for {
		ev, err := p.randrConn.WaitForEvent()
		if ev == nil && err == nil {
			// Connection closed — cancel any pending debounce so it
			// cannot fire after Close() returns.
			if debounce != nil {
				debounce.Stop()
			}
			return
		}
		if err != nil {
			continue
		}
		switch ev.(type) {
		case randr.ScreenChangeNotifyEvent, randr.NotifyEvent:
			if debounce != nil {
				debounce.Stop()
			}
			debounce = time.AfterFunc(debounceTimeout, func() {
				select {
				case p.monitorCh <- struct{}{}:
				default:
				}
			})
		}
	}
}

// MonitorChanges returns a channel that signals on monitor connect/disconnect/reconfigure.
func (p *Platform) MonitorChanges() <-chan struct{} {
	return p.monitorCh
}

// Close releases platform resources.
func (p *Platform) Close() {
	p.closeOnce.Do(func() {
		if p.randrConn != nil {
			p.randrConn.Close()
			<-p.randrDone
		}
		close(p.monitorCh)
	})
}

// detectMonitors uses RANDR extension to find all connected monitors.
func (p *Platform) detectMonitors() {
	// Default fallback
	p.monitors = []platform.Monitor{{
		Name:        "Default",
		X:           0,
		Y:           0,
		Width:       defaultWidth,
		Height:      defaultHeight,
		IsPrimary:   true,
		RefreshRate: defaultRefresh,
		WorkX:       0,
		WorkY:       0,
		WorkW:       defaultWidth,
		WorkH:       defaultHeight,
	}}

	conn, err := xgb.NewConn()
	if err != nil {
		return
	}
	defer conn.Close()

	// Initialize RANDR extension
	if err := randr.Init(conn); err != nil {
		// RANDR not available, fall back to root window geometry
		p.detectFromRootWindow(conn)
		return
	}

	setup := xproto.Setup(conn)
	root := setup.DefaultScreen(conn).Root

	// Get primary output ID
	var primaryOutput randr.Output
	primary, err := randr.GetOutputPrimary(conn, root).Reply()
	if err == nil && primary.Output != 0 {
		primaryOutput = primary.Output
	}

	// Get all screen resources
	resources, err := randr.GetScreenResources(conn, root).Reply()
	if err != nil {
		p.detectFromRootWindow(conn)
		return
	}

	// Build a map of mode ID -> refresh rate
	modeRefreshRates := make(map[uint32]int)
	for _, mode := range resources.Modes {
		if mode.Htotal > 0 && mode.Vtotal > 0 {
			// Refresh rate = dot clock / (htotal * vtotal)
			rawRate := float64(mode.DotClock) / (float64(mode.Htotal) * float64(mode.Vtotal))
			refreshRate := int(math.Round(rawRate))
			modeRefreshRates[mode.Id] = refreshRate
		}
	}

	// Enumerate all connected outputs
	var monitors []platform.Monitor
	for _, output := range resources.Outputs {
		outputInfo, err := randr.GetOutputInfo(conn, output, 0).Reply()
		if err != nil || outputInfo.Connection != randr.ConnectionConnected || outputInfo.Crtc == 0 {
			continue
		}

		crtcInfo, err := randr.GetCrtcInfo(conn, outputInfo.Crtc, 0).Reply()
		if err != nil || crtcInfo.Width == 0 {
			continue
		}

		name := string(outputInfo.Name)
		refreshRate := modeRefreshRates[uint32(crtcInfo.Mode)]
		if refreshRate == 0 {
			refreshRate = 60 // Default fallback
		}

		mon := platform.Monitor{
			Name:        name,
			X:           int(crtcInfo.X),
			Y:           int(crtcInfo.Y),
			Width:       int(crtcInfo.Width),
			Height:      int(crtcInfo.Height),
			IsPrimary:   output == primaryOutput,
			RefreshRate: refreshRate,
			WorkX:       int(crtcInfo.X),
			WorkY:       int(crtcInfo.Y),
			WorkW:       int(crtcInfo.Width),
			WorkH:       int(crtcInfo.Height),
		}

		mon.DisplayName = readEDIDName(name)
		monitors = append(monitors, mon)
	}

	if len(monitors) == 0 {
		// No connected outputs found, fall back to root window
		p.detectFromRootWindow(conn)
		return
	}

	p.monitors = monitors

	// Query _NET_WORKAREA and intersect with each monitor's bounds
	p.applyWorkArea(conn, root)

	// If no primary was explicitly set, mark the first monitor
	hasPrimary := false
	for _, mon := range p.monitors {
		if mon.IsPrimary {
			hasPrimary = true
			break
		}
	}
	if !hasPrimary {
		p.monitors[0].IsPrimary = true
	}
}

// applyWorkArea queries _NET_WORKAREA from the root window and intersects
// with each monitor's bounds to compute per-monitor work areas.
func (p *Platform) applyWorkArea(conn *xgb.Conn, root xproto.Window) {
	name := "_NET_WORKAREA"
	atomReply, err := xproto.InternAtom(conn, false, uint16(len(name)), name).Reply()
	if err != nil || atomReply.Atom == 0 {
		return
	}

	prop, err := xproto.GetProperty(conn, false, root, atomReply.Atom,
		xproto.AtomCardinal, 0, 1024).Reply()
	if err != nil || len(prop.Value) < 16 {
		return
	}

	// _NET_WORKAREA contains 4 CARDINALs per desktop: x, y, w, h.
	// Use the first desktop's values.
	waX := int(uint32(prop.Value[0]) | uint32(prop.Value[1])<<8 |
		uint32(prop.Value[2])<<16 | uint32(prop.Value[3])<<24)
	waY := int(uint32(prop.Value[4]) | uint32(prop.Value[5])<<8 |
		uint32(prop.Value[6])<<16 | uint32(prop.Value[7])<<24)
	waW := int(uint32(prop.Value[8]) | uint32(prop.Value[9])<<8 |
		uint32(prop.Value[10])<<16 | uint32(prop.Value[11])<<24)
	waH := int(uint32(prop.Value[12]) | uint32(prop.Value[13])<<8 |
		uint32(prop.Value[14])<<16 | uint32(prop.Value[15])<<24)

	if waW <= 0 || waH <= 0 {
		return
	}

	// Intersect work area with each monitor's bounds
	for i := range p.monitors {
		mon := &p.monitors[i]

		// Calculate intersection of monitor rect and work area rect
		ix := mon.X
		if waX > ix {
			ix = waX
		}
		iy := mon.Y
		if waY > iy {
			iy = waY
		}
		ix2 := mon.X + mon.Width
		if waX+waW < ix2 {
			ix2 = waX + waW
		}
		iy2 := mon.Y + mon.Height
		if waY+waH < iy2 {
			iy2 = waY + waH
		}

		if ix < ix2 && iy < iy2 {
			mon.WorkX = ix
			mon.WorkY = iy
			mon.WorkW = ix2 - ix
			mon.WorkH = iy2 - iy
		}
		// else: no intersection, keep work area = full monitor bounds (already set)
	}
}

// detectFromRootWindow uses root window geometry as fallback.
func (p *Platform) detectFromRootWindow(conn *xgb.Conn) {
	setup := xproto.Setup(conn)
	screen := setup.DefaultScreen(conn)

	geom, err := xproto.GetGeometry(conn, xproto.Drawable(screen.Root)).Reply()
	if err != nil {
		return // Keep default 1920x1080
	}

	p.monitors = []platform.Monitor{{
		Name:        "Default",
		X:           0,
		Y:           0,
		Width:       int(geom.Width),
		Height:      int(geom.Height),
		IsPrimary:   true,
		RefreshRate: defaultRefresh,
		WorkX:       0,
		WorkY:       0,
		WorkW:       int(geom.Width),
		WorkH:       int(geom.Height),
	}}
}

// readEDIDName reads the EDID from sysfs and extracts the monitor name.
// outputName is the RandR output name (e.g. "DP-1") which matches the sysfs connector name.
func readEDIDName(outputName string) string {
	// Map RandR name (e.g. "HDMI-1") to sysfs connector name (e.g. "HDMI-A-1")
	sysfsName := outputName
	if strings.HasPrefix(outputName, "HDMI-") {
		sysfsName = "HDMI-A-" + strings.TrimPrefix(outputName, "HDMI-")
	}

	// Try all card indices
	for cardIdx := 0; cardIdx < 8; cardIdx++ {
		path := fmt.Sprintf("/sys/class/drm/card%d-%s/edid", cardIdx, sysfsName)
		data, err := os.ReadFile(path)
		if err != nil || len(data) < 128 {
			continue
		}
		if name := parseEDIDMonitorName(data); name != "" {
			return name
		}
	}
	return ""
}

// parseEDIDMonitorName extracts the monitor name from raw EDID data.
func parseEDIDMonitorName(data []byte) string {
	// Parse the four 18-byte descriptor blocks at offsets 54, 72, 90, 108
	for _, offset := range []int{54, 72, 90, 108} {
		block := data[offset : offset+18]
		// Monitor descriptor: first two bytes are 0x00, tag 0xFC = Monitor Name
		if block[0] != 0 || block[1] != 0 || block[3] != 0xFC {
			continue
		}
		// Name is in bytes 5-17, terminated/padded with 0x0A (newline)
		name := block[5:18]
		if idx := bytes.IndexByte(name, 0x0A); idx >= 0 {
			name = name[:idx]
		}
		return strings.TrimSpace(string(name))
	}
	return ""
}

// GetPrimaryMonitor returns the bounds of the primary monitor.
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
	return 0, 0, defaultWidth, defaultHeight
}

// GetAllMonitors returns information about all connected monitors.
func (p *Platform) GetAllMonitors() []platform.Monitor {
	p.detectMonitors()
	return p.monitors
}

// CreateOverlayForMonitor creates a transparent overlay window for a specific monitor.
func (p *Platform) CreateOverlayForMonitor(mon platform.Monitor) (platform.Overlay, error) {
	overlay := NewX11Overlay()
	if err := overlay.Init(mon.X, mon.Y, mon.Width, mon.Height); err != nil {
		return nil, fmt.Errorf("failed to create overlay for %s: %w", mon.Name, err)
	}
	return overlay, nil
}

// GetPrimaryWorkArea returns the work area bounds of the primary monitor.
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
	return 0, 0, defaultWidth, defaultHeight
}

// GetScaleFactor returns the display scale factor.
// Detection order: GDK_SCALE env var, Xft.dpi from X11, default 1.
func (p *Platform) GetScaleFactor() int {
	// Check GDK_SCALE (set by GNOME for XWayland apps)
	if gdkScale := os.Getenv("GDK_SCALE"); gdkScale != "" {
		if scale, err := strconv.Atoi(gdkScale); err == nil && scale >= 2 {
			return 2
		}
	}

	// Check Xft.dpi from X11 RESOURCE_MANAGER
	conn, err := xgb.NewConn()
	if err != nil {
		return 1
	}
	defer conn.Close()

	root := xproto.Setup(conn).DefaultScreen(conn).Root
	name := "RESOURCE_MANAGER"
	atomReply, err := xproto.InternAtom(conn, false, uint16(len(name)), name).Reply()
	if err != nil || atomReply.Atom == 0 {
		return 1
	}

	prop, err := xproto.GetProperty(conn, false, root, atomReply.Atom,
		xproto.AtomString, 0, 16384).Reply()
	if err != nil || len(prop.Value) == 0 {
		return 1
	}

	// Parse "Xft.dpi:\t192\n" style entries
	for _, line := range strings.Split(string(prop.Value), "\n") {
		parts := strings.SplitN(line, ":", 2)
		if len(parts) != 2 {
			continue
		}
		if strings.TrimSpace(parts[0]) == "Xft.dpi" {
			if dpi, err := strconv.Atoi(strings.TrimSpace(parts[1])); err == nil {
				if dpi >= highDPIThreshold {
					return 2
				}
				return 1
			}
		}
	}

	return 1
}

// CreatePopup creates a new emoji picker popup.
func (p *Platform) CreatePopup(
	emojis []assets.Emoji,
	favorites []string,
	iconData []byte,
	scaleFactor int,
) (platform.Popup, error) {
	popup := NewX11Popup(emojis, favorites, iconData, scaleFactor)
	x, y, w, h := p.GetPrimaryWorkArea()
	popup.SetMonitorBounds(x, y, w, h)
	if err := popup.Init(); err != nil {
		return nil, fmt.Errorf("failed to create popup: %w", err)
	}
	return popup, nil
}
