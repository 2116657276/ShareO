package ws

import (
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
)

// Hub maintains the set of active WebSocket connections, indexed by userID.
// A single user may have multiple connections (phone + desktop).
type Hub struct {
	mu          sync.RWMutex
	conns       map[int64]map[*Client]bool // userID → set of connections
	onlineEpoch atomic.Uint64
	register    chan registration
	pumps       sync.WaitGroup

	// stop signals the Hub to shut down.
	stop     chan struct{}
	stopOnce sync.Once
	stopped  chan struct{}
}

type registration struct {
	client     *Client
	startPumps bool
	registered chan struct{}
}

// NewHub creates and starts a Hub. The Hub runs until Stop is called.
func NewHub() *Hub {
	h := &Hub{
		conns:    make(map[int64]map[*Client]bool),
		register: make(chan registration),
		stop:     make(chan struct{}),
		stopped:  make(chan struct{}),
	}
	go h.run()
	return h
}

// run serializes registration and shutdown so no pumps can be added once
// shutdown begins waiting for them.
func (h *Hub) run() {
	defer close(h.stopped)
	for {
		select {
		case req := <-h.register:
			h.addClient(req)
		case <-h.stop:
			h.closeClients()
			return
		}
	}
}

func (h *Hub) addClient(req registration) {
	defer close(req.registered)
	c := req.client
	h.mu.Lock()
	select {
	case <-c.done:
		h.mu.Unlock()
		return
	default:
	}
	wasOffline := len(h.conns[c.userID]) == 0
	if h.conns[c.userID] == nil {
		h.conns[c.userID] = make(map[*Client]bool)
	}
	h.conns[c.userID][c] = true
	if wasOffline {
		h.onlineEpoch.Add(1)
	}
	h.mu.Unlock()

	if req.startPumps {
		h.pumps.Add(2)
		go func() {
			defer h.pumps.Done()
			c.readPump()
		}()
		go func() {
			defer h.pumps.Done()
			c.writePump()
		}()
	}
}

func (h *Hub) closeClients() {
	h.mu.RLock()
	var active []*Client
	for _, clients := range h.conns {
		for c := range clients {
			active = append(active, c)
		}
	}
	h.mu.RUnlock()

	var closing sync.WaitGroup
	for _, c := range active {
		closing.Add(1)
		go func() {
			defer closing.Done()
			c.Close()
		}()
	}
	closing.Wait()
	h.pumps.Wait()
}

// Register adds a client to the Hub once its WS handshake is complete.
func (h *Hub) Register(c *Client) {
	h.registerClient(c, false)
}

func (h *Hub) registerClient(c *Client, startPumps bool) {
	req := registration{client: c, startPumps: startPumps, registered: make(chan struct{})}
	select {
	case <-h.stop:
		c.Close()
		return
	default:
	}
	select {
	case h.register <- req:
		<-req.registered
	case <-h.stop:
		c.Close()
	}
}

// Unregister removes a client from the Hub (called when connection closes).
func (h *Hub) Unregister(c *Client) {
	h.mu.Lock()
	defer h.mu.Unlock()

	if clients, ok := h.conns[c.userID]; ok {
		delete(clients, c)
		if len(clients) == 0 {
			delete(h.conns, c.userID)
			h.onlineEpoch.Add(1)
		}
	}
}

// OnlineEpoch returns a monotonically increasing counter bumped whenever any
// user transitions between offline and online in this Hub.
func (h *Hub) OnlineEpoch() uint64 {
	return h.onlineEpoch.Load()
}

// SendToUsers delivers a message to all online connections of the given users.
// msg will be JSON-encoded before sending. Silently skips offline users.
func (h *Hub) SendToUsers(userIDs []int64, msg any) {
	data, err := json.Marshal(msg)
	if err != nil {
		slog.Error("failed to marshal websocket message", "err", err)
		return
	}

	h.mu.RLock()
	defer h.mu.RUnlock()

	for _, uid := range userIDs {
		if clients, ok := h.conns[uid]; ok {
			for c := range clients {
				select {
				case c.send <- data:
				default:
					// Buffer full — close this connection
					go c.Close()
				}
			}
		}
	}
}

// IsOnline returns true if the user has at least one active WebSocket connection.
func (h *Hub) IsOnline(userID int64) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	clients, ok := h.conns[userID]
	return ok && len(clients) > 0
}

// Stop shuts down the Hub and closes all connections.
func (h *Hub) Stop() {
	h.stopOnce.Do(func() { close(h.stop) })
	<-h.stopped
}

// DisconnectUser closes every active connection for a user. It is used when a
// login is revoked by logout, password change, or an administrator.
func (h *Hub) DisconnectUser(userID int64) {
	h.mu.RLock()
	clients := make([]*Client, 0, len(h.conns[userID]))
	for client := range h.conns[userID] {
		clients = append(clients, client)
	}
	h.mu.RUnlock()
	for _, client := range clients {
		client.Close()
	}
}
