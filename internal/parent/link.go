// Package parent keeps op's outgoing connection to muxplane. Each connection
// is a WebSocket carrying yamux streams, and each stream is an HTTP/1.1
// connection that either side may open. docs/muxplane-connection.md describes
// the protocol.
package parent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

const (
	ConnectPath = "/api/op/connect"
	NotifyPath  = "/api/op/notify"
	Subprotocol = "op.yamux.v1"

	InstanceHeader = "X-Op-Instance-Id"
	ChannelHeader  = "X-Op-Channel"
	// CallerMachineHeader and CallerSessionHeader name who a request from the
	// parent is for. They mean nothing on any other listener.
	CallerMachineHeader = "X-Op-Caller-Machine"
	CallerSessionHeader = "X-Op-Caller-Session"

	// CloseRevoked and CloseReplaced are WebSocket close codes the parent
	// uses to end a live connection.
	CloseRevoked  websocket.StatusCode = 4401
	CloseReplaced websocket.StatusCode = 4409
)

// Channel separates interactive traffic from bulk copies.
type Channel string

const (
	Interactive Channel = "interactive"
	Bulk        Channel = "bulk"
)

// State is the connection state shown to users.
type State string

const (
	StateDisabled     State = ""
	StateConnecting   State = "connecting"
	StateConnected    State = "connected"
	StateReconnecting State = "reconnecting"
	// StateError needs someone to act. op still retries, slowly.
	StateError State = "error"
)

// Status describes the connection. State and Detail are the interactive
// channel's; losing only the bulk channel leaves the machine connected.
type Status struct {
	State          State      `json:"state"`
	Detail         string     `json:"detail,omitempty"`
	URL            string     `json:"url,omitempty"`
	ConnectedSince *time.Time `json:"connectedSince,omitempty"`
	Bulk           State      `json:"bulk,omitempty"`
	BulkDetail     string     `json:"bulkDetail,omitempty"`
}

// ErrNotConnected reports that there is no connection to send a request on.
var ErrNotConnected = errors.New("not connected to muxplane")

var (
	errRejected          = errors.New("muxplane rejected this machine's credential; replace it with op parent set-credential")
	errReplaced          = errors.New("another op connected with this machine's credential")
	errCredentialChanged = errors.New("credential changed")
)

// credentialError is a local problem with the credential file.
type credentialError struct{ err error }

func (e *credentialError) Error() string { return e.err.Error() }
func (e *credentialError) Unwrap() error { return e.err }

// shutdownGrace must leave runServer time to stop within its own limit.
const shutdownGrace = 3 * time.Second

type timing struct {
	minBackoff, maxBackoff time.Duration
	rejectedRetry          time.Duration
	replacedRetry          time.Duration
	credentialPoll         time.Duration
	keepAlive              time.Duration
	// writeTimeout is how long a write or a keepalive reply may take. A full
	// link delays both, so the bulk channel allows more.
	writeTimeout, bulkWriteTimeout time.Duration
	stable                         time.Duration
}

var defaultTiming = timing{
	minBackoff:       time.Second,
	maxBackoff:       time.Minute,
	rejectedRetry:    5 * time.Minute,
	replacedRetry:    time.Minute,
	credentialPoll:   2 * time.Second,
	keepAlive:        15 * time.Second,
	writeTimeout:     10 * time.Second,
	bulkWriteTimeout: time.Minute,
	stable:           30 * time.Second,
}

// Options configures a Link.
type Options struct {
	// URL is muxplane's base URL.
	URL            string
	CredentialFile string
	InstanceID     string
	Version        string
	Logger         *slog.Logger
}

// Link owns both connections to the parent and reconnects them.
type Link struct {
	options     Options
	target      string
	timing      timing
	interactive *channel
	bulk        *channel
}

// New validates options without connecting.
func New(options Options) (*Link, error) {
	target, err := connectURL(options.URL)
	if err != nil {
		return nil, err
	}
	if options.CredentialFile == "" || options.InstanceID == "" {
		return nil, errors.New("parent: credential file and instance ID are required")
	}
	if options.Logger == nil {
		options.Logger = slog.New(slog.DiscardHandler)
	}
	link := &Link{options: options, target: target, timing: defaultTiming}
	link.interactive = newChannel(link, Interactive)
	link.bulk = newChannel(link, Bulk)
	return link, nil
}

// Run keeps both channels connected until ctx ends. newServer returns the
// server for requests the parent sends on a channel.
func (l *Link) Run(ctx context.Context, newServer func(Channel) *http.Server) {
	var wait sync.WaitGroup
	for _, c := range []*channel{l.interactive, l.bulk} {
		wait.Add(1)
		go func() { defer wait.Done(); c.run(ctx, newServer) }()
	}
	wait.Wait()
}

// Status is safe to call at any time, including on a nil Link.
func (l *Link) Status() Status {
	if l == nil {
		return Status{}
	}
	status := Status{URL: l.options.URL}
	status.State, status.Detail, status.ConnectedSince = l.interactive.status()
	status.Bulk, status.BulkDetail, _ = l.bulk.status()
	return status
}

// Transport sends requests to the parent over a channel. The host in the
// request URL is ignored. Requests fail with ErrNotConnected while it is down.
func (l *Link) Transport(name Channel) http.RoundTripper {
	if name == Bulk {
		return l.bulk
	}
	return l.interactive
}

type channel struct {
	link *Link
	name Channel

	mu        sync.Mutex
	state     State
	detail    string
	since     time.Time
	transport *http.Transport
	// up is closed while the channel is connected and replaced when it drops.
	up chan struct{}
}

func newChannel(link *Link, name Channel) *channel {
	return &channel{link: link, name: name, state: StateConnecting, up: make(chan struct{})}
}

func (c *channel) status() (State, string, *time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != StateConnected {
		return c.state, c.detail, nil
	}
	since := c.since
	return c.state, "", &since
}

func (c *channel) RoundTrip(request *http.Request) (*http.Response, error) {
	c.mu.Lock()
	transport := c.transport
	c.mu.Unlock()
	if transport == nil {
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return nil, ErrNotConnected
	}
	request = request.Clone(request.Context())
	request.URL.Scheme, request.URL.Host = "http", "muxplane"
	return transport.RoundTrip(request)
}

func (c *channel) connected(transport *http.Transport) {
	c.mu.Lock()
	c.state, c.detail, c.since, c.transport = StateConnected, "", time.Now(), transport
	close(c.up)
	c.mu.Unlock()
	c.link.options.Logger.Info("connected to muxplane", "channel", c.name, "url", c.link.options.URL)
}

func (c *channel) disconnected() {
	c.mu.Lock()
	c.state, c.detail = StateReconnecting, ""
	c.transport, c.up = nil, make(chan struct{})
	c.mu.Unlock()
}

// fail records why the channel is down and logs it when the reason is new.
func (c *channel) fail(state State, err error) {
	c.mu.Lock()
	changed := c.state != state || c.detail != err.Error()
	c.state, c.detail = state, err.Error()
	c.mu.Unlock()
	if changed {
		c.link.options.Logger.Warn("muxplane connection is down", "channel", c.name, "err", err)
	}
}

// waitFor blocks until other is connected.
func (c *channel) waitFor(ctx context.Context, other *channel) bool {
	other.mu.Lock()
	up := other.up
	other.mu.Unlock()
	select {
	case <-ctx.Done():
		return false
	case <-up:
		return true
	}
}

func (c *channel) run(ctx context.Context, newServer func(Channel) *http.Server) {
	times := c.link.timing
	backoff := times.minBackoff
	for ctx.Err() == nil {
		// The bulk channel would only repeat the interactive one's failures.
		if c.name == Bulk && !c.waitFor(ctx, c.link.interactive) {
			return
		}
		credential, err := ReadCredential(c.link.options.CredentialFile)
		started := time.Now()
		if err != nil {
			err = &credentialError{err}
		} else {
			err = c.connect(ctx, credential, newServer(c.name))
		}
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > times.stable {
			backoff = times.minBackoff
		}
		var local *credentialError
		switch {
		case errors.Is(err, errCredentialChanged):
			backoff = times.minBackoff
			continue
		case errors.Is(err, errRejected), errors.As(err, &local):
			c.fail(StateError, err)
			c.pause(ctx, times.rejectedRetry, credential)
			continue
		case errors.Is(err, errReplaced):
			c.fail(StateError, err)
			c.pause(ctx, times.replacedRetry, credential)
			continue
		case errors.Is(err, errPublicHTTP):
			c.fail(StateError, errPublicHTTP)
		default:
			c.fail(StateReconnecting, err)
		}
		// Jitter keeps a fleet from returning at once when muxplane restarts.
		c.pause(ctx, backoff/2+rand.N(backoff/2+1), credential)
		backoff = min(backoff*2, times.maxBackoff)
	}
}

// pause waits for duration, or less if the credential file stops matching
// credential.
func (c *channel) pause(ctx context.Context, duration time.Duration, credential string) {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	poll := time.NewTicker(c.link.timing.credentialPoll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			return
		case <-poll.C:
			if c.credentialChanged(credential) {
				return
			}
		}
	}
}

// credentialChanged ignores an unreadable file, so a bad edit does not drop a
// working connection.
func (c *channel) credentialChanged(credential string) bool {
	current, err := ReadCredential(c.link.options.CredentialFile)
	return err == nil && current != credential
}

// connect holds one connection open and returns why it ended.
func (c *channel) connect(ctx context.Context, credential string, server *http.Server) error {
	conn, err := c.dial(ctx, credential)
	if err != nil {
		return err
	}
	socketCtx, abort := context.WithCancel(context.Background())
	defer abort()
	stream := &socket{Conn: websocket.NetConn(socketCtx, conn, websocket.MessageBinary), conn: conn, abort: abort, readEnded: make(chan struct{})}
	config := yamux.DefaultConfig()
	config.LogOutput = io.Discard
	config.KeepAliveInterval = c.link.timing.keepAlive
	config.ConnectionWriteTimeout = c.link.timing.writeTimeout
	if c.name == Bulk {
		config.ConnectionWriteTimeout = c.link.timing.bulkWriteTimeout
	}
	session, err := yamux.Client(stream, config)
	if err != nil {
		_ = conn.CloseNow()
		return err
	}

	listener := newStreamListener(session, c.name == Bulk)
	served := make(chan struct{})
	go func() { defer close(served); _ = server.Serve(listener) }()
	transport := &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			conn, err := session.Open()
			if err != nil {
				return nil, err
			}
			return &closingStream{conn}, nil
		},
		DisableCompression:  true,
		MaxIdleConnsPerHost: 8,
		IdleConnTimeout:     30 * time.Second,
	}
	c.connected(transport)
	defer func() {
		c.disconnected()
		// Closing a stream can wait out the write timeout while the session is
		// open, so end the session first.
		_ = session.Close()
		transport.CloseIdleConnections()
		_ = server.Close()
		<-served
	}()

	poll := time.NewTicker(c.link.timing.credentialPoll)
	defer poll.Stop()
	for {
		select {
		case <-ctx.Done():
			// Let requests in progress finish, then tell the parent this was
			// deliberate. Shutdown can outlast its context on a stalled
			// connection.
			shutdown, cancel := context.WithTimeout(context.Background(), shutdownGrace)
			defer cancel()
			finished := make(chan struct{})
			go func() { defer close(finished); _ = server.Shutdown(shutdown) }()
			select {
			case <-finished:
			case <-shutdown.Done():
			}
			stream.sayGoodbye()
			return ctx.Err()
		case <-session.CloseChan():
		case <-served:
			// Accepting a stream timed out. The session may recover, but that
			// stream's request would never be answered.
		case <-poll.C:
			if c.credentialChanged(credential) {
				return errCredentialChanged
			}
			continue
		}
		// Close waits for the reader, which may still be recording why the
		// connection ended.
		_ = session.Close()
		return stream.reason()
	}
}

func (c *channel) dial(ctx context.Context, credential string) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	header := http.Header{}
	header.Set("Authorization", "Bearer "+credential)
	header.Set(InstanceHeader, c.link.options.InstanceID)
	header.Set(ChannelHeader, string(c.name))
	header.Set("User-Agent", "op/"+c.link.options.Version)
	conn, response, err := websocket.Dial(ctx, c.link.target, &websocket.DialOptions{
		HTTPClient:   dialClient(c.link.target),
		HTTPHeader:   header,
		Subprotocols: []string{Subprotocol},
	})
	if err != nil {
		if response != nil {
			if response.StatusCode == http.StatusUnauthorized || response.StatusCode == http.StatusForbidden {
				return nil, fmt.Errorf("%w (HTTP %d)", errRejected, response.StatusCode)
			}
			if response.StatusCode != http.StatusSwitchingProtocols {
				return nil, fmt.Errorf("muxplane answered HTTP %d at %s", response.StatusCode, ConnectPath)
			}
		}
		return nil, err
	}
	if conn.Subprotocol() != Subprotocol {
		_ = conn.CloseNow()
		return nil, fmt.Errorf("muxplane does not support the %s protocol", Subprotocol)
	}
	return conn, nil
}

// socket is the byte stream under yamux. It keeps the error that ended it,
// which yamux does not expose, and closes without waiting for a dead peer.
type socket struct {
	net.Conn
	conn  *websocket.Conn
	abort context.CancelFunc

	mu          sync.Mutex
	err         error
	writeFailed bool
	// readEnded closes once a read fails.
	readEnded chan struct{}
}

func (s *socket) Write(p []byte) (int, error) {
	n, err := s.Conn.Write(p)
	if err != nil {
		s.mu.Lock()
		s.writeFailed = true
		s.mu.Unlock()
	}
	return n, err
}

func (s *socket) Read(p []byte) (int, error) {
	n, err := s.Conn.Read(p)
	if err != nil {
		s.mu.Lock()
		if s.err == nil {
			s.err = err
			close(s.readEnded)
		}
		s.mu.Unlock()
	}
	return n, err
}

func (s *socket) Close() error {
	s.mu.Lock()
	writeFailed := s.writeFailed
	s.mu.Unlock()
	if writeFailed {
		// The parent's close code may have arrived but not been read yet.
		select {
		case <-s.readEnded:
		case <-time.After(500 * time.Millisecond):
		}
	}
	return s.conn.CloseNow()
}

// sayGoodbye gives a peer that may be gone one second to answer.
func (s *socket) sayGoodbye() {
	timer := time.AfterFunc(time.Second, s.abort)
	defer timer.Stop()
	_ = s.conn.Close(websocket.StatusGoingAway, "op is stopping")
}

func (s *socket) reason() error {
	s.mu.Lock()
	err := s.err
	s.mu.Unlock()
	switch websocket.CloseStatus(err) {
	case CloseRevoked:
		return errRejected
	case CloseReplaced:
		return errReplaced
	}
	if err == nil || errors.Is(err, io.EOF) {
		return errors.New("muxplane closed the connection")
	}
	if errors.Is(err, net.ErrClosed) || errors.Is(err, context.Canceled) {
		return errors.New("muxplane stopped responding")
	}
	return fmt.Errorf("connection lost: %w", err)
}

// streamListener accepts a session's streams. Closing it leaves the session
// open so an HTTP server can finish its requests.
type streamListener struct {
	session *yamux.Session
	bulk    bool
	ctx     context.Context
	cancel  context.CancelFunc
}

func newStreamListener(session *yamux.Session, bulk bool) *streamListener {
	ctx, cancel := context.WithCancel(context.Background())
	return &streamListener{session: session, bulk: bulk, ctx: ctx, cancel: cancel}
}

func (l *streamListener) Accept() (net.Conn, error) {
	accepted, err := l.session.AcceptStreamWithContext(l.ctx)
	if err != nil {
		return nil, err
	}
	if l.bulk {
		return &bulkStream{&closingStream{accepted}}, nil
	}
	return &closingStream{accepted}, nil
}

// closingStream ends a waiting Read when closed, as a TCP connection does. yamux
// alone leaves it waiting up to five minutes for the peer to close too.
type closingStream struct{ net.Conn }

func (s *closingStream) Close() error {
	_ = s.Conn.SetReadDeadline(time.Unix(1, 0))
	return s.Conn.Close()
}

// bulkStream fails a write that makes no progress. Bulk responses have no
// overall time limit, so an abandoned one would otherwise hold its handler.
type bulkStream struct{ net.Conn }

const bulkStall = 2 * time.Minute

func (s *bulkStream) Write(p []byte) (int, error) {
	written := 0
	for written < len(p) {
		_ = s.Conn.SetWriteDeadline(time.Now().Add(bulkStall))
		n, err := s.Conn.Write(p[written:min(len(p), written+64<<10)])
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func (l *streamListener) Close() error   { l.cancel(); return nil }
func (l *streamListener) Addr() net.Addr { return l.session.Addr() }
