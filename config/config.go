package config

import (
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// Emoji size options.
const (
	EmojiSizeSmall  = 32
	EmojiSizeMedium = 48
	EmojiSizeLarge  = 64
)

// Max emojis options.
const (
	MaxEmojis50   = 50
	MaxEmojis250  = 250
	MaxEmojis500  = 500
	MaxEmojis1000 = 1000
	MaxEmojis2000 = 2000
)

// defaultServerURL is the default server URL when none is configured.
var defaultServerURL = "https://ws.getfizz.net"

// HotkeyBinding maps a keyboard shortcut to an emoji.
type HotkeyBinding struct {
	Ctrl      bool   `json:"ctrl,omitempty"`
	Alt       bool   `json:"alt,omitempty"`
	Key       string `json:"key"`        // single ASCII char, e.g. "1", "k"
	EmojiName string `json:"emoji_name"` // stable emoji identifier
}

// Label returns a short label for badge display (e.g. "C+A+1").
func (b HotkeyBinding) Label() string {
	s := ""
	if b.Ctrl {
		s += "C+"
	}
	if b.Alt {
		s += "A+"
	}
	s += strings.ToUpper(b.Key)
	return s
}

// Config holds user configuration including favorites and preferences.
type Config struct {
	Favorites        []string        `json:"favorites"`
	CloseOnFocusLoss *bool           `json:"close_on_focus_loss,omitempty"` // nil means default (true)
	AlwaysOnTop      *bool           `json:"always_on_top,omitempty"`       // nil means default (true)
	EnabledDisplays  []string        `json:"enabled_displays,omitempty"`    // nil/empty means primary only
	EmojiSize        *int            `json:"emoji_size,omitempty"`          // nil means default (48)
	MaxEmojis        *int            `json:"max_emojis,omitempty"`          // nil means default (500)
	Token            string          `json:"token,omitempty"`
	Hotkeys          []HotkeyBinding `json:"hotkeys,omitempty"`
	path             string          // path to the config file
	favoritesIdx     map[string]bool // O(1) lookup index for Favorites
	displaysIdx      map[string]bool // O(1) lookup index for EnabledDisplays
}

func (c *Config) ensureFavoritesIdx() {
	if c.favoritesIdx == nil {
		c.favoritesIdx = make(map[string]bool, len(c.Favorites))
		for _, f := range c.Favorites {
			c.favoritesIdx[f] = true
		}
	}
}

func (c *Config) ensureDisplaysIdx() {
	if c.displaysIdx == nil {
		c.displaysIdx = make(map[string]bool, len(c.EnabledDisplays))
		for _, d := range c.EnabledDisplays {
			c.displaysIdx[d] = true
		}
	}
}

// GetServerURL returns the server URL.
func (c *Config) GetServerURL() string {
	return defaultServerURL
}

// GetCloseOnFocusLoss returns whether the popup should close when it loses focus.
// Defaults to true if not set.
func (c *Config) GetCloseOnFocusLoss() bool {
	if c.CloseOnFocusLoss == nil {
		return true
	}
	return *c.CloseOnFocusLoss
}

// SetCloseOnFocusLoss sets whether the popup should close when it loses focus.
func (c *Config) SetCloseOnFocusLoss(value bool) {
	c.CloseOnFocusLoss = &value
}

// GetAlwaysOnTop returns whether the popup should stay on top of other windows.
// Defaults to true if not set.
func (c *Config) GetAlwaysOnTop() bool {
	if c.AlwaysOnTop == nil {
		return true
	}
	return *c.AlwaysOnTop
}

// SetAlwaysOnTop sets whether the popup should stay on top of other windows.
func (c *Config) SetAlwaysOnTop(value bool) {
	c.AlwaysOnTop = &value
}

// GetEmojiSize returns the emoji size setting.
// Defaults to EmojiSizeMedium (48) if not set or invalid.
func (c *Config) GetEmojiSize() int {
	if c.EmojiSize == nil {
		return EmojiSizeMedium
	}
	switch *c.EmojiSize {
	case EmojiSizeSmall, EmojiSizeMedium, EmojiSizeLarge:
		return *c.EmojiSize
	default:
		return EmojiSizeMedium
	}
}

// SetEmojiSize sets the emoji size. Invalid values are ignored.
func (c *Config) SetEmojiSize(size int) {
	switch size {
	case EmojiSizeSmall, EmojiSizeMedium, EmojiSizeLarge:
		c.EmojiSize = &size
	}
}

// GetMaxEmojis returns the max emojis setting.
// Defaults to MaxEmojis500 (500) if not set or invalid.
func (c *Config) GetMaxEmojis() int {
	if c.MaxEmojis == nil {
		return MaxEmojis500
	}
	switch *c.MaxEmojis {
	case MaxEmojis50, MaxEmojis250, MaxEmojis500, MaxEmojis1000, MaxEmojis2000:
		return *c.MaxEmojis
	default:
		return MaxEmojis500
	}
}

// SetMaxEmojis sets the max emojis limit. Invalid values are ignored.
func (c *Config) SetMaxEmojis(limit int) {
	switch limit {
	case MaxEmojis50, MaxEmojis250, MaxEmojis500, MaxEmojis1000, MaxEmojis2000:
		c.MaxEmojis = &limit
	}
}

// CacheDir returns the cache directory path.
// Uses os.UserCacheDir which respects platform conventions:
//   - Linux: $XDG_CACHE_HOME or ~/.cache
//   - Windows: %LocalAppData%
func CacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "fizz"), nil
}

// configDir returns the config directory path.
// Uses os.UserConfigDir which respects platform conventions:
//   - Linux: $XDG_CONFIG_HOME or ~/.config
//   - Windows: %AppData%
func configDir() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(base, "fizz"), nil
}

// Load loads the config from the platform-specific config directory (config.json).
// Returns a new empty config if the file doesn't exist.
func Load() (*Config, error) {
	dir, err := configDir()
	if err != nil {
		return &Config{Favorites: []string{}}, err
	}

	path := filepath.Join(dir, "config.json")
	cfg := &Config{
		Favorites: []string{},
		path:      path,
	}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, err
	}

	if err := json.Unmarshal(data, cfg); err != nil {
		return cfg, err
	}

	cfg.path = path
	cfg.dedup()
	cfg.sanitizeHotkeys()
	return cfg, nil
}

// dedup removes duplicate entries from slice fields.
func (c *Config) dedup() {
	c.Favorites = dedupStrings(c.Favorites)
	c.EnabledDisplays = dedupStrings(c.EnabledDisplays)
}

func dedupStrings(s []string) []string {
	seen := make(map[string]struct{}, len(s))
	out := s[:0]
	for _, v := range s {
		if _, ok := seen[v]; ok {
			continue
		}
		seen[v] = struct{}{}
		out = append(out, v)
	}
	return out
}

// sanitizeHotkeys drops hotkey bindings with missing required fields.
func (c *Config) sanitizeHotkeys() {
	out := c.Hotkeys[:0]
	for _, h := range c.Hotkeys {
		if len(h.Key) == 0 || len(h.EmojiName) == 0 {
			slog.Warn("dropping invalid hotkey binding", "key", h.Key, "emoji", h.EmojiName)
			continue
		}
		out = append(out, h)
	}
	c.Hotkeys = out
}

// Save writes the config to disk atomically using temp file + rename.
func (c *Config) Save() error {
	if c.path == "" {
		dir, err := configDir()
		if err != nil {
			return err
		}
		c.path = filepath.Join(dir, "config.json")
	}

	// Ensure directory exists
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0700); err != nil { //nolint:mnd
		return err
	}

	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}

	// Write atomically: create temp file, write, sync, rename
	tmpPath := c.path + ".tmp"
	f, err := os.OpenFile(tmpPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600) //nolint:mnd
	if err != nil {
		return err
	}

	_, writeErr := f.Write(data)
	syncErr := f.Sync()
	closeErr := f.Close()

	if writeErr != nil {
		os.Remove(tmpPath)
		return writeErr
	}
	if syncErr != nil {
		os.Remove(tmpPath)
		return syncErr
	}
	if closeErr != nil {
		os.Remove(tmpPath)
		return closeErr
	}

	return os.Rename(tmpPath, c.path)
}

// IsFavorite returns true if the emoji name is in favorites.
func (c *Config) IsFavorite(name string) bool {
	c.ensureFavoritesIdx()
	return c.favoritesIdx[name]
}

// ToggleFavorite adds or removes an emoji from favorites.
func (c *Config) ToggleFavorite(name string) {
	c.ensureFavoritesIdx()
	if c.favoritesIdx[name] {
		delete(c.favoritesIdx, name)
		for i, f := range c.Favorites {
			if f == name {
				c.Favorites = append(c.Favorites[:i], c.Favorites[i+1:]...)
				return
			}
		}
	} else {
		c.favoritesIdx[name] = true
		c.Favorites = append(c.Favorites, name)
	}
}

// IsDisplayEnabled returns true if the display is enabled.
func (c *Config) IsDisplayEnabled(name string) bool {
	c.ensureDisplaysIdx()
	return c.displaysIdx[name]
}

// SetDisplayEnabled enables or disables a display.
func (c *Config) SetDisplayEnabled(name string, enabled bool) {
	c.ensureDisplaysIdx()
	if enabled {
		if !c.displaysIdx[name] {
			c.displaysIdx[name] = true
			c.EnabledDisplays = append(c.EnabledDisplays, name)
		}
	} else {
		if c.displaysIdx[name] {
			delete(c.displaysIdx, name)
			for i, d := range c.EnabledDisplays {
				if d == name {
					c.EnabledDisplays = append(c.EnabledDisplays[:i], c.EnabledDisplays[i+1:]...)
					return
				}
			}
		}
	}
}

// SetHotkey upserts a hotkey binding. Replaces any existing binding with the
// same key combo or the same emoji.
func (c *Config) SetHotkey(b HotkeyBinding) {
	out := c.Hotkeys[:0]
	for _, h := range c.Hotkeys {
		if h.EmojiName == b.EmojiName {
			continue // replace same emoji
		}
		if h.Ctrl == b.Ctrl && h.Alt == b.Alt && strings.EqualFold(h.Key, b.Key) {
			continue // replace same combo
		}
		out = append(out, h)
	}
	c.Hotkeys = append(out, b)
}

// RemoveHotkey removes the hotkey binding for the given emoji.
func (c *Config) RemoveHotkey(emojiName string) {
	for i, h := range c.Hotkeys {
		if h.EmojiName == emojiName {
			c.Hotkeys = append(c.Hotkeys[:i], c.Hotkeys[i+1:]...)
			return
		}
	}
}

// GetHotkeyForEmoji returns the hotkey binding for the named emoji, or nil.
func (c *Config) GetHotkeyForEmoji(name string) *HotkeyBinding {
	for i := range c.Hotkeys {
		if c.Hotkeys[i].EmojiName == name {
			return &c.Hotkeys[i]
		}
	}
	return nil
}
