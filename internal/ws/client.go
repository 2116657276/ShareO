package ws

import (
	"log/slog"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

const (
	// Time allowed to write a message to the peer.
	writeWait = 10 * time.Second

	// Time allowed to read the next pong message from the peer.
	pongWait = 90 * time.Second

	// Send pings to peer with this period. Must be less than pongWait.
	pingPeriod = 30 * time.Second

	// Maximum message size allowed from peer.
	maxMessageSize = 4096

	// Send channel buffer size.
	sendBufSize = 256
)

// Client represents a single WebSocket connection.
type Client struct {
	hub        *Hub
	conn       *websocket.Conn
	userID     int64
	send       chan []byte
	done       chan struct{}
	presenceMu sync.Mutex
	onPulse    func(int64)
	onClose    func(int64)
	closeOnce  sync.Once
}

// NewClient wraps an upgraded WebSocket connection as a Client.
func NewClient(hub *Hub, conn *websocket.Conn, userID int64, onPulse, onClose func(int64)) *Client {
	return &Client{
		hub:     hub,
		conn:    conn,
		userID:  userID,
		send:    make(chan []byte, sendBufSize),
		done:    make(chan struct{}),
		onPulse: onPulse,
		onClose: onClose,
	}
}

// readPump reads messages from the WebSocket connection.
// For this design, the server does not expect INCOMING WS messages — all sends go via REST.
// readPump only handles pong messages and detects disconnection.
func (c *Client) readPump() {
	defer c.shutdown()

	c.conn.SetReadLimit(maxMessageSize)
	c.conn.SetReadDeadline(time.Now().Add(pongWait))
	c.conn.SetPongHandler(func(string) error {
		c.conn.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	for {
		_, _, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				slog.Warn("unexpected websocket close", "user_id", c.userID, "err", err)
			}
			break
		}
	}
}

// writePump writes messages from the send channel to the WebSocket connection.
// It also sends periodic ping messages to keep the connection alive.
func (c *Client) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		c.shutdown()
	}()

	c.pulse()
	for {
		select {
		case <-c.done:
			return
		default:
		}
		select {
		case <-c.done:
			return
		case message := <-c.send:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.TextMessage, message); err != nil {
				return
			}

		case <-ticker.C:
			c.conn.SetWriteDeadline(time.Now().Add(writeWait))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
			c.pulse()
		}
	}
}

func (c *Client) pulse() {
	if c.onPulse == nil {
		return
	}
	c.presenceMu.Lock()
	defer c.presenceMu.Unlock()
	select {
	case <-c.done:
	default:
		c.onPulse(c.userID)
	}
}

// Close closes the client connection gracefully.
func (c *Client) Close() {
	c.shutdown()
}

func (c *Client) shutdown() {
	c.closeOnce.Do(func() {
		if c.done != nil {
			close(c.done)
		}
		c.hub.Unregister(c)
		if c.conn != nil {
			_ = c.conn.Close()
		}
		if c.onClose != nil {
			c.presenceMu.Lock()
			defer c.presenceMu.Unlock()
			c.onClose(c.userID)
		}
	})
}

// Start launches the read and write goroutines. Blocks until the client registers.
func (c *Client) Start() {
	c.hub.registerClient(c, true)
}
