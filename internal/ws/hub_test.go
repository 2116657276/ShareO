package ws

import (
	"math/rand"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestHubRegisterAndUnregister(t *testing.T) {
	hub := NewHub()
	t.Cleanup(hub.Stop)
	client := &Client{hub: hub, userID: 42, send: make(chan []byte, 1)}
	hub.Register(client)
	eventually(t, func() bool { return hub.IsOnline(42) })
	hub.Unregister(client)
	if hub.IsOnline(42) {
		t.Fatal("user should be offline after the last connection unregisters")
	}
}

func TestHubKeepsUserOnlineUntilLastConnectionCloses(t *testing.T) {
	hub := NewHub()
	t.Cleanup(hub.Stop)
	a := &Client{hub: hub, userID: 7, send: make(chan []byte, 1)}
	b := &Client{hub: hub, userID: 7, send: make(chan []byte, 1)}
	hub.Register(a)
	hub.Register(b)
	eventually(t, func() bool {
		hub.mu.RLock()
		defer hub.mu.RUnlock()
		return len(hub.conns[7]) == 2
	})
	hub.Unregister(a)
	if !hub.IsOnline(7) {
		t.Fatal("second connection should keep user online")
	}
	hub.Unregister(b)
	if hub.IsOnline(7) {
		t.Fatal("user should be offline after both connections close")
	}
}

func TestHubDropsSlowConnection(t *testing.T) {
	hub := NewHub()
	t.Cleanup(hub.Stop)
	client := &Client{hub: hub, userID: 9, send: make(chan []byte, 1)}
	client.send <- []byte("already full")
	hub.Register(client)
	eventually(t, func() bool { return hub.IsOnline(9) })
	hub.SendToUsers([]int64{9}, map[string]string{"type": "probe"})
	eventually(t, func() bool { return !hub.IsOnline(9) })
}

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("condition did not become true")
}

func TestHubConcurrentLifecycleNoGoroutineLeak(t *testing.T) {
	const connections = 100
	baseline := runtime.NumGoroutine()
	hub := NewHub()
	t.Cleanup(hub.Stop)
	var closed atomic.Int32
	ready := make(chan struct{}, connections)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		NewClient(hub, conn, 1, func() time.Time { return time.Now().Add(time.Hour) }, nil, func(int64) { closed.Add(1) }).Start()
		ready <- struct{}{}
	}))
	t.Cleanup(server.Close)
	url := "ws" + strings.TrimPrefix(server.URL, "http")
	type dialResult struct {
		conn *websocket.Conn
		err  error
	}
	dials := make(chan dialResult, connections)
	for i := 0; i < connections; i++ {
		go func() {
			conn, response, err := websocket.DefaultDialer.Dial(url, nil)
			if err != nil && response != nil {
				_ = response.Body.Close()
			}
			dials <- dialResult{conn, err}
		}()
	}
	var clients []*websocket.Conn
	for i := 0; i < connections; i++ {
		result := <-dials
		if result.err != nil {
			t.Errorf("dial: %v", result.err)
			continue
		}
		clients = append(clients, result.conn)
		t.Cleanup(func() { _ = result.conn.Close() })
	}
	if len(clients) != connections {
		t.FailNow()
	}
	for i := 0; i < connections; i++ {
		select {
		case <-ready:
		case <-time.After(time.Second):
			t.Fatal("WS registration timed out")
		}
	}
	hub.SendToUsers([]int64{1}, "probe")
	for _, c := range clients {
		_ = c.SetReadDeadline(time.Now().Add(time.Second))
		_, payload, err := c.ReadMessage()
		if err != nil || string(payload) != `"probe"` {
			t.Fatalf("broadcast = %q, err=%v", payload, err)
		}
	}
	started := time.Now()
	for _, index := range rand.New(rand.NewSource(20261130)).Perm(connections)[:connections/2] {
		c := clients[index]
		if err := c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		_ = c.Close()
	}
	eventually(t, func() bool { return closed.Load() == connections/2 })
	stopped := make(chan struct{})
	go func() {
		hub.Stop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(time.Until(started.Add(time.Second))):
		t.Fatal("Hub did not finish before the 1s deadline")
	}
	for _, c := range clients {
		_ = c.Close()
	}
	server.Close()
	if hub.IsOnline(1) || closed.Load() != connections {
		t.Fatalf("hub state: online=%t closed=%d", hub.IsOnline(1), closed.Load())
	}
	for {
		count := runtime.NumGoroutine()
		stacks := make([]byte, 512<<10)
		n := runtime.Stack(stacks, true)
		wsStack := strings.Contains(string(stacks[:n]), "internal/ws.(*Client).readPump") ||
			strings.Contains(string(stacks[:n]), "internal/ws.(*Client).writePump") ||
			strings.Contains(string(stacks[:n]), "internal/ws.(*Hub).run(")
		if count == baseline && !wsStack {
			t.Logf("connections=%d baseline=%d final=%d delta=0 elapsed=%s", connections, baseline, count, time.Since(started))
			break
		}
		if time.Since(started) >= time.Second {
			t.Fatalf("goroutines before=%d after=%d, active WS stack=%t", baseline, count, wsStack)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestHubOnlineEpochTransitions(t *testing.T) {
	hub := NewHub()
	defer hub.Stop()

	e0 := hub.OnlineEpoch()
	c1 := &Client{hub: hub, userID: 42, send: make(chan []byte, 1), done: make(chan struct{})}
	c2 := &Client{hub: hub, userID: 42, send: make(chan []byte, 1), done: make(chan struct{})}

	hub.Register(c1)
	e1 := hub.OnlineEpoch()
	if e1 != e0+1 {
		t.Fatalf("after first connect: epoch=%d, want %d", e1, e0+1)
	}

	// Second connection for same user must not bump OnlineEpoch.
	hub.Register(c2)
	if got := hub.OnlineEpoch(); got != e1 {
		t.Fatalf("after second connect for same user: epoch=%d, want %d", got, e1)
	}

	// Removing one of two connections must not bump OnlineEpoch.
	hub.Unregister(c1)
	if got := hub.OnlineEpoch(); got != e1 {
		t.Fatalf("after first disconnect (still online): epoch=%d, want %d", got, e1)
	}

	// Removing last connection transitions user offline and bumps OnlineEpoch.
	hub.Unregister(c2)
	if got := hub.OnlineEpoch(); got != e1+1 {
		t.Fatalf("after last disconnect: epoch=%d, want %d", got, e1+1)
	}
}

func TestWebSocketSessionExpiresDespitePongs(t *testing.T) {
	hub := NewHub()
	defer hub.Stop()
	expiry := make(chan time.Time, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		end := time.Now().Add(600 * time.Millisecond)
		// First login window ends early. Simulate one HTTP renewal, then expiry.
		first := true
		NewClient(hub, conn, 1, func() time.Time {
			if first {
				first = false
				return end.Add(-400 * time.Millisecond)
			}
			return end
		}, nil, nil).Start()
		expiry <- end
	}))
	defer server.Close()
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	end := <-expiry
	hub.SendToUsers([]int64{1}, map[string]string{"type": "before"})
	c.SetReadDeadline(end.Add(time.Second))
	if _, _, err := c.ReadMessage(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := c.WriteControl(websocket.PongMessage, nil, end); err != nil {
			t.Fatal(err)
		}
		time.Sleep(60 * time.Millisecond)
	}
	hub.SendToUsers([]int64{1}, map[string]string{"type": "after-renewal"})
	if _, _, err := c.ReadMessage(); err != nil {
		t.Fatalf("renewed socket closed: %v", err)
	}
	if _, _, err := c.ReadMessage(); err == nil || time.Now().Before(end) || time.Since(end) > 700*time.Millisecond {
		t.Fatalf("expected expiry at %v, got %v at %v", end, err, time.Now())
	}
	eventually(t, func() bool { return !hub.IsOnline(1) })
}
