// Package parenttest is a small stand-in for muxplane's side of the
// connection in internal/parent.
package parenttest

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"

	"github.com/moutansos/op/internal/parent"
)

// Muxplane accepts connections from op.
type Muxplane struct {
	*httptest.Server
	t testing.TB
	// handler answers requests op sends.
	handler http.Handler

	mu         sync.Mutex
	credential string
	attempts   map[parent.Channel]int
	refuse     map[parent.Channel]int
	peers      map[parent.Channel]*peer
	headers    http.Header
}

type peer struct {
	conn    *websocket.Conn
	session *yamux.Session
	client  *http.Client
}

// New starts a muxplane that accepts credential. handler may be nil.
func New(t testing.TB, credential string, handler http.Handler) *Muxplane {
	t.Helper()
	if handler == nil {
		handler = http.NotFoundHandler()
	}
	m := &Muxplane{
		t: t, handler: handler, credential: credential,
		attempts: map[parent.Channel]int{}, refuse: map[parent.Channel]int{}, peers: map[parent.Channel]*peer{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+parent.ConnectPath, m.accept)
	m.Server = httptest.NewServer(mux)
	t.Cleanup(func() {
		m.Drop()
		m.Server.Close()
	})
	return m
}

func (m *Muxplane) accept(w http.ResponseWriter, r *http.Request) {
	name := parent.Channel(r.Header.Get(parent.ChannelHeader))
	m.mu.Lock()
	m.attempts[name]++
	allowed := r.Header.Get("Authorization") == "Bearer "+m.credential
	refuse := m.refuse[name]
	m.headers = r.Header.Clone()
	m.mu.Unlock()
	if !allowed {
		http.Error(w, "unknown credential", http.StatusUnauthorized)
		return
	}
	if refuse != 0 {
		http.Error(w, "refused", refuse)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{parent.Subprotocol}})
	if err != nil {
		return
	}
	config := yamux.DefaultConfig()
	config.LogOutput = io.Discard
	session, err := yamux.Server(websocket.NetConn(context.Background(), conn, websocket.MessageBinary), config)
	if err != nil {
		return
	}
	transport := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return session.Open() }}
	m.mu.Lock()
	m.peers[name] = &peer{conn: conn, session: session, client: &http.Client{Transport: transport}}
	m.mu.Unlock()
	_ = http.Serve(session, m.handler)
}

// SetCredential changes which credential is accepted from now on.
func (m *Muxplane) SetCredential(credential string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.credential = credential
}

// Refuse answers connections on a channel with an HTTP status; 0 accepts them.
func (m *Muxplane) Refuse(name parent.Channel, status int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.refuse[name] = status
}

// Attempts counts connection attempts on a channel.
func (m *Muxplane) Attempts(name parent.Channel) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.attempts[name]
}

// Headers returns the most recent connection request's headers.
func (m *Muxplane) Headers() http.Header {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.headers
}

// Client sends requests to op over a channel, waiting for it to connect.
func (m *Muxplane) Client(name parent.Channel) *http.Client {
	m.t.Helper()
	var client *http.Client
	Eventually(m.t, "op to connect "+string(name), func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		peer := m.peers[name]
		if peer == nil || peer.session.IsClosed() {
			return false
		}
		client = peer.client
		return true
	})
	return client
}

// CloseWith ends a channel with a WebSocket close code.
func (m *Muxplane) CloseWith(name parent.Channel, code websocket.StatusCode) {
	m.mu.Lock()
	peer := m.peers[name]
	delete(m.peers, name)
	m.mu.Unlock()
	if peer != nil {
		_ = peer.conn.Close(code, "")
	}
}

// Drop cuts every connection without a closing handshake.
func (m *Muxplane) Drop() {
	m.mu.Lock()
	peers := m.peers
	m.peers = map[parent.Channel]*peer{}
	m.mu.Unlock()
	for _, peer := range peers {
		_ = peer.conn.CloseNow()
		_ = peer.session.Close()
	}
}

// Eventually waits up to five seconds for done.
func Eventually(t testing.TB, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
