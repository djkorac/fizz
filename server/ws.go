package server

import (
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	reconnectMin = 1 * time.Second
	reconnectMax = 30 * time.Second
	writeWait    = 10 * time.Second
	pongWait     = 30 * time.Second
	pingPeriod   = 20 * time.Second // must be < pongWait
)

const (
	frameVersion   = 0x01
	frameTypeEmoji = 0x01
	frameTypeError = 0x02
	frameTypeAuth  = 0x03

	frameSize     = 4  // Bytes per binary frame (version + type + 2 payload)
	closeGraceSec = 3  // Seconds to wait for graceful close
	authTokenLen  = 16 // Expected auth token length in bytes
	authFrameLen  = 18 // Auth frame length: version + type + token

	// Server error codes inside error frames.
	errCodeRateLimit = 1
	errCodeNoGroup   = 2
	errCodeBadAuth   = 3
	errCodeUnauth    = 4
)

// WSConn manages a WebSocket connection to the Fizz server.
type WSConn struct {
	url           string
	token         string
	conn          *websocket.Conn
	recv          chan uint16
	done          chan struct{}
	mu            sync.Mutex // protects conn and writes
	once          sync.Once
	onStateChange func(bool) // called when connection state changes
	stateMu       sync.Mutex // protects lastState and silenced
	lastState     bool       // last notified state
	silenced      bool       // when true, notifyState is a no-op
}

// DialWebSocket connects to the server's /ws endpoint and starts the read loop.
// recv is a shared channel owned by the caller; received emoji indices are sent on it.
//
// Transient dial failures are handled internally: a WSConn is still created and
// its read loop will retry with exponential backoff. Only permanent failures
// (e.g. auth rejection) return a non-nil error.
func DialWebSocket(baseURL, token string, recv chan uint16, onStateChange func(bool)) (*WSConn, error) {
	wsURL := buildWSURL(baseURL)

	conn, err := dial(wsURL, token)
	if err != nil {
		var authErr *AuthError
		if errors.As(err, &authErr) {
			return nil, err
		}
		slog.Warn("websocket initial dial failed, will retry", "error", err)
	}

	ws := &WSConn{
		url:           wsURL,
		token:         token,
		conn:          conn,
		recv:          recv,
		done:          make(chan struct{}),
		onStateChange: onStateChange,
	}
	if conn != nil {
		ws.notifyState(true)
	}
	go ws.readLoop()
	return ws, nil
}

// Silence suppresses all future state-change notifications from this
// connection.  Used when replacing a connection so the old Close does not
// emit a spurious "disconnected" event after the new connection is live.
func (ws *WSConn) Silence() {
	ws.stateMu.Lock()
	ws.silenced = true
	ws.stateMu.Unlock()
}

// notifyState fires the state-change callback when the connected state changes.
// The callback is invoked under stateMu to guarantee delivery order.
func (ws *WSConn) notifyState(connected bool) {
	if ws.onStateChange == nil {
		return
	}
	ws.stateMu.Lock()
	defer ws.stateMu.Unlock()
	if ws.silenced || ws.lastState == connected {
		return
	}
	ws.lastState = connected
	ws.onStateChange(connected)
}

// SendEmoji sends an emoji frame over the WebSocket.
func (ws *WSConn) SendEmoji(emojiIdx uint16) error {
	buf := make([]byte, 4)
	buf[0] = frameVersion
	buf[1] = frameTypeEmoji
	binary.BigEndian.PutUint16(buf[2:], emojiIdx)

	ws.mu.Lock()
	defer ws.mu.Unlock()

	select {
	case <-ws.done:
		return fmt.Errorf("websocket closed")
	default:
	}

	if ws.conn == nil {
		return fmt.Errorf("websocket reconnecting")
	}

	ws.conn.SetWriteDeadline(time.Now().Add(writeWait))
	return ws.conn.WriteMessage(websocket.BinaryMessage, buf)
}

// Close shuts down the WebSocket connection. Safe to call multiple times.
func (ws *WSConn) Close() {
	ws.once.Do(func() {
		close(ws.done)
		ws.mu.Lock()
		if ws.conn != nil {
			// Send graceful close frame, then close.
			ws.conn.WriteControl(
				websocket.CloseMessage,
				websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""),
				time.Now().Add(closeGraceSec*time.Second),
			)
			ws.conn.Close()
		}
		ws.mu.Unlock()
		// Atomically deliver "disconnected" and silence to prevent a
		// concurrent reconnect from delivering a stale "connected" after us.
		if ws.onStateChange != nil {
			ws.stateMu.Lock()
			if !ws.silenced && ws.lastState {
				ws.lastState = false
				ws.onStateChange(false)
			}
			ws.silenced = true
			ws.stateMu.Unlock()
		}
	})
}

// readLoop reads binary messages from the server, reconnecting on failure.
func (ws *WSConn) readLoop() {
	delay := reconnectMin
	for {
		ws.mu.Lock()
		conn := ws.conn
		ws.mu.Unlock()

		// No connection yet (initial dial failed) — go straight to reconnect.
		if conn == nil {
			if !ws.reconnect(&delay) {
				ws.Close()
				return
			}
			continue
		}

		conn.SetReadDeadline(time.Now().Add(pongWait))
		conn.SetPongHandler(func(string) error {
			conn.SetReadDeadline(time.Now().Add(pongWait))
			return nil
		})

		connStart := time.Now()
		stopPing := make(chan struct{})
		go ws.pingLoop(conn, stopPing)
		err := ws.readMessages(conn)
		close(stopPing)

		// Check if this was an intentional close.
		select {
		case <-ws.done:
			return
		default:
		}

		// Auth rejections are permanent — stop reconnecting.
		var authErr *AuthError
		if errors.As(err, &authErr) {
			slog.Error("websocket auth rejected, stopping", "error", authErr)
			ws.Close()
			return
		}

		slog.Error("websocket read error", "error", err)

		// Reset backoff if the connection lived long enough to be
		// considered stable (survived at least one pong cycle).
		if time.Since(connStart) >= pingPeriod {
			delay = reconnectMin
		}

		// Close the dead connection.
		ws.mu.Lock()
		if ws.conn == conn {
			ws.conn.Close()
			ws.conn = nil
		}
		ws.mu.Unlock()
		ws.notifyState(false)

		// Reconnect with exponential backoff.
		if !ws.reconnect(&delay) {
			ws.Close()
			return
		}
	}
}

// readMessages reads from conn until an error occurs.
// A single WebSocket message may contain multiple concatenated binary frames.
// Returns *AuthError if the server rejects authentication.
func (ws *WSConn) readMessages(conn *websocket.Conn) error {
	for {
		_, msg, err := conn.ReadMessage()
		if err != nil {
			return err
		}

		offset := 0
	frames:
		for offset < len(msg) {
			remaining := len(msg) - offset
			if remaining < 2 || msg[offset] != frameVersion {
				break
			}

			switch msg[offset+1] {
			case frameTypeEmoji:
				if remaining < frameSize {
					break frames
				}
				idx := binary.BigEndian.Uint16(msg[offset+2 : offset+frameSize])
				select {
				case ws.recv <- idx:
				case <-ws.done:
					return fmt.Errorf("closed")
				}
				offset += frameSize
			case frameTypeError:
				if remaining < frameSize {
					break frames
				}
				code := msg[offset+2]
				switch code {
				case errCodeRateLimit:
					slog.Warn("websocket rate limited by server")
				case errCodeNoGroup:
					slog.Warn("websocket not in a group")
				case errCodeBadAuth:
					return &AuthError{StatusCode: http.StatusUnauthorized, Message: "websocket: invalid auth message"}
				case errCodeUnauth:
					return &AuthError{StatusCode: http.StatusUnauthorized, Message: "websocket: unauthorized"}
				default:
					slog.Warn("websocket unknown error code", "code", code)
				}
				offset += frameSize
			default: // Unknown type — discard remainder
				break frames
			}
		}
	}
}

// pingLoop sends periodic pings to keep the connection alive and detect dead peers.
func (ws *WSConn) pingLoop(conn *websocket.Conn, stop <-chan struct{}) {
	ticker := time.NewTicker(pingPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(writeWait))
			if err != nil {
				return
			}
		case <-stop:
			return
		case <-ws.done:
			return
		}
	}
}

// reconnect attempts to re-establish the WebSocket connection with exponential backoff.
// Returns true on success, false if done was closed or auth was rejected.
// delay is carried across reconnect cycles so backoff persists when a server
// accepts connections but drops them immediately.
func (ws *WSConn) reconnect(delay *time.Duration) bool {
	for {
		slog.Info("websocket reconnecting", "delay", *delay)

		select {
		case <-ws.done:
			return false
		case <-time.After(*delay):
		}

		conn, err := dial(ws.url, ws.token)
		if err != nil {
			var authErr *AuthError
			if errors.As(err, &authErr) {
				slog.Error("websocket reconnect auth rejected, stopping", "error", err)
				return false
			}
			slog.Error("websocket reconnect failed", "error", err)
			*delay *= 2
			if *delay > reconnectMax {
				*delay = reconnectMax
			}
			continue
		}

		// Re-check done under lock: Close() may have been called while we were dialing.
		ws.mu.Lock()
		select {
		case <-ws.done:
			ws.mu.Unlock()
			conn.Close()
			return false
		default:
		}
		ws.conn = conn
		ws.mu.Unlock()
		ws.notifyState(true)
		slog.Info("websocket reconnected")
		return true
	}
}

func buildWSURL(baseURL string) string {
	wsURL := baseURL
	if rest, ok := strings.CutPrefix(wsURL, "https://"); ok {
		wsURL = "wss://" + rest
	} else if rest, ok := strings.CutPrefix(wsURL, "http://"); ok {
		wsURL = "ws://" + rest
	}
	return strings.TrimRight(wsURL, "/") + "/ws"
}

// dial connects to the WebSocket endpoint and authenticates using a binary auth
// frame as the first message. The upgrade itself is unauthenticated.
//
// Wire protocol:
//
//	Client → Server: [0x01][0x03][token: 16 ASCII bytes]  (18 bytes total)
//	Server → Client on failure: [0x01][0x02][error_code][0x00]
//	Server → Client on success: (no ack — connection is live)
func dial(wsURL, token string) (*websocket.Conn, error) {
	tokenBytes := []byte(token)
	if len(tokenBytes) != authTokenLen {
		return nil, fmt.Errorf("websocket auth: token must be %d bytes, got %d", authTokenLen, len(tokenBytes))
	}

	conn, resp, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if resp != nil {
		resp.Body.Close()
	}
	if err != nil {
		return nil, fmt.Errorf("websocket dial: %w", err)
	}

	// Send binary auth frame: [version][type][token]
	authFrame := make([]byte, authFrameLen)
	authFrame[0] = frameVersion
	authFrame[1] = frameTypeAuth
	copy(authFrame[2:], tokenBytes)
	conn.SetWriteDeadline(time.Now().Add(writeWait))
	if err := conn.WriteMessage(websocket.BinaryMessage, authFrame); err != nil {
		conn.Close()
		return nil, fmt.Errorf("websocket auth frame: %w", err)
	}

	// The server sends no ack on success. Any rejection arrives as an error
	// frame in the read loop, which will return *AuthError to stop reconnecting.
	return conn, nil
}
