package hub

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
)

// Event is a realtime message broadcast to clients.
type Event struct {
	Type      string          `json:"type"`
	SessionID string          `json:"session_id,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

func NewEvent(typ, sessionID string, data any) Event {
	var raw json.RawMessage
	if data != nil {
		raw, _ = json.Marshal(data)
	}
	return Event{Type: typ, SessionID: sessionID, Data: raw}
}

// Hub tracks websocket clients and live pi extension connections.
type Hub struct {
	mu      sync.Mutex
	clients map[*Client]struct{}
	exts    map[string]*extConn // by session id
	// extPending correlates RequestExt calls with the extension's reply,
	// keyed by sessionID + "\x00" + reqID.
	extPending map[string]chan json.RawMessage

	// onMsg handles client→server frames the hub itself has no use for
	// (protocol-v2 presence). onClosed lets those features notice a goodbye.
	onMsg    ClientHandler
	onClosed func(*Client)
}

// ClientHandler inspects a client→server text frame. Returning false leaves
// it unhandled (it is dropped, as it was before protocol v2).
type ClientHandler func(c *Client, raw []byte) bool

// Client is one connected browser/API websocket.
type Client struct {
	// ID identifies this connection for the lifetime of the daemon; presence
	// uses it as the default actor id.
	ID   string
	conn *websocket.Conn
	send chan []byte
}

type extConn struct {
	conn *websocket.Conn
	mu   sync.Mutex
}

func New() *Hub {
	return &Hub{clients: map[*Client]struct{}{}, exts: map[string]*extConn{}, extPending: map[string]chan json.RawMessage{}}
}

// SetClientHandler installs the client→server frame handler used by protocol
// v2 (presence). Only one handler exists — the hub is deliberately dumb and
// the feature package owns the semantics.
func (h *Hub) SetClientHandler(on ClientHandler, onClosed func(*Client)) {
	h.mu.Lock()
	h.onMsg, h.onClosed = on, onClosed
	h.mu.Unlock()
}

var clientSeq atomic.Uint64

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// AddClient upgrades and registers a browser/API websocket.
func (h *Hub) AddClient(w http.ResponseWriter, r *http.Request) {
	c, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Println("ws upgrade:", err)
		return
	}
	cl := &Client{ID: fmt.Sprintf("c%d", clientSeq.Add(1)), conn: c, send: make(chan []byte, 256)}
	h.mu.Lock()
	h.clients[cl] = struct{}{}
	h.mu.Unlock()
	go h.writePump(cl)
	go h.readPump(cl)
}

func (h *Hub) readPump(cl *Client) {
	defer func() {
		h.mu.Lock()
		delete(h.clients, cl)
		onClosed := h.onClosed
		h.mu.Unlock()
		cl.conn.Close()
		close(cl.send)
		if onClosed != nil {
			onClosed(cl)
		}
	}()
	cl.conn.SetReadLimit(1 << 20)
	cl.conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	cl.conn.SetPongHandler(func(string) error {
		return cl.conn.SetReadDeadline(time.Now().Add(90 * time.Second))
	})
	// OkHttp clients keepalive with control pings; answer them AND count them
	// as activity, or the 90s read deadline would drop the app socket.
	cl.conn.SetPingHandler(func(appData string) error {
		_ = cl.conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		return cl.conn.WriteControl(websocket.PongMessage, []byte(appData), time.Now().Add(5*time.Second))
	})
	h.mu.Lock()
	onMsg := h.onMsg
	h.mu.Unlock()
	for {
		_, raw, err := cl.conn.ReadMessage()
		if err != nil {
			return
		}
		// any client frame (incl. our ping's pong reply from the webui) is activity
		_ = cl.conn.SetReadDeadline(time.Now().Add(90 * time.Second))
		if onMsg != nil {
			_ = onMsg(cl, raw) // unknown frames stay as unhandled as they used to be
		}
	}
}

func (h *Hub) writePump(cl *Client) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case msg, ok := <-cl.send:
			if !ok {
				cl.conn.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second))
				return
			}
			if err := cl.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				return
			}
		case <-ticker.C:
			// Data frame, not a websocket control Ping: nginx's proxy_read_timeout
			// (~60s) and Cloudflare's idle timeout (~100s) do NOT count control
			// frames as activity, so an idle-but-pinged socket was reset every
			// minute (webui reconnect loops, "connection resets"). A text frame
			// keeps the whole chain alive; clients ignore unknown types.
			if err := cl.conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"ping"}`)); err != nil {
				return
			}
		}
	}
}

// Broadcast sends an event to all connected clients.
func (h *Hub) Broadcast(ev Event) {
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	h.broadcast(b)
}

// BroadcastRaw sends a pre-marshalled JSON object to all clients.
func (h *Hub) BroadcastRaw(b []byte) {
	h.broadcast(b)
}

// broadcast is the hub's only delivery policy, and it has one rule: a frame is
// never dropped on the floor.
//
// The queue-full case used to be `default:` — skip this client, carry on — which is
// a reasonable policy for presence cursors and an indefensible one for everything
// else. A dropped `session_ui` leaves an agent blocked on a question no window can
// show, and the window cannot tell: from its side nothing happened. A dropped
// transcript row leaves a pane that disagrees with the daemon for the rest of its
// life. Both were observed as a test flake under load, which is the same bug with a
// nicer name.
//
// So a client that cannot be written to is disconnected rather than ignored. Its
// side reconnects and re-hydrates from the daemon's records, which are the only
// complete picture in the system: one brief reconnect costs a few requests, one
// dropped frame costs a session that looks hung and a bug nobody can reproduce.
func (h *Hub) broadcast(b []byte) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for cl := range h.clients {
		select {
		case cl.send <- append([]byte(nil), b...):
		default:
			// Closing the connection also ends the hub's read pump for this client,
			// so the other side sees a socket that died — which is the one signal its
			// reconnect ladder is waiting for.
			delete(h.clients, cl)
			_ = cl.conn.Close()
			log.Printf("hub: disconnected slow client %s; it will reconnect and re-hydrate", cl.ID)
		}
	}
}

func (h *Hub) ClientCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.clients)
}

// --- extension connections (pi processes attached to the daemon) ---

// AttachExt registers the extension websocket for a session.
func (h *Hub) AttachExt(sessionID string, conn *websocket.Conn) {
	h.mu.Lock()
	old := h.exts[sessionID]
	h.exts[sessionID] = &extConn{conn: conn}
	h.mu.Unlock()
	if old != nil {
		old.conn.Close()
	}
}

func (h *Hub) DetachExt(sessionID string, conn *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if e, ok := h.exts[sessionID]; ok && e.conn == conn {
		delete(h.exts, sessionID)
	}
}

// HasExt reports whether a live extension connection exists for the session.
func (h *Hub) HasExt(sessionID string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	_, ok := h.exts[sessionID]
	return ok
}

// SendToExt delivers a JSON command to the pi extension for a session.
func (h *Hub) SendToExt(sessionID string, v any) error {
	h.mu.Lock()
	e := h.exts[sessionID]
	h.mu.Unlock()
	if e == nil {
		return ErrNoExtension
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.conn.WriteJSON(v)
}

var ErrNoExtension = errors.New("no extension connection for session")

// RequestExt sends a JSON request to the session's pi extension (the payload
// must carry "req_id") and waits for the extension to answer with a matching
// message routed here via DeliverExt.
func (h *Hub) RequestExt(sessionID, reqID string, v any, timeout time.Duration) (json.RawMessage, error) {
	key := sessionID + "\x00" + reqID
	ch := make(chan json.RawMessage, 1)
	h.mu.Lock()
	e := h.exts[sessionID]
	h.extPending[key] = ch
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		delete(h.extPending, key)
		h.mu.Unlock()
	}()
	if e == nil {
		return nil, ErrNoExtension
	}
	e.mu.Lock()
	err := e.conn.WriteJSON(v)
	e.mu.Unlock()
	if err != nil {
		return nil, err
	}
	select {
	case payload := <-ch:
		return payload, nil
	case <-time.After(timeout):
		return nil, fmt.Errorf("extension request %v timed out", reqID)
	}
}

// DeliverExt hands an extension reply to its waiting RequestExt caller.
func (h *Hub) DeliverExt(sessionID, reqID string, payload json.RawMessage) {
	h.mu.Lock()
	ch := h.extPending[sessionID+"\x00"+reqID]
	h.mu.Unlock()
	if ch != nil {
		select {
		case ch <- payload:
		default:
		}
	}
}
