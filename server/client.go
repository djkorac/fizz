package server

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	httpTimeout  = 10 * time.Second // Default HTTP client timeout
	maxRespBody  = 1 << 20          // Max response body read (1 MiB)
	maxErrorBody = 1 << 16          // Max error body read (64 KiB)
)

const maxGroupIDLen = 100

var validGroupID = regexp.MustCompile(`^[a-z]+-[a-z]+-[a-z]+$`)

// ValidateGroupID reports whether s looks like a well-formed group ID.
func ValidateGroupID(s string) bool {
	return len(s) <= maxGroupIDLen && validGroupID.MatchString(s)
}

// AuthError represents an HTTP 401 authentication rejection from the server.
type AuthError struct {
	StatusCode int
	Message    string
}

func (e *AuthError) Error() string {
	return fmt.Sprintf("auth error (%d): %s", e.StatusCode, e.Message)
}

// Client is an API client for the Fizz server (HTTP + WebSocket).
type Client struct {
	baseURL         string
	tokenMu         sync.RWMutex
	token           string
	http            *http.Client
	recv            chan uint16 // stable channel shared across WSConn lifetimes
	wsMu            sync.RWMutex
	ws              *WSConn
	onWSStateChange func(bool) // forwarded to each WSConn
}

// NewClient creates a new server API client.
func NewClient(baseURL, token string) *Client {
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		token:   token,
		http:    &http.Client{Timeout: httpTimeout},
		recv:    make(chan uint16, 64),
	}
}

// SetToken updates the auth token.
func (c *Client) SetToken(token string) {
	c.tokenMu.Lock()
	c.token = token
	c.tokenMu.Unlock()
}

// SetOnWSStateChange registers a callback invoked when the WebSocket
// connection state changes.  Must be called before ConnectWS.
func (c *Client) SetOnWSStateChange(fn func(connected bool)) {
	c.onWSStateChange = fn
}

// Token returns the current auth token.
func (c *Client) Token() string {
	c.tokenMu.RLock()
	defer c.tokenMu.RUnlock()
	return c.token
}

// Register creates a new account and returns the auth token.
func (c *Client) Register() (string, error) {
	req, err := http.NewRequest("POST", c.baseURL+"/auth/register", nil)
	if err != nil {
		return "", err
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("register: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", parseError(resp)
	}

	var result struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRespBody)).Decode(&result); err != nil {
		return "", fmt.Errorf("register: failed to parse response: %w", err)
	}
	if result.Token == "" {
		return "", fmt.Errorf("register: server returned empty token")
	}
	return result.Token, nil
}

// ValidateToken checks whether the current token is accepted by the server.
// On success, returns the user's current group ID (empty string if not in a group).
func (c *Client) ValidateToken() (groupID string, err error) {
	resp, err := c.doAuth("GET", "/auth/validate", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", parseError(resp)
	}

	var result struct {
		GroupID string `json:"group_id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRespBody)).Decode(&result); err != nil {
		return "", fmt.Errorf("validate: failed to parse response: %w", err)
	}
	return result.GroupID, nil
}

// CreateGroup creates a new group and returns the group ID.
func (c *Client) CreateGroup() (string, error) {
	resp, err := c.doAuth("POST", "/groups", nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", parseError(resp)
	}

	var result struct {
		GroupID string `json:"group_id"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRespBody)).Decode(&result); err != nil {
		return "", fmt.Errorf("create group: failed to parse response: %w", err)
	}
	if result.GroupID == "" {
		return "", fmt.Errorf("create group: server returned empty group ID")
	}
	return result.GroupID, nil
}

// JoinGroup joins an existing group by ID.
func (c *Client) JoinGroup(groupID string) error {
	if !ValidateGroupID(groupID) {
		return fmt.Errorf("join group: invalid group ID: %q", groupID)
	}
	resp, err := c.doAuth("POST", "/groups/"+groupID+"/join", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return parseError(resp)
	}
	return nil
}

// LeaveGroup leaves the current group.
func (c *Client) LeaveGroup() error {
	resp, err := c.doAuth("DELETE", "/groups/leave", nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNoContent {
		return parseError(resp)
	}
	return nil
}

// doAuth performs an authenticated HTTP request.
func (c *Client) doAuth(method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequest(method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	c.tokenMu.RLock()
	req.Header.Set("Authorization", "Bearer "+c.token)
	c.tokenMu.RUnlock()
	return c.http.Do(req)
}

// Recv returns a channel that receives emoji indices from group members.
// The channel is stable across WebSocket reconnections and is never nil.
func (c *Client) Recv() <-chan uint16 {
	return c.recv
}

// SendEmoji sends an emoji frame over the current WebSocket connection.
func (c *Client) SendEmoji(emojiIdx uint16) error {
	c.wsMu.RLock()
	ws := c.ws
	c.wsMu.RUnlock()
	if ws == nil {
		return fmt.Errorf("websocket not connected")
	}
	return ws.SendEmoji(emojiIdx)
}

// ConnectWS establishes a WebSocket connection to the server.
//
// Transient dial failures are handled internally by the WSConn's reconnect
// loop. Only permanent failures (auth rejection) prevent a connection from
// being created.
func (c *Client) ConnectWS() {
	c.tokenMu.RLock()
	token := c.token
	c.tokenMu.RUnlock()

	c.wsMu.Lock()
	defer c.wsMu.Unlock()

	ws, err := DialWebSocket(c.baseURL, token, c.recv, c.onWSStateChange)
	if err != nil {
		// Only auth rejection reaches here; transient errors are
		// retried inside the WSConn read loop.
		slog.Error("websocket connect failed", "error", err)
		return
	}
	old := c.ws
	c.ws = ws
	if old != nil {
		old.Silence() // prevent old connection's Close from firing a spurious "disconnected" callback
		old.Close()
	}
}

// DisconnectWS closes the WebSocket connection if one is active.
func (c *Client) DisconnectWS() {
	c.wsMu.Lock()
	ws := c.ws
	c.ws = nil
	c.wsMu.Unlock()
	if ws != nil {
		ws.Close()
	}
}

// parseError extracts an error message from a non-success HTTP response.
// Returns *AuthError for 401 status codes so callers can distinguish auth
// rejection from other errors.
func parseError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody))

	msg := string(body)
	var errResp struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &errResp) == nil && errResp.Error != "" {
		msg = errResp.Error
	}

	if resp.StatusCode == http.StatusUnauthorized {
		return &AuthError{StatusCode: resp.StatusCode, Message: msg}
	}

	return fmt.Errorf("server error (%d): %s", resp.StatusCode, msg)
}
