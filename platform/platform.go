package platform

import (
	"image"

	"fizz/assets"
	"fizz/config"
	"fizz/engine"
	"fizz/types"
)

// HotkeyBindEvent is emitted by the popup when the user completes a bind-mode interaction.
type HotkeyBindEvent struct {
	EmojiName string
	Binding   *config.HotkeyBinding // nil when Unbind is true
	Unbind    bool                   // true = user pressed Esc on a bound emoji
}

// Monitor represents a display/monitor.
type Monitor struct {
	Name        string // Unique identifier (e.g., "DP-1", "HDMI-1")
	DisplayName string // Human-readable name from EDID (e.g., "Dell U2718Q")
	X, Y        int    // Position offset
	Width       int
	Height      int
	IsPrimary   bool
	RefreshRate int // Refresh rate in Hz (defaults to 60 if unknown)

	// Work area (usable area excluding taskbars/panels).
	// When unknown, these equal the full monitor bounds.
	WorkX, WorkY int
	WorkW, WorkH int
}

// Label returns the human-readable display name if available, otherwise the port name.
func (m Monitor) Label() string {
	if m.DisplayName != "" {
		return m.DisplayName
	}
	return m.Name
}

// Overlay represents a transparent fullscreen overlay window.
type Overlay interface {
	// Draw renders particles to the overlay
	Draw(particles []*engine.Particle, images map[types.EmojiID]*image.RGBA)

	// Clear clears the overlay (makes it fully transparent)
	Clear()

	// Close releases resources
	Close()
}

// Popup represents an emoji picker popup window.
type Popup interface {
	// Show displays the popup
	Show() error

	// Hide hides the popup
	Hide()

	// Close releases resources
	Close()

	// OnEmojiClick returns a channel that receives the emoji hash when clicked
	OnEmojiClick() <-chan uint16

	// OnDismiss returns a channel that fires when the popup is dismissed (focus loss, Escape, or close)
	OnDismiss() <-chan struct{}

	// OnFavoriteToggle returns a channel that receives the emoji name when favorite is toggled
	OnFavoriteToggle() <-chan string

	// UpdateFavorites updates the list of favorite emoji names
	UpdateFavorites(favorites []string)

	// SetCloseOnFocusLoss sets whether the popup should automatically close when it loses focus
	SetCloseOnFocusLoss(close bool)

	// SetAlwaysOnTop sets whether the popup should stay on top of other windows
	SetAlwaysOnTop(onTop bool)

	// SetScaledImages sets pre-scaled images for better rendering quality
	SetScaledImages(images map[types.EmojiID]*image.RGBA)

	// SetMonitorBounds sets the primary monitor bounds for positioning
	SetMonitorBounds(x, y, w, h int)

	// OnHotkeyBind returns a channel that receives bind-mode events from right-click flow
	OnHotkeyBind() <-chan HotkeyBindEvent

	// OnGlobalHotkey returns a channel that receives emoji names when a global hotkey fires
	OnGlobalHotkey() <-chan string

	// UpdateHotkeys updates badge display and registers/re-registers global hotkeys
	UpdateHotkeys(bindings []config.HotkeyBinding)
}

// Platform provides platform-specific functionality.
type Platform interface {
	// GetPrimaryMonitor returns the bounds of the primary monitor
	GetPrimaryMonitor() (x, y, width, height int)

	// GetAllMonitors returns information about all connected monitors
	GetAllMonitors() []Monitor

	// MonitorChanges returns a channel that signals on monitor connect/disconnect/reconfigure
	MonitorChanges() <-chan struct{}

	// CreateOverlayForMonitor creates a transparent overlay window for a specific monitor
	CreateOverlayForMonitor(mon Monitor) (Overlay, error)

	// CreatePopup creates a new emoji picker popup
	// iconData is the window icon data (PNG on Linux, ICO on Windows)
	// scaleFactor is the display scale factor (1 for standard, 2 for HiDPI)
	CreatePopup(emojis []assets.Emoji, favorites []string, iconData []byte, scaleFactor int) (Popup, error)

	// GetPrimaryWorkArea returns the work area bounds of the primary monitor
	GetPrimaryWorkArea() (x, y, w, h int)

	// GetScaleFactor returns the display scale factor (1 for standard, 2 for HiDPI)
	GetScaleFactor() int

	// Close releases platform resources
	Close()
}
