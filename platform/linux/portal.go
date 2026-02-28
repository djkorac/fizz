//go:build linux

package linux

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"fizz/config"

	dbus "github.com/godbus/dbus/v5"
)

const (
	portalDest      = "org.freedesktop.portal.Desktop"
	portalPath      = "/org/freedesktop/portal/desktop"
	portalShortIf   = "org.freedesktop.portal.GlobalShortcuts"
	portalRequestIf = "org.freedesktop.portal.Request"

	portalResponseTimeout = 5 * time.Second
)

// portalShortcut is a D-Bus struct (sa{sv}) for BindShortcuts.
type portalShortcut struct {
	ID      string
	Options map[string]dbus.Variant
}

// portalShortcuts manages XDG Desktop Portal GlobalShortcuts for Wayland hotkeys.
//
// Connection lifecycle: closed==false guarantees conn!=nil (active session).
// closed==true means the session is dead; conn may be non-nil (awaiting lazy
// cleanup by reconnect) or nil (already torn down). All reads/writes of conn
// and closed are under mu; opMu serializes the higher-level operations
// (bind, reconnect, close) that transition between states.
type portalShortcuts struct {
	conn        *dbus.Conn
	senderName  string          // bus name munged for request paths (e.g. "1_42")
	sessionPath dbus.ObjectPath // from CreateSession
	hotkeyOut   chan<- string    // writes to X11Popup.globalHotkey

	opMu       sync.Mutex       // serializes bind/reconnect/close operations
	tokenSeq   atomic.Uint32    // incrementing handle_token counter
	responseCh chan *dbus.Signal // signalLoop forwards Response signals here

	mu       sync.Mutex
	boundIDs map[string]bool // all shortcut IDs KDE knows about for this session
	bindMode bool
	closed   bool            // see lifecycle comment above
	done     chan struct{}
}

// newPortalShortcuts creates a portal shortcuts manager.
// Returns nil if not running on Wayland or if the portal is unavailable.
func newPortalShortcuts(hotkeyOut chan<- string) *portalShortcuts {
	if os.Getenv("WAYLAND_DISPLAY") == "" {
		return nil
	}

	conn, err := dbus.SessionBusPrivate()
	if err != nil {
		slog.Error("portal session bus connection failed", "error", err)
		return nil
	}
	if err := conn.Auth(nil); err != nil {
		conn.Close()
		slog.Error("portal dbus auth failed", "error", err)
		return nil
	}
	if err := conn.Hello(); err != nil {
		conn.Close()
		slog.Error("portal dbus hello failed", "error", err)
		return nil
	}

	// Compute sender name: strip leading ':', replace '.' with '_'
	busName := conn.Names()[0]
	senderName := strings.ReplaceAll(strings.TrimPrefix(busName, ":"), ".", "_")

	ps := &portalShortcuts{
		conn:       conn,
		senderName: senderName,
		hotkeyOut:  hotkeyOut,
		boundIDs:   make(map[string]bool),
		done:       make(chan struct{}),
	}

	sigCh := make(chan *dbus.Signal, 16)
	conn.Signal(sigCh)

	// CreateSession
	sessionPath, err := ps.createSession(sigCh)
	if err != nil {
		conn.Close()
		slog.Error("portal session creation failed", "error", err)
		return nil
	}
	ps.sessionPath = sessionPath

	// Discover stale shortcuts from previous sessions that KDE may have persisted
	ps.boundIDs = ps.listShortcuts(sigCh)

	// Subscribe to Activated signals on the session path (not the portal path)
	if err := conn.AddMatchSignal(
		dbus.WithMatchObjectPath(sessionPath),
		dbus.WithMatchInterface(portalShortIf),
		dbus.WithMatchMember("Activated"),
	); err != nil {
		conn.Close()
		slog.Error("portal activated signal subscription failed", "error", err)
		return nil
	}

	go ps.signalLoop(sigCh)

	slog.Info("portal session created", "path", sessionPath)
	return ps
}

// createSession calls CreateSession and waits for the Response signal.
func (ps *portalShortcuts) createSession(sigCh <-chan *dbus.Signal) (dbus.ObjectPath, error) {
	token := "fizz_cs"
	sessionToken := "fizz_session"

	expectedPath := dbus.ObjectPath(fmt.Sprintf("/org/freedesktop/portal/desktop/request/%s/%s", ps.senderName, token))

	// Add match for the response signal
	if err := ps.conn.AddMatchSignal(
		dbus.WithMatchObjectPath(expectedPath),
		dbus.WithMatchInterface(portalRequestIf),
		dbus.WithMatchMember("Response"),
	); err != nil {
		return "", fmt.Errorf("add response match: %w", err)
	}
	defer ps.conn.RemoveMatchSignal(
		dbus.WithMatchObjectPath(expectedPath),
		dbus.WithMatchInterface(portalRequestIf),
		dbus.WithMatchMember("Response"),
	)

	opts := map[string]dbus.Variant{
		"handle_token":         dbus.MakeVariant(token),
		"session_handle_token": dbus.MakeVariant(sessionToken),
	}

	obj := ps.conn.Object(portalDest, portalPath)
	call := obj.Call(portalShortIf+".CreateSession", 0, opts)
	if call.Err != nil {
		return "", fmt.Errorf("CreateSession call: %w", call.Err)
	}

	// Wait for Response signal
	timer := time.NewTimer(portalResponseTimeout)
	defer timer.Stop()

	for {
		select {
		case sig := <-sigCh:
			if sig.Path == expectedPath && sig.Name == portalRequestIf+".Response" {
				if len(sig.Body) < 2 {
					return "", fmt.Errorf("response signal has %d body elements", len(sig.Body))
				}
				code, ok := sig.Body[0].(uint32)
				if !ok {
					return "", fmt.Errorf("response code is not uint32")
				}
				if code != 0 {
					return "", fmt.Errorf("CreateSession returned code %d", code)
				}
				results, ok := sig.Body[1].(map[string]dbus.Variant)
				if !ok {
					return "", fmt.Errorf("response results is not map[string]Variant")
				}
				sessionHandle, ok := results["session_handle"]
				if !ok {
					return "", fmt.Errorf("no session_handle in response")
				}
				path, ok := sessionHandle.Value().(string)
				if !ok {
					return "", fmt.Errorf("session_handle is not string")
				}
				return dbus.ObjectPath(path), nil
			}
		case <-timer.C:
			return "", fmt.Errorf("timeout waiting for CreateSession response")
		}
	}
}

// listShortcuts calls ListShortcuts to discover shortcuts KDE persisted from
// previous sessions. Returns all discovered shortcut IDs.
func (ps *portalShortcuts) listShortcuts(sigCh <-chan *dbus.Signal) map[string]bool {
	token := "fizz_ls"
	expectedPath := dbus.ObjectPath(fmt.Sprintf("/org/freedesktop/portal/desktop/request/%s/%s", ps.senderName, token))

	if err := ps.conn.AddMatchSignal(
		dbus.WithMatchObjectPath(expectedPath),
		dbus.WithMatchInterface(portalRequestIf),
		dbus.WithMatchMember("Response"),
	); err != nil {
		return make(map[string]bool)
	}
	defer ps.conn.RemoveMatchSignal(
		dbus.WithMatchObjectPath(expectedPath),
		dbus.WithMatchInterface(portalRequestIf),
		dbus.WithMatchMember("Response"),
	)

	opts := map[string]dbus.Variant{
		"handle_token": dbus.MakeVariant(token),
	}

	obj := ps.conn.Object(portalDest, portalPath)
	call := obj.Call(portalShortIf+".ListShortcuts", 0, ps.sessionPath, opts)
	if call.Err != nil {
		slog.Warn("portal list shortcuts failed", "error", call.Err)
		return make(map[string]bool)
	}

	timer := time.NewTimer(portalResponseTimeout)
	defer timer.Stop()

	for {
		select {
		case sig := <-sigCh:
			if sig.Path == expectedPath && sig.Name == portalRequestIf+".Response" {
				ids := parseShortcutIDs(sig)
				if len(ids) > 0 {
					slog.Debug("portal found stale shortcuts from previous session", "count", len(ids))
				}
				return ids
			}
		case <-timer.C:
			slog.Warn("portal timeout waiting for list shortcuts response")
			return make(map[string]bool)
		}
	}
}

// parseShortcutIDs extracts shortcut IDs from a ListShortcuts Response signal.
func parseShortcutIDs(sig *dbus.Signal) map[string]bool {
	ids := make(map[string]bool)
	if len(sig.Body) < 2 {
		return ids
	}
	code, ok := sig.Body[0].(uint32)
	if !ok || code != 0 {
		return ids
	}
	results, ok := sig.Body[1].(map[string]dbus.Variant)
	if !ok {
		return ids
	}
	shortcutsVar, ok := results["shortcuts"]
	if !ok {
		return ids
	}

	// shortcuts is a(sa{sv}). godbus unmarshals this as [][]interface{},
	// where each inner slice is [string, map[string]dbus.Variant].
	switch shortcuts := shortcutsVar.Value().(type) {
	case [][]interface{}:
		for _, s := range shortcuts {
			if len(s) > 0 {
				if id, ok := s[0].(string); ok {
					ids[id] = true
				}
			}
		}
	}

	return ids
}

// closeDone closes the done channel if not already closed. Must be called with mu held.
func (ps *portalShortcuts) closeDone() {
	if !ps.closed {
		ps.closed = true
		close(ps.done)
	}
}

// signalLoop processes incoming D-Bus signals.
func (ps *portalShortcuts) signalLoop(sigCh <-chan *dbus.Signal) {
	for {
		select {
		case <-ps.done:
			return
		case sig, ok := <-sigCh:
			if !ok {
				return
			}
			switch sig.Name {
			case portalShortIf + ".Activated":
				ps.handleActivated(sig)
			case portalRequestIf + ".Response":
				ps.mu.Lock()
				ch := ps.responseCh
				ps.mu.Unlock()
				if ch != nil {
					select {
					case ch <- sig:
					default:
					}
				}
			}
		}
	}
}

// handleActivated processes a GlobalShortcuts.Activated signal.
func (ps *portalShortcuts) handleActivated(sig *dbus.Signal) {
	// Body: [session_handle, shortcut_id string, timestamp uint64, options map]
	if len(sig.Body) < 2 {
		return
	}
	shortcutID, ok := sig.Body[1].(string)
	if !ok {
		return
	}

	ps.mu.Lock()
	inBind := ps.bindMode
	active := ps.boundIDs[shortcutID]
	ps.mu.Unlock()

	if inBind || !active {
		return
	}

	select {
	case ps.hotkeyOut <- shortcutID:
	default:
	}
}

// bindShortcuts registers (or re-registers) shortcuts via the portal.
// Pass nil/empty to unbind all. Shortcuts previously registered but absent
// from bindings are explicitly deactivated with an empty trigger so KDE
// removes them from KGlobalAccel.
func (ps *portalShortcuts) bindShortcuts(bindings []config.HotkeyBinding) {
	ps.opMu.Lock()
	defer ps.opMu.Unlock()

	ps.mu.Lock()
	if ps.closed {
		if len(bindings) == 0 {
			ps.mu.Unlock()
			return
		}
		ps.mu.Unlock()
		if !ps.reconnect() {
			return
		}
		ps.mu.Lock()
	}

	// Build set of active IDs
	activeIDs := make(map[string]bool, len(bindings))
	for _, b := range bindings {
		activeIDs[b.EmojiName] = true
	}

	// Collect stale IDs that need deactivation
	var staleIDs []string
	for id := range ps.boundIDs {
		if !activeIDs[id] {
			staleIDs = append(staleIDs, id)
		}
	}

	// No bindings and no stale IDs to deactivate — close the session so
	// KDE fully deregisters shortcuts from KGlobalAccel. Sending an empty
	// BindShortcuts array causes KDE to kill the session without cleanup.
	// Reconnect creates a new session when shortcuts are bound again.
	//
	// When stale IDs exist (e.g. unbindAll during bind mode), we keep the
	// session alive and send empty triggers so KDE stops intercepting
	// those combos while the user picks a new one.
	if len(bindings) == 0 && len(staleIDs) == 0 {
		ps.boundIDs = make(map[string]bool)
		ps.closeDone()
		sessionPath := ps.sessionPath
		conn := ps.conn
		ps.conn = nil
		ps.mu.Unlock()

		obj := conn.Object(portalDest, sessionPath)
		obj.Call("org.freedesktop.portal.Session.Close", 0)
		conn.Close()
		slog.Info("portal session closed")
		return
	}
	conn := ps.conn
	sessionPath := ps.sessionPath
	ps.mu.Unlock()

	seq := ps.tokenSeq.Add(1)
	token := fmt.Sprintf("fizz_bind_%d", seq)
	expectedPath := dbus.ObjectPath(fmt.Sprintf("/org/freedesktop/portal/desktop/request/%s/%s", ps.senderName, token))

	// Set up response channel
	respCh := make(chan *dbus.Signal, 1)
	ps.mu.Lock()
	ps.responseCh = respCh
	ps.mu.Unlock()
	defer func() {
		ps.mu.Lock()
		ps.responseCh = nil
		ps.mu.Unlock()
	}()

	// Add response signal match
	if err := conn.AddMatchSignal(
		dbus.WithMatchObjectPath(expectedPath),
		dbus.WithMatchInterface(portalRequestIf),
		dbus.WithMatchMember("Response"),
	); err != nil {
		slog.Warn("portal bind response match failed", "error", err)
		return
	}
	defer conn.RemoveMatchSignal(
		dbus.WithMatchObjectPath(expectedPath),
		dbus.WithMatchInterface(portalRequestIf),
		dbus.WithMatchMember("Response"),
	)

	// Build shortcuts array: active bindings with triggers + stale IDs with empty trigger
	shortcuts := make([]portalShortcut, 0, len(bindings)+len(staleIDs))
	for _, b := range bindings {
		shortcuts = append(shortcuts, portalShortcut{
			ID: b.EmojiName,
			Options: map[string]dbus.Variant{
				"description":       dbus.MakeVariant("Fizz: " + b.EmojiName),
				"preferred_trigger": dbus.MakeVariant(formatTrigger(b)),
			},
		})
	}
	for _, id := range staleIDs {
		shortcuts = append(shortcuts, portalShortcut{
			ID: id,
			Options: map[string]dbus.Variant{
				"description":       dbus.MakeVariant("Fizz: " + id),
				"preferred_trigger": dbus.MakeVariant(""),
			},
		})
	}

	opts := map[string]dbus.Variant{
		"handle_token": dbus.MakeVariant(token),
	}

	obj := conn.Object(portalDest, portalPath)
	call := obj.Call(portalShortIf+".BindShortcuts", 0, sessionPath, shortcuts, "", opts)
	if call.Err != nil {
		slog.Error("portal bind shortcuts call failed", "error", call.Err)
		errMsg := call.Err.Error()
		if strings.Contains(errMsg, "Invalid session") ||
			strings.Contains(errMsg, "disconnected") ||
			strings.Contains(errMsg, "no such object") {
			slog.Error("portal session dead, disabling shortcuts")
			ps.mu.Lock()
			ps.closeDone()
			ps.mu.Unlock()
		}
		return
	}

	// Wait for response
	timer := time.NewTimer(portalResponseTimeout)
	defer timer.Stop()

	ok := false
	select {
	case sig := <-respCh:
		if sig != nil && len(sig.Body) >= 1 {
			if code, cok := sig.Body[0].(uint32); cok {
				if code != 0 {
					slog.Debug("portal bind shortcuts returned non-zero code", "code", code)
				} else {
					ok = true
				}
			}
		}
	case <-timer.C:
		slog.Warn("portal timeout waiting for bind shortcuts response")
	case <-ps.done:
	}

	if ok {
		ps.mu.Lock()
		ps.boundIDs = activeIDs

		// KDE doesn't reliably stop firing Activated signals for shortcuts
		// with empty triggers. Close the session so KDE fully deregisters
		// them from KGlobalAccel. Reconnect creates a new session when
		// shortcuts are bound again.
		if len(activeIDs) == 0 {
			ps.closeDone()
			sessionPath := ps.sessionPath
			conn := ps.conn
			ps.conn = nil
			ps.mu.Unlock()

			obj := conn.Object(portalDest, sessionPath)
			obj.Call("org.freedesktop.portal.Session.Close", 0)
			conn.Close()
			slog.Info("portal session closed")
			return
		}
		ps.mu.Unlock()
	}
}

// unbindAll unregisters all shortcuts.
func (ps *portalShortcuts) unbindAll() {
	ps.bindShortcuts(nil)
}

// setBindMode sets the bind mode flag. Safe to call with popup mutex held.
func (ps *portalShortcuts) setBindMode(active bool) {
	ps.mu.Lock()
	ps.bindMode = active
	ps.mu.Unlock()
}

// reconnect tears down the dead D-Bus connection and creates a fresh portal
// session. Must be called with opMu held. Returns true on success.
func (ps *portalShortcuts) reconnect() bool {
	// Stop old signal loop and release old connection.
	ps.mu.Lock()
	oldConn := ps.conn
	ps.conn = nil
	ps.closeDone()
	ps.mu.Unlock()

	if oldConn != nil {
		oldConn.Close()
	}

	conn, err := dbus.SessionBusPrivate()
	if err != nil {
		slog.Error("portal reconnect session bus failed", "error", err)
		return false
	}
	if err := conn.Auth(nil); err != nil {
		conn.Close()
		slog.Error("portal reconnect auth failed", "error", err)
		return false
	}
	if err := conn.Hello(); err != nil {
		conn.Close()
		slog.Error("portal reconnect hello failed", "error", err)
		return false
	}

	busName := conn.Names()[0]
	senderName := strings.ReplaceAll(strings.TrimPrefix(busName, ":"), ".", "_")

	// Set connection fields before CreateSession (it reads ps.conn/senderName).
	ps.mu.Lock()
	ps.conn = conn
	ps.senderName = senderName
	ps.mu.Unlock()

	sigCh := make(chan *dbus.Signal, 16)
	conn.Signal(sigCh)

	sessionPath, err := ps.createSession(sigCh)
	if err != nil {
		conn.Close()
		ps.mu.Lock()
		ps.conn = nil
		ps.mu.Unlock()
		slog.Error("portal reconnect session creation failed", "error", err)
		return false
	}

	ps.mu.Lock()
	ps.sessionPath = sessionPath
	ps.mu.Unlock()

	boundIDs := ps.listShortcuts(sigCh)

	if err := conn.AddMatchSignal(
		dbus.WithMatchObjectPath(sessionPath),
		dbus.WithMatchInterface(portalShortIf),
		dbus.WithMatchMember("Activated"),
	); err != nil {
		conn.Close()
		ps.mu.Lock()
		ps.conn = nil
		ps.mu.Unlock()
		slog.Error("portal reconnect activated match failed", "error", err)
		return false
	}

	ps.mu.Lock()
	ps.boundIDs = boundIDs
	ps.closed = false
	ps.done = make(chan struct{})
	ps.mu.Unlock()

	go ps.signalLoop(sigCh)

	slog.Info("portal session recreated", "path", sessionPath)
	return true
}

// close tears down the portal session and D-Bus connection.
func (ps *portalShortcuts) close() {
	ps.mu.Lock()
	if ps.closed {
		conn := ps.conn
		ps.conn = nil
		ps.mu.Unlock()
		if conn != nil {
			conn.Close()
		}
		return
	}
	ps.mu.Unlock()

	// Deactivate shortcuts via empty triggers so KDE removes them from
	// KGlobalAccel. If there were no stale IDs, bindShortcuts already
	// closed the session and we return via the ps.closed guard above on
	// re-entry. Otherwise close the session explicitly below.
	ps.bindShortcuts(nil)

	ps.mu.Lock()
	if ps.closed {
		ps.mu.Unlock()
		return
	}
	ps.closeDone()
	sessionPath := ps.sessionPath
	conn := ps.conn
	ps.conn = nil
	ps.mu.Unlock()

	obj := conn.Object(portalDest, sessionPath)
	obj.Call("org.freedesktop.portal.Session.Close", 0)
	conn.Close()
}

// formatTrigger converts a HotkeyBinding to XDG portal preferred_trigger format.
// The spec requires modifiers in uppercase joined by "+": e.g. "CTRL+ALT+1".
func formatTrigger(b config.HotkeyBinding) string {
	var parts []string
	if b.Ctrl {
		parts = append(parts, "CTRL")
	}
	if b.Alt {
		parts = append(parts, "ALT")
	}
	if len(b.Key) > 0 {
		parts = append(parts, strings.ToUpper(b.Key))
	}
	return strings.Join(parts, "+")
}
