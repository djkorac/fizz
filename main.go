package main

import (
	"context"
	"errors"
	"image"
	"log"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"fizz/assets"
	"fizz/clipboard"
	"fizz/config"
	"fizz/engine"
	"fizz/platform"
	"fizz/render"
	"fizz/server"
	"fizz/types"

	emoji "github.com/djkorac/fizz-emojis"
	"fyne.io/systray"
	"github.com/gofrs/flock"
)

const (
	emojiRateLimit = 30 // Maximum emoji sends per second
)

var sizeLabels = map[int]string{
	config.EmojiSizeSmall:  "Small",
	config.EmojiSizeMedium: "Medium",
	config.EmojiSizeLarge:  "Large",
}

// displayInstance holds the overlay and engine for a single display.
type displayInstance struct {
	monitor   platform.Monitor
	overlay   platform.Overlay
	engine    *engine.Engine
	spawnChan chan types.SpawnCommand
}

// displayManager manages overlays across multiple displays.
type displayManager struct {
	mu          sync.Mutex
	instances   map[string]*displayInstance
	images      map[types.EmojiID]*image.RGBA         // original full-size images
	scaled      map[int]map[types.EmojiID]*image.RGBA // pre-scaled images by size
	plat        platform.Platform
	emojiSize   int
	maxEmojis   int
	scaleFactor int
}

func newDisplayManager(plat platform.Platform, images map[types.EmojiID]*image.RGBA,
	scaled map[int]map[types.EmojiID]*image.RGBA, emojiSize, maxEmojis, scaleFactor int) *displayManager {
	return &displayManager{
		instances:   make(map[string]*displayInstance),
		images:      images,
		scaled:      scaled,
		plat:        plat,
		emojiSize:   emojiSize,
		maxEmojis:   maxEmojis,
		scaleFactor: scaleFactor,
	}
}

// getScaledImages returns the pre-scaled images for the current emoji size.
func (dm *displayManager) getScaledImages() map[types.EmojiID]*image.RGBA {
	if scaled, ok := dm.scaled[dm.emojiSize*dm.scaleFactor]; ok {
		return scaled
	}
	// Fallback to original if size not pre-scaled
	return dm.images
}

// EnableDisplay creates an overlay and engine for the given monitor.
func (dm *displayManager) EnableDisplay(mon platform.Monitor) error {
	dm.mu.Lock()
	defer dm.mu.Unlock()

	if _, exists := dm.instances[mon.Name]; exists {
		return nil // Already enabled
	}

	overlay, err := dm.plat.CreateOverlayForMonitor(mon)
	if err != nil {
		return err
	}

	spawnChan := make(chan types.SpawnCommand, 100)
	adapter := &overlayAdapterImpl{overlay: overlay}
	// Use pre-scaled images for better quality, and run at the monitor's refresh rate
	targetFPS := mon.RefreshRate
	if targetFPS <= 0 {
		targetFPS = engine.DefaultFPS
	}
	physicalSize := dm.emojiSize * dm.scaleFactor
	eng := engine.NewEngineWithFPS(
		adapter,
		dm.getScaledImages(),
		mon.Width,
		mon.Height,
		physicalSize,
		targetFPS,
		dm.maxEmojis,
	)

	go eng.Run(spawnChan)

	dm.instances[mon.Name] = &displayInstance{
		monitor:   mon,
		overlay:   overlay,
		engine:    eng,
		spawnChan: spawnChan,
	}

	slog.Debug("display enabled", "name", mon.Name, "width", mon.Width, "height", mon.Height, "x", mon.X, "y", mon.Y, "fps", targetFPS)
	return nil
}

// DisableDisplay stops and removes the overlay for the given monitor.
func (dm *displayManager) DisableDisplay(name string) {
	dm.mu.Lock()
	defer dm.mu.Unlock()

	inst, exists := dm.instances[name]
	if !exists {
		return
	}

	inst.engine.Stop()
	inst.overlay.Close()
	delete(dm.instances, name)

	slog.Debug("display disabled", "name", name)
}

// SpawnEmoji spawns an emoji on all enabled displays.
func (dm *displayManager) SpawnEmoji(emojiID types.EmojiID) {
	dm.mu.Lock()
	defer dm.mu.Unlock()

	for _, inst := range dm.instances {
		select {
		case inst.spawnChan <- types.SpawnCommand{EmojiID: emojiID}:
		default:
			slog.Debug("spawn channel full, dropping emoji", "display", inst.monitor.Name)
		}
	}
}

// Close stops all engines and closes all overlays.
func (dm *displayManager) Close() {
	dm.mu.Lock()
	defer dm.mu.Unlock()

	for name, inst := range dm.instances {
		inst.engine.Stop()
		inst.overlay.Close()
		delete(dm.instances, name)
	}
}

// SetEmojiSize changes the emoji size and recreates all engines.
func (dm *displayManager) SetEmojiSize(size int) {
	dm.mu.Lock()
	defer dm.mu.Unlock()

	if dm.emojiSize == size {
		return
	}
	dm.emojiSize = size

	// Get pre-scaled images for the new size
	scaledImages := dm.getScaledImages()

	// Recreate all engines with new size and pre-scaled images
	for name, inst := range dm.instances {
		// Stop old engine; synchronous -- blocks until Run() exits.
		// Old spawnChan becomes unreferenced after replacement and is GC'd.
		inst.engine.Stop()

		// Clear the overlay to remove any frozen particles
		inst.overlay.Clear()

		// Create new engine with new size and pre-scaled images
		spawnChan := make(chan types.SpawnCommand, 100)
		adapter := &overlayAdapterImpl{overlay: inst.overlay}
		targetFPS := inst.monitor.RefreshRate
		if targetFPS <= 0 {
			targetFPS = engine.DefaultFPS
		}
		physicalSize := size * dm.scaleFactor
		eng := engine.NewEngineWithFPS(
			adapter,
			scaledImages,
			inst.monitor.Width,
			inst.monitor.Height,
			physicalSize,
			targetFPS,
			dm.maxEmojis,
		)
		go eng.Run(spawnChan)

		// Update instance
		dm.instances[name] = &displayInstance{
			monitor:   inst.monitor,
			overlay:   inst.overlay,
			engine:    eng,
			spawnChan: spawnChan,
		}
	}

	slog.Debug("emoji size changed", "size", size)
}

// SetMaxEmojis updates the particle limit on all running engines.
func (dm *displayManager) SetMaxEmojis(limit int) {
	dm.mu.Lock()
	defer dm.mu.Unlock()

	if dm.maxEmojis == limit {
		return
	}
	dm.maxEmojis = limit

	for _, inst := range dm.instances {
		inst.engine.SetMaxParticles(limit)
	}

	slog.Debug("max emojis changed", "limit", limit)
}

// appState holds global application state. Fields protected by mu/cfgMu are
// documented inline. All other fields are initialized before the event loop
// starts and subsequently accessed only from the systray event-loop goroutine.
var appState struct {
	mu            sync.Mutex // protects groupID, serverOffline, authenticated, wsLive, emojiSendCount, emojiWindowStart
	groupOpMu     sync.Mutex // serializes create/join/leave group operations; separate from mu because group ops make blocking network calls
	cfgMu         sync.Mutex // protects cfg
	cfg           *config.Config
	emojis        []assets.Emoji
	emojiSet      map[types.EmojiID]struct{} // populated in initializeApp, read-only after
	plat          platform.Platform
	popup         platform.Popup
	displayMgr    *displayManager
	monitors      []platform.Monitor
	displayItems  map[string]*systray.MenuItem  // monitor name -> menu item
	displayStop   map[string]context.CancelFunc // monitor name -> stop forwarding goroutine
	sizeItems     map[int]*systray.MenuItem     // size -> menu item
	sizeMenu      *systray.MenuItem             // parent menu item for sizes
	maxEmojiItems map[int]*systray.MenuItem     // limit -> menu item
	maxEmojiMenu  *systray.MenuItem             // parent menu item for max emojis
	// Server integration
	serverClient  *server.Client
	groupID       string        // current group ID (empty if none)
	serverOffline bool          // true when server is unreachable (token preserved)
	authenticated bool          // true after ensureAuthenticated succeeds
	wsLive       bool // true when WebSocket is connected
	mGroupStatus *systray.MenuItem
	mCreateGroup  *systray.MenuItem
	mJoinGroup    *systray.MenuItem
	mCopyGroupID  *systray.MenuItem
	mLeaveGroup   *systray.MenuItem
	mShowPicker   *systray.MenuItem
	mAutoClose    *systray.MenuItem
	mAlwaysOnTop  *systray.MenuItem
	mQuit         *systray.MenuItem
	// Rate-limiting state for emoji sends
	emojiSendCount   int
	emojiWindowStart time.Time
	// Shutdown context
	ctx          context.Context
	cancel       context.CancelFunc
	shutdownOnce sync.Once
}

func main() {
	// Lock the main goroutine to the OS thread for GUI operations
	runtime.LockOSThread()

	// Set up structured logging; FIZZ_DEBUG enables debug output when non-empty
	logLevel := slog.LevelInfo
	if os.Getenv("FIZZ_DEBUG") != "" {
		logLevel = slog.LevelDebug
	}
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: logLevel})))

	// Ensure single instance using file lock
	lockDir := os.TempDir()
	lockPath := filepath.Join(lockDir, "fizz.lock")
	fileLock := flock.New(lockPath)

	locked, err := fileLock.TryLock()
	if err != nil {
		log.Fatalf("Error trying to lock %s: %v", lockPath, err)
	}
	if !locked {
		slog.Debug("another instance running, exiting")
		return
	}
	defer fileLock.Unlock()

	// Initialize everything before starting systray
	// This ensures the icon appears immediately without a blank placeholder
	if err := initializeApp(); err != nil {
		log.Fatalf("Failed to initialize: %v", err)
	}

	systray.Run(onReady, onExit)
}

func initializeApp() error {
	slog.Info("starting fizz")

	// Load config (favorites)
	cfg, err := config.Load()
	if err != nil {
		slog.Warn("failed to load config", "error", err)
	}
	appState.cfg = cfg

	// Create shutdown context
	appState.ctx, appState.cancel = context.WithCancel(context.Background())

	// Initialize server client
	appState.serverClient = server.NewClient(cfg.GetServerURL(), cfg.Token)
	appState.serverClient.SetOnWSStateChange(func(connected bool) {
		appState.mu.Lock()
		appState.wsLive = connected
		appState.mu.Unlock()
		updateMenuState()
	})
	// Create platform (needed for scale factor)
	plat := newPlatform()
	appState.plat = plat

	scaleFactor := plat.GetScaleFactor()
	slog.Debug("display scale factor", "factor", scaleFactor)

	// Determine needed sizes (physical pixels) and resolve cache directory
	neededSizes := []int{
		config.EmojiSizeSmall * scaleFactor,
		config.EmojiSizeMedium * scaleFactor,
		config.EmojiSizeLarge * scaleFactor,
	}
	cacheDir, cacheErr := config.CacheDir()
	if cacheErr != nil {
		slog.Warn("failed to resolve cache dir", "error", cacheErr)
	}

	// Try to load all sizes from cache
	scaled := make(map[int]map[types.EmojiID]*image.RGBA)
	allCached := cacheErr == nil
	if allCached {
		for _, size := range neededSizes {
			path := assets.CacheFilePath(cacheDir, size)
			cached, err := assets.ReadCachedImages(path, size)
			if err != nil {
				slog.Warn("cache read error", "size", size, "error", err)
				allCached = false
				break
			}
			if cached == nil {
				slog.Debug("cache miss", "size", size)
				allCached = false
				break
			}
			slog.Debug("loaded images from cache", "count", len(cached), "size", size)
			scaled[size] = cached
		}
	}

	var emojis []assets.Emoji
	var images map[types.EmojiID]*image.RGBA

	if !allCached {
		// Cache miss — full PNG decode + scale
		exePath, err := os.Executable()
		if err != nil {
			return err
		}
		emojiDir := filepath.Join(filepath.Dir(exePath), "assets", "fluent")
		emojis, err = assets.LoadFluentEmojis(emojiDir)
		if err != nil {
			return err
		}
		slog.Debug("loaded emojis", "count", len(emojis))

		images = make(map[types.EmojiID]*image.RGBA, len(emojis))
		for _, e := range emojis {
			images[types.EmojiID(e.Hash)] = e.Image
		}

		// Scale and cache each size
		for _, size := range neededSizes {
			if _, ok := scaled[size]; ok {
				continue // already loaded from cache
			}
			slog.Debug("pre-scaling images", "count", len(images), "size", size)
			scaled[size] = render.PreScaleImages(images, size)
			if cacheErr == nil {
				path := assets.CacheFilePath(cacheDir, size)
				if err := assets.WriteCachedImages(path, scaled[size], size); err != nil {
					slog.Warn("failed to write cache", "size", size, "error", err)
				} else {
					slog.Debug("cached images to disk", "size", size)
				}
			}
		}
		slog.Debug("pre-scaling complete")
	} else {
		// All cached — only need metadata (names + hashes) for popup
		emojis = assets.LoadEmojiMetadata()
		images = nil
		slog.Debug("all sizes loaded from cache", "count", len(emojis))
	}

	appState.emojis = emojis
	appState.emojiSet = make(map[types.EmojiID]struct{}, len(emojis))
	for _, e := range emojis {
		appState.emojiSet[types.EmojiID(e.Hash)] = struct{}{}
	}

	// Clean stale caches in background
	if cacheErr == nil {
		go assets.CleanStaleCaches(cacheDir)
	}

	// Get all monitors
	monitors := plat.GetAllMonitors()
	appState.monitors = monitors
	slog.Debug("detected monitors", "count", len(monitors))
	for _, mon := range monitors {
		slog.Debug("monitor", "name", mon.Name, "width", mon.Width, "height", mon.Height, "x", mon.X, "y", mon.Y, "hz", mon.RefreshRate, "primary", mon.IsPrimary)
	}

	// Create display manager with pre-built scaled maps
	appState.displayMgr = newDisplayManager(plat, images, scaled, cfg.GetEmojiSize(), cfg.GetMaxEmojis(), scaleFactor)
	appState.displayItems = make(map[string]*systray.MenuItem)
	appState.displayStop = make(map[string]context.CancelFunc)

	// Enable displays based on config, or just primary if no config
	if len(cfg.EnabledDisplays) == 0 {
		// Default: enable primary display only
		for _, mon := range monitors {
			if mon.IsPrimary {
				if err := appState.displayMgr.EnableDisplay(mon); err != nil {
					return err
				}
				cfg.SetDisplayEnabled(mon.Name, true)
				break
			}
		}
		// If no primary found, enable first monitor
		if len(cfg.EnabledDisplays) == 0 && len(monitors) > 0 {
			if err := appState.displayMgr.EnableDisplay(monitors[0]); err != nil {
				return err
			}
			cfg.SetDisplayEnabled(monitors[0].Name, true)
		}
	} else {
		// Enable displays from config
		for _, mon := range monitors {
			if cfg.IsDisplayEnabled(mon.Name) {
				if err := appState.displayMgr.EnableDisplay(mon); err != nil {
					slog.Warn("failed to enable display", "name", mon.Name, "error", err)
				}
			}
		}
	}

	// Filter emojis to only those with scaled images for the popup.
	// Popup grid always uses medium-size images regardless of the overlay size setting.
	popupImageSize := config.EmojiSizeMedium * scaleFactor
	scaledPopup := appState.displayMgr.scaled[popupImageSize]
	if scaledPopup != nil {
		filtered := emojis[:0:0] // zero cap so appending won't alias the original backing array
		for _, e := range emojis {
			if _, ok := scaledPopup[types.EmojiID(e.Hash)]; ok {
				filtered = append(filtered, e)
			}
		}
		if len(filtered) < len(emojis) {
			slog.Warn("some emojis have no scaled image", "total", len(emojis), "available", len(filtered))
		}
		emojis = filtered
	}

	// Create popup for emoji selection with favorites
	popup, err := plat.CreatePopup(emojis, cfg.Favorites, windowIcon(), scaleFactor)
	if err != nil {
		return err
	}
	appState.popup = popup
	popup.SetCloseOnFocusLoss(cfg.GetCloseOnFocusLoss())
	popup.SetAlwaysOnTop(cfg.GetAlwaysOnTop())
	popup.SetScaledImages(scaledPopup)

	// Register saved hotkeys (always call to deactivate stale portal shortcuts on Wayland)
	popup.UpdateHotkeys(cfg.Hotkeys)

	return nil
}

// saveConfig applies fn under the config lock, saves the config, and logs any error.
func saveConfig(fn func()) {
	appState.cfgMu.Lock()
	fn()
	err := appState.cfg.Save()
	appState.cfgMu.Unlock()
	if err != nil {
		slog.Error("failed to save config", "error", err)
	}
}

func handleCreateGroup() {
	appState.groupOpMu.Lock()
	defer appState.groupOpMu.Unlock()
	appState.mu.Lock()
	alreadyInGroup := appState.groupID != ""
	appState.mu.Unlock()
	if alreadyInGroup {
		return
	}
	groupID, err := appState.serverClient.CreateGroup()
	if err != nil {
		slog.Error("create group failed", "error", err)
		return
	}
	appState.mu.Lock()
	appState.groupID = groupID
	appState.mu.Unlock()
	slog.Info("created group")
	appState.serverClient.ConnectWS()
	updateMenuState()
	if err := clipboard.Write(groupID); err != nil {
		slog.Error("failed to copy group ID to clipboard", "error", err)
	} else {
		slog.Info("copied group ID to clipboard")
	}
}

func handleJoinGroup() {
	appState.groupOpMu.Lock()
	defer appState.groupOpMu.Unlock()
	appState.mu.Lock()
	alreadyInGroup := appState.groupID != ""
	appState.mu.Unlock()
	if alreadyInGroup {
		return
	}
	groupID, err := clipboard.Read()
	if err != nil {
		slog.Error("failed to read clipboard", "error", err)
		return
	}
	groupID = strings.TrimSpace(groupID)
	if groupID == "" {
		slog.Debug("clipboard is empty, cannot join group")
		return
	}
	if !server.ValidateGroupID(groupID) {
		slog.Debug("clipboard does not contain a valid group ID")
		return
	}
	if err := appState.serverClient.JoinGroup(groupID); err != nil {
		slog.Error("join group failed", "error", err)
		return
	}
	appState.mu.Lock()
	appState.groupID = groupID
	appState.mu.Unlock()
	slog.Info("joined group")
	appState.serverClient.ConnectWS()
	updateMenuState()
}

func handleCopyGroupID() {
	appState.mu.Lock()
	gid := appState.groupID
	appState.mu.Unlock()
	if gid != "" {
		if err := clipboard.Write(gid); err != nil {
			slog.Error("failed to copy group ID", "error", err)
		} else {
			slog.Info("copied group ID to clipboard")
		}
	}
}

func handleLeaveGroup() {
	appState.groupOpMu.Lock()
	defer appState.groupOpMu.Unlock()
	// If the server rejects our auth, still clean up local group state.
	if err := appState.serverClient.LeaveGroup(); err != nil {
		var authErr *server.AuthError
		if !errors.As(err, &authErr) {
			slog.Error("leave group failed", "error", err)
			return
		}
		slog.Warn("leave group auth rejected, cleaning up local state", "error", err)
	}
	appState.serverClient.DisconnectWS()
	appState.mu.Lock()
	appState.groupID = ""
	appState.mu.Unlock()
	updateMenuState()
	slog.Info("left group")
}

func handleShowPicker() {
	if err := appState.popup.Show(); err != nil {
		slog.Error("failed to show emoji picker", "error", err)
	}
}

func handleEmojiClick(emojiHash uint16) {
	appState.mu.Lock()
	now := time.Now()
	if now.Sub(appState.emojiWindowStart) >= time.Second {
		appState.emojiSendCount = 0
		appState.emojiWindowStart = now
	}
	if appState.emojiSendCount >= emojiRateLimit {
		appState.mu.Unlock()
		slog.Debug("emoji rate limited")
		return
	}
	appState.emojiSendCount++
	appState.mu.Unlock()
	// Spawn emoji on all enabled displays (emojiHash is the stable hash)
	appState.displayMgr.SpawnEmoji(types.EmojiID(emojiHash))
	slog.Debug("spawning emoji on all displays", "hash", emojiHash)
	// Broadcast to group via WebSocket
	if err := appState.serverClient.SendEmoji(emojiHash); err != nil {
		slog.Debug("websocket send failed", "error", err)
	}
}

func handleWSEmojiReceived(emojiHash uint16) {
	id := types.EmojiID(emojiHash)
	if _, ok := appState.emojiSet[id]; !ok {
		slog.Debug("ignoring unknown remote emoji", "hash", emojiHash)
		return
	}
	appState.displayMgr.SpawnEmoji(id)
	slog.Debug("received remote emoji", "hash", emojiHash)
}

func handleFavoriteToggle(name string) {
	var favs []string
	saveConfig(func() {
		appState.cfg.ToggleFavorite(name)
		favs = make([]string, len(appState.cfg.Favorites))
		copy(favs, appState.cfg.Favorites)
	})
	appState.popup.UpdateFavorites(favs)
	slog.Debug("toggled favorite", "name", name)
}

func handleDisplayToggle(monName string) {
	item := appState.displayItems[monName]
	if item == nil {
		slog.Debug("display not found for toggle", "name", monName)
		return
	}
	appState.cfgMu.Lock()
	isCurrentlyEnabled := appState.cfg.IsDisplayEnabled(monName)
	appState.cfgMu.Unlock()
	newEnabled := !isCurrentlyEnabled

	if newEnabled {
		found := false
		for _, mon := range appState.monitors {
			if mon.Name == monName {
				if err := appState.displayMgr.EnableDisplay(mon); err != nil {
					slog.Error("failed to enable display", "name", monName, "error", err)
					return
				}
				found = true
				break
			}
		}
		if !found {
			slog.Debug("display not found, skipping enable", "name", monName)
			return
		}
		item.Check()
	} else {
		appState.displayMgr.DisableDisplay(monName)
		item.Uncheck()
	}

	saveConfig(func() {
		appState.cfg.SetDisplayEnabled(monName, newEnabled)
	})
	slog.Debug("display toggled", "name", monName, "enabled", newEnabled)
}

func handleSizeChange(newSize int) {
	appState.cfgMu.Lock()
	currentSize := appState.cfg.GetEmojiSize()
	appState.cfgMu.Unlock()
	if newSize != currentSize {
		appState.displayMgr.SetEmojiSize(newSize)
		saveConfig(func() {
			appState.cfg.SetEmojiSize(newSize)
		})
		appState.sizeMenu.SetTitle("Emoji Size (" + sizeLabels[newSize] + ")")
		slog.Debug("emoji size changed", "size", newSize)
	}
}

func handleMaxEmojiChange(newLimit int) {
	appState.cfgMu.Lock()
	currentLimit := appState.cfg.GetMaxEmojis()
	appState.cfgMu.Unlock()
	if newLimit != currentLimit {
		appState.displayMgr.SetMaxEmojis(newLimit)
		saveConfig(func() {
			appState.cfg.SetMaxEmojis(newLimit)
		})
		appState.maxEmojiMenu.SetTitle("Max Emojis (" + formatMaxEmojis(newLimit) + ")")
		slog.Debug("max emojis changed", "limit", newLimit)
	}
}

func handleAutoCloseToggle() {
	var newValue bool
	saveConfig(func() {
		newValue = !appState.cfg.GetCloseOnFocusLoss()
		appState.cfg.SetCloseOnFocusLoss(newValue)
	})
	appState.popup.SetCloseOnFocusLoss(newValue)
	if newValue {
		appState.mAutoClose.Check()
	} else {
		appState.mAutoClose.Uncheck()
	}
	slog.Debug("close on focus loss changed", "enabled", newValue)
}

func handleAlwaysOnTopToggle() {
	var newValue bool
	saveConfig(func() {
		newValue = !appState.cfg.GetAlwaysOnTop()
		appState.cfg.SetAlwaysOnTop(newValue)
	})
	appState.popup.SetAlwaysOnTop(newValue)
	if newValue {
		appState.mAlwaysOnTop.Check()
	} else {
		appState.mAlwaysOnTop.Uncheck()
	}
	slog.Debug("always on top changed", "enabled", newValue)
}

func handleHotkeyBind(ev platform.HotkeyBindEvent) {
	if ev.Binding != nil {
		var hotkeys []config.HotkeyBinding
		saveConfig(func() {
			appState.cfg.SetHotkey(*ev.Binding)
			hotkeys = make([]config.HotkeyBinding, len(appState.cfg.Hotkeys))
			copy(hotkeys, appState.cfg.Hotkeys)
		})
		appState.popup.UpdateHotkeys(hotkeys)
		slog.Debug("hotkey bound", "hotkey", ev.Binding.Label(), "emoji", ev.EmojiName)
	} else if ev.Unbind {
		var hotkeys []config.HotkeyBinding
		saveConfig(func() {
			appState.cfg.RemoveHotkey(ev.EmojiName)
			hotkeys = make([]config.HotkeyBinding, len(appState.cfg.Hotkeys))
			copy(hotkeys, appState.cfg.Hotkeys)
		})
		appState.popup.UpdateHotkeys(hotkeys)
		slog.Debug("hotkey unbound", "emoji", ev.EmojiName)
	}
}

func handleGlobalHotkeyFire(emojiName string) {
	hash, ok := emoji.ID(emojiName)
	if !ok {
		slog.Debug("hotkey fired for unknown emoji", "emoji", emojiName)
		return
	}
	if _, ok := appState.emojiSet[types.EmojiID(hash)]; !ok {
		slog.Debug("hotkey fired for unloaded emoji", "emoji", emojiName)
		return
	}
	handleEmojiClick(hash)
}

func shutdown() {
	appState.shutdownOnce.Do(func() {
		appState.cancel()
		appState.serverClient.DisconnectWS()
		appState.displayMgr.Close()
		appState.plat.Close()
		appState.popup.Close()
	})
}

func handleQuit() {
	shutdown()
	systray.Quit()
}

func onReady() {
	// Set up tray icon immediately - app is already initialized
	systray.SetIcon(systrayIcon())
	systray.SetTitle("Fizz")
	systray.SetTooltip("Fizz - Emoji Reactions")

	// Group menu items
	appState.mGroupStatus = systray.AddMenuItem("Group: Connecting...", "")
	appState.mGroupStatus.Disable()
	appState.mCreateGroup = systray.AddMenuItem("Create Group", "Create a new group")
	appState.mJoinGroup = systray.AddMenuItem("Join Group (from clipboard)", "Join group using ID from clipboard")
	appState.mCopyGroupID = systray.AddMenuItem("Copy Group ID", "Copy current group ID to clipboard")
	appState.mLeaveGroup = systray.AddMenuItem("Leave Group", "Leave the current group")
	systray.AddSeparator()

	// Set initial menu visibility
	updateMenuState()

	// Authenticate in the background (auto-register or validate saved token)
	go ensureAuthenticated(appState.ctx)

	// Add menu items
	appState.mShowPicker = systray.AddMenuItem("Open Emoji Picker", "Open emoji picker window")
	systray.AddSeparator()

	// Add Displays submenu
	mDisplays := systray.AddMenuItem("Displays", "Select displays for emoji overlay")
	for _, mon := range appState.monitors {
		label := mon.Label()
		if mon.IsPrimary {
			label += " (primary)"
		}
		isEnabled := appState.cfg.IsDisplayEnabled(mon.Name)
		item := mDisplays.AddSubMenuItemCheckbox(label, "Toggle emoji overlay on "+mon.Label(), isEnabled)
		appState.displayItems[mon.Name] = item
	}

	// Add Emoji Size submenu
	appState.sizeItems = make(map[int]*systray.MenuItem)
	currentSize := appState.cfg.GetEmojiSize()
	mSize := systray.AddMenuItem("Emoji Size ("+sizeLabels[currentSize]+")", "Set the size of emoji reactions")
	appState.sizeMenu = mSize
	for _, s := range []struct {
		size  int
		label string
	}{
		{config.EmojiSizeSmall, "Small"},
		{config.EmojiSizeMedium, "Medium"},
		{config.EmojiSizeLarge, "Large"},
	} {
		item := mSize.AddSubMenuItem(s.label, "Set emoji size to "+s.label)
		appState.sizeItems[s.size] = item
	}

	// Add Max Emojis submenu
	appState.maxEmojiItems = make(map[int]*systray.MenuItem)
	currentMaxEmojis := appState.cfg.GetMaxEmojis()
	mMaxEmojis := systray.AddMenuItem(
		"Max Emojis ("+formatMaxEmojis(currentMaxEmojis)+")",
		"Set the maximum number of concurrent emojis",
	)
	appState.maxEmojiMenu = mMaxEmojis
	for _, limit := range []int{
		config.MaxEmojis50,
		config.MaxEmojis250,
		config.MaxEmojis500,
		config.MaxEmojis1000,
		config.MaxEmojis2000,
	} {
		label := formatMaxEmojis(limit)
		item := mMaxEmojis.AddSubMenuItem(label, "Set max emojis to "+label)
		appState.maxEmojiItems[limit] = item
	}

	systray.AddSeparator()
	appState.mAutoClose = systray.AddMenuItemCheckbox(
		"Close picker when clicking away",
		"When enabled, the emoji picker will automatically close when you click outside of it",
		appState.cfg.GetCloseOnFocusLoss(),
	)
	appState.mAlwaysOnTop = systray.AddMenuItemCheckbox(
		"Keep picker on top",
		"When enabled, the emoji picker will stay above other windows",
		appState.cfg.GetAlwaysOnTop(),
	)
	systray.AddSeparator()
	appState.mQuit = systray.AddMenuItem("Quit", "Quit Fizz")

	slog.Info("tray icon ready")

	// Handle events
	go func() {
		slog.Debug("event handler started")

		// Create a merged channel for display item clicks
		displayClickCh := make(chan string, 10)
		for name, item := range appState.displayItems {
			ctx, cancel := context.WithCancel(appState.ctx)
			appState.displayStop[name] = cancel
			go func(monName string, menuItem *systray.MenuItem, done <-chan struct{}) {
				for {
					select {
					case <-done:
						return
					case _, ok := <-menuItem.ClickedCh:
						if !ok {
							return
						}
						displayClickCh <- monName
					}
				}
			}(name, item, ctx.Done())
		}

		// Create a merged channel for size item clicks
		sizeClickCh := make(chan int, 10)
		for size, item := range appState.sizeItems {
			go func(s int, menuItem *systray.MenuItem) {
				for range menuItem.ClickedCh {
					sizeClickCh <- s
				}
			}(size, item)
		}

		// Create a merged channel for max emoji item clicks
		maxEmojiClickCh := make(chan int, 10)
		for limit, item := range appState.maxEmojiItems {
			go func(l int, menuItem *systray.MenuItem) {
				for range menuItem.ClickedCh {
					maxEmojiClickCh <- l
				}
			}(limit, item)
		}

		// Group create/join/leave are dispatched in goroutines because they
		// make blocking network calls. Other handlers run synchronously.
		for {
			select {
			case <-appState.ctx.Done():
				return
			case <-appState.mCreateGroup.ClickedCh:
				go handleCreateGroup()
			case <-appState.mJoinGroup.ClickedCh:
				go handleJoinGroup()
			case <-appState.mCopyGroupID.ClickedCh:
				handleCopyGroupID()
			case <-appState.mLeaveGroup.ClickedCh:
				go handleLeaveGroup()
			case <-appState.mShowPicker.ClickedCh:
				handleShowPicker()
			case emojiHash := <-appState.popup.OnEmojiClick():
				handleEmojiClick(emojiHash)
			case emojiHash := <-appState.serverClient.Recv():
				handleWSEmojiReceived(emojiHash)
			case name := <-appState.popup.OnFavoriteToggle():
				handleFavoriteToggle(name)
			case <-appState.popup.OnDismiss():
				// Popup was dismissed, nothing to do
			case ev := <-appState.popup.OnHotkeyBind():
				handleHotkeyBind(ev)
			case emojiName := <-appState.popup.OnGlobalHotkey():
				handleGlobalHotkeyFire(emojiName)
			case monName := <-displayClickCh:
				handleDisplayToggle(monName)
			case newSize := <-sizeClickCh:
				handleSizeChange(newSize)
			case newLimit := <-maxEmojiClickCh:
				handleMaxEmojiChange(newLimit)
			case <-appState.mAutoClose.ClickedCh:
				handleAutoCloseToggle()
			case <-appState.mAlwaysOnTop.ClickedCh:
				handleAlwaysOnTopToggle()
			case _, ok := <-appState.plat.MonitorChanges():
				if !ok {
					return
				}
				refreshMonitors(mDisplays, displayClickCh)
			case <-appState.mQuit.ClickedCh:
				handleQuit()
				return
			}
		}
	}()
}

func onExit() {
	shutdown()
}

// overlayAdapterImpl adapts platform.Overlay to engine.Overlay.
type overlayAdapterImpl struct {
	overlay platform.Overlay
}

func (a *overlayAdapterImpl) Draw(
	particles []*engine.Particle,
	images map[types.EmojiID]*image.RGBA,
) {
	a.overlay.Draw(particles, images)
}

func (a *overlayAdapterImpl) Clear() {
	a.overlay.Clear()
}

// ensureAuthenticated handles registration and token validation automatically.
// If no token exists it registers; if a token exists it validates. On auth
// rejection it re-registers. On network errors it retries with exponential
// backoff.
func ensureAuthenticated(ctx context.Context) {
	const retryMin = 1 * time.Second
	const retryMax = 30 * time.Second

	delay := retryMin
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}

		appState.cfgMu.Lock()
		currentToken := appState.cfg.Token
		appState.cfgMu.Unlock()

		if currentToken == "" {
			// No token — register
			slog.Info("no token found, auto-registering")
			token, err := appState.serverClient.Register()
			if err != nil {
				slog.Info("server unreachable", "error", err, "delay", delay)
				appState.mu.Lock()
				appState.serverOffline = true
				appState.mu.Unlock()
				updateMenuState()
				select {
				case <-ctx.Done():
					return
				case <-time.After(delay):
				}
				delay *= 2
				if delay > retryMax {
					delay = retryMax
				}
				continue
			}
			saveConfig(func() {
				appState.cfg.Token = token
			})
			appState.mu.Lock()
			appState.serverOffline = false
			appState.authenticated = true
			appState.mu.Unlock()
			appState.serverClient.SetToken(token)
			slog.Info("auto-registered successfully")
			updateMenuState()
			return
		}

		// Have a token — validate it
		groupID, err := appState.serverClient.ValidateToken()
		if err != nil {
			var authErr *server.AuthError
			if errors.As(err, &authErr) {
				// Token rejected — clear and loop back to register
				slog.Info("token rejected, will re-register", "error", err)
				saveConfig(func() {
					appState.cfg.Token = ""
				})
				appState.serverClient.SetToken("")
				delay = retryMin
				continue
			}
			// Network error — mark offline, retry
			slog.Info("server unreachable", "error", err, "delay", delay)
			appState.mu.Lock()
			appState.serverOffline = true
			appState.mu.Unlock()
			updateMenuState()
			select {
			case <-ctx.Done():
				return
			case <-time.After(delay):
			}
			delay *= 2
			if delay > retryMax {
				delay = retryMax
			}
			continue
		}

		// Validation succeeded
		appState.mu.Lock()
		appState.serverOffline = false
		appState.authenticated = true
		appState.groupID = groupID
		appState.mu.Unlock()
		if groupID != "" {
			slog.Info("restored group")
			appState.serverClient.ConnectWS()
		}
		updateMenuState()
		slog.Info("authenticated successfully")
		return
	}
}

// refreshMonitors handles monitor changes and updates the Displays menu and
// display manager accordingly. Must be called from the event loop goroutine.
func refreshMonitors(mDisplays *systray.MenuItem, displayClickCh chan string) {
	newMonitors := appState.plat.GetAllMonitors()

	oldByName := make(map[string]platform.Monitor, len(appState.monitors))
	for _, m := range appState.monitors {
		oldByName[m.Name] = m
	}
	newByName := make(map[string]platform.Monitor, len(newMonitors))
	for _, m := range newMonitors {
		newByName[m.Name] = m
	}

	// Handle monitors whose geometry changed
	for name, mon := range newByName {
		old, exists := oldByName[name]
		if !exists {
			continue
		}
		if old.Width != mon.Width || old.Height != mon.Height ||
			old.X != mon.X || old.Y != mon.Y || old.RefreshRate != mon.RefreshRate {
			slog.Info("monitor changed", "name", name,
				"oldWidth", old.Width, "oldHeight", old.Height, "oldX", old.X, "oldY", old.Y, "oldHz", old.RefreshRate,
				"width", mon.Width, "height", mon.Height, "x", mon.X, "y", mon.Y, "hz", mon.RefreshRate)
			appState.displayMgr.DisableDisplay(name)
			appState.cfgMu.Lock()
			isEnabled := appState.cfg.IsDisplayEnabled(name)
			appState.cfgMu.Unlock()
			if isEnabled {
				if err := appState.displayMgr.EnableDisplay(mon); err != nil {
					slog.Error("failed to re-enable display", "name", name, "error", err)
				}
			}
		}
	}

	// Handle newly connected monitors
	for name, mon := range newByName {
		if _, exists := oldByName[name]; exists {
			continue
		}
		slog.Info("monitor connected", "name", name, "width", mon.Width, "height", mon.Height, "x", mon.X, "y", mon.Y)
		label := mon.Label()
		if mon.IsPrimary {
			label += " (primary)"
		}
		appState.cfgMu.Lock()
		isEnabled := appState.cfg.IsDisplayEnabled(name)
		appState.cfgMu.Unlock()

		item := mDisplays.AddSubMenuItemCheckbox(label, "Toggle emoji overlay on "+mon.Label(), isEnabled)
		appState.displayItems[name] = item
		ctx, cancel := context.WithCancel(appState.ctx)
		appState.displayStop[name] = cancel
		go func(monName string, menuItem *systray.MenuItem, done <-chan struct{}) {
			for {
				select {
				case <-done:
					return
				case _, ok := <-menuItem.ClickedCh:
					if !ok {
						return
					}
					displayClickCh <- monName
				}
			}
		}(name, item, ctx.Done())

		if isEnabled {
			if err := appState.displayMgr.EnableDisplay(mon); err != nil {
				slog.Error("failed to enable display", "name", name, "error", err)
			}
		}
	}

	// Handle disconnected monitors
	for name := range oldByName {
		if _, exists := newByName[name]; exists {
			continue
		}
		slog.Info("monitor disconnected", "name", name)
		appState.displayMgr.DisableDisplay(name)
		if cancel, ok := appState.displayStop[name]; ok {
			cancel()
			delete(appState.displayStop, name)
		}
		if item, ok := appState.displayItems[name]; ok {
			item.Remove()
			delete(appState.displayItems, name)
		}
	}

	appState.monitors = newMonitors

	// Update popup positioning to reflect new monitor geometry
	if appState.popup != nil {
		x, y, w, h := appState.plat.GetPrimaryWorkArea()
		appState.popup.SetMonitorBounds(x, y, w, h)
	}
}

// formatMaxEmojis returns a display string for a max emojis value.
func formatMaxEmojis(limit int) string {
	return strconv.Itoa(limit)
}

// updateMenuState shows/hides group menu items based on auth and group state.
// Safe to call from any goroutine.
func updateMenuState() {
	appState.mu.Lock()
	authenticated := appState.authenticated
	offline := appState.serverOffline
	groupID := appState.groupID
	wsLive := appState.wsLive
	appState.mu.Unlock()

	if !authenticated || offline {
		// Not yet authenticated or server unreachable
		appState.mGroupStatus.SetTitle("Group: Connecting...")
		appState.mCreateGroup.Hide()
		appState.mJoinGroup.Hide()
		appState.mCopyGroupID.Hide()
		appState.mLeaveGroup.Hide()
	} else if groupID != "" {
		// Authenticated and in a group
		title := "Group: " + groupID
		if !wsLive {
			title += " (disconnected)"
		}
		appState.mGroupStatus.SetTitle(title)
		appState.mCreateGroup.Hide()
		appState.mJoinGroup.Hide()
		appState.mCopyGroupID.Show()
		appState.mLeaveGroup.Show()
	} else {
		// Authenticated, no group
		appState.mGroupStatus.SetTitle("Group: None")
		appState.mCreateGroup.Show()
		appState.mJoinGroup.Show()
		appState.mCopyGroupID.Hide()
		appState.mLeaveGroup.Hide()
	}
}
