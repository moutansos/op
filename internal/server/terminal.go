package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/herdr"
	"github.com/moutansos/op/internal/parent"
)

// Terminal shows one pane of a multiplexer.
type Terminal interface {
	io.ReadWriteCloser
	Resize(cols, rows int) error
	// Wait returns once the terminal has ended, with why, or an error if it
	// failed.
	Wait() (reason string, err error)
}

const (
	maxTerminals         = 16
	maxTerminalMessage   = 64 << 10
	terminalSetupTimeout = 12 * time.Second
	terminalPingInterval = 25 * time.Second
	terminalPingTimeout  = 10 * time.Second
	// terminalCloseTimeout is how long a client may take to acknowledge that
	// its terminal closed.
	terminalCloseTimeout = time.Second

	closeInvalidRequest   websocket.StatusCode = 4002
	closeTooManyTerminals websocket.StatusCode = 4003
	closeInvalidPane      websocket.StatusCode = 4004
)

// terminalHelloTimeout is how long a client may take to name a pane.
var terminalHelloTimeout = 10 * time.Second

type terminalSize struct {
	Cols int `json:"cols"`
	Rows int `json:"rows"`
}

func (s terminalSize) valid() bool {
	return s.Cols >= 2 && s.Cols <= 600 && s.Rows >= 1 && s.Rows <= 300
}

type terminalEnd struct {
	code   websocket.StatusCode
	reason string
	// err is why the terminal failed, for the log.
	err error
}

// terminalSet tracks open terminals. http.Server forgets a connection once it
// becomes a WebSocket, so stopping the server does not end them.
type terminalSet struct {
	ctx  context.Context
	stop context.CancelFunc

	mu   sync.Mutex
	open int
	wait sync.WaitGroup
}

func newTerminalSet() *terminalSet {
	ctx, cancel := context.WithCancel(context.Background())
	return &terminalSet{ctx: ctx, stop: cancel}
}

// add reserves a place for a terminal, or says why there is none.
func (s *terminalSet) add() *terminalEnd {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return &terminalEnd{code: websocket.StatusGoingAway, reason: "op is stopping"}
	}
	if s.open >= maxTerminals {
		return &terminalEnd{code: closeTooManyTerminals, reason: "too many open terminals"}
	}
	s.open++
	s.wait.Add(1)
	return nil
}

func (s *terminalSet) remove() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open--
	s.wait.Done()
}

// close ends every terminal, and the first call waits briefly for clients to
// hear about it.
func (s *terminalSet) close() {
	s.mu.Lock()
	stopped := s.ctx.Err() != nil
	s.stop()
	s.mu.Unlock()
	if stopped {
		return
	}
	done := make(chan struct{})
	go func() { defer close(done); s.wait.Wait() }()
	select {
	case <-done:
	case <-time.After(2 * terminalCloseTimeout):
	}
}

func (h *Handler) terminal(w http.ResponseWriter, r *http.Request) {
	const op = "server.terminal"
	if r.Header.Get("Origin") != "" {
		writeError(w, domain.NewError(domain.ErrorCodeForbidden, op, "web pages cannot open terminals", nil))
		return
	}
	if h.options.AttachTerminal == nil {
		writeStatusError(w, http.StatusServiceUnavailable, domain.NewError(domain.ErrorCodeDependency, op, "terminals are not available", nil))
		return
	}
	hijacked := &hijackRecorder{ResponseWriter: w}
	conn, err := websocket.Accept(hijacked, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	conn.SetReadLimit(maxTerminalMessage)
	// Canceling this drops the connection, so it outlives the closing handshake.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ending := make(chan struct{})
	messages := readTerminalMessages(ctx, conn, ending)
	end := h.terminals.add()
	if end == nil {
		defer h.terminals.remove()
		end = h.runTerminal(ctx, conn, messages, r)
	}
	close(ending)
	// The library itself waits five seconds for each half of the handshake.
	timer := time.AfterFunc(terminalCloseTimeout, func() { _ = hijacked.conn.Close() })
	defer timer.Stop()
	_ = conn.Close(end.code, end.reason)
}

// hijackRecorder keeps the connection under a WebSocket, so it can be closed
// without the client's cooperation.
type hijackRecorder struct {
	http.ResponseWriter
	conn net.Conn
}

func (r *hijackRecorder) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, buffer, err := http.NewResponseController(r.ResponseWriter).Hijack()
	r.conn = conn
	return conn, buffer, err
}

type terminalMessage struct {
	kind websocket.MessageType
	data []byte
}

// readTerminalMessages reads until the connection ends, then closes the
// channel. After ending closes it discards messages.
func readTerminalMessages(ctx context.Context, conn *websocket.Conn, ending <-chan struct{}) <-chan terminalMessage {
	messages := make(chan terminalMessage)
	go func() {
		defer close(messages)
		for {
			kind, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			select {
			case messages <- terminalMessage{kind, data}:
			case <-ending:
			}
		}
	}()
	return messages
}

func (h *Handler) runTerminal(ctx context.Context, conn *websocket.Conn, messages <-chan terminalMessage, r *http.Request) (end *terminalEnd) {
	var hello struct {
		terminalSize
		PaneID string `json:"paneId"`
	}
	var first terminalMessage
	select {
	case first = <-messages:
	case <-time.After(terminalHelloTimeout):
	case <-h.terminals.ctx.Done():
		return &terminalEnd{code: websocket.StatusGoingAway, reason: "op is stopping"}
	}
	if first.kind != websocket.MessageText || json.Unmarshal(first.data, &hello) != nil || !hello.valid() {
		return &terminalEnd{code: closeInvalidRequest, reason: "expected a pane and a terminal size"}
	}
	// Rex can show a pane, but has no way to attach to one.
	if !strings.HasPrefix(hello.PaneID, "%") && !herdr.IsPaneID(hello.PaneID) {
		return &terminalEnd{code: closeInvalidPane, reason: "not a tmux or Herdr pane"}
	}

	pane := clip(hello.PaneID)
	setup, cancel := context.WithTimeout(h.terminals.ctx, terminalSetupTimeout)
	defer cancel()
	// Selecting also proves that the pane is in a session op manages.
	selected, err := h.service.SelectPane(setup, domain.SelectPaneRequest{PaneID: hello.PaneID})
	var terminal Terminal
	if err == nil {
		terminal, err = h.options.AttachTerminal(setup, hello.PaneID, selected.Window.ID, hello.Cols, hello.Rows)
	}
	if h.terminals.ctx.Err() != nil {
		if err == nil {
			_ = terminal.Close()
		}
		return &terminalEnd{code: websocket.StatusGoingAway, reason: "op is stopping"}
	}
	if errors.Is(err, herdr.ErrReplaced) {
		return &terminalEnd{code: websocket.StatusNormalClosure, reason: herdr.ErrReplaced.Error()}
	}
	if err != nil {
		switch domain.CodeOf(err) {
		case domain.ErrorCodeNotFound, domain.ErrorCodeConflict, domain.ErrorCodeInvalidArgument:
			return &terminalEnd{code: closeInvalidPane, reason: "the pane is not open in op's session"}
		}
		attributes := []any{"pane", pane, "err", err}
		// The message leaves out what tmux or Herdr said.
		if cause := errors.Unwrap(err); cause != nil {
			attributes = append(attributes, "cause", clip(cause.Error()))
		}
		h.logTerminal(r, "terminal failed", attributes...)
		return &terminalEnd{code: websocket.StatusInternalError, reason: "could not attach to the pane"}
	}
	defer terminal.Close()
	started := time.Now()
	h.logTerminal(r, "terminal opened", "pane", pane)
	defer func() {
		attributes := []any{"pane", pane, "duration", time.Since(started).Round(time.Second)}
		if end.err != nil {
			attributes = append(attributes, "err", clip(end.err.Error()))
		}
		h.logTerminal(r, "terminal closed", attributes...)
	}()

	ended := make(chan *terminalEnd, 3)
	go func() { ended <- terminalInput(messages, terminal) }()
	go func() { ended <- terminalOutput(ctx, conn, terminal) }()
	go func() { ended <- terminalPings(ctx, conn) }()
	select {
	case end := <-ended:
		return end
	case <-h.terminals.ctx.Done():
		return &terminalEnd{code: websocket.StatusGoingAway, reason: "op is stopping"}
	}
}

func terminalInput(messages <-chan terminalMessage, terminal Terminal) *terminalEnd {
	for message := range messages {
		if message.kind == websocket.MessageBinary {
			if _, err := terminal.Write(message.data); err != nil {
				return terminalExit(terminal)
			}
			continue
		}
		var size terminalSize
		if json.Unmarshal(message.data, &size) != nil || !size.valid() {
			return &terminalEnd{code: closeInvalidRequest, reason: "invalid terminal size"}
		}
		if err := terminal.Resize(size.Cols, size.Rows); err != nil {
			return terminalExit(terminal)
		}
	}
	return &terminalEnd{code: websocket.StatusNormalClosure, reason: ""}
}

func terminalOutput(ctx context.Context, conn *websocket.Conn, terminal Terminal) *terminalEnd {
	if err := conn.Write(ctx, websocket.MessageText, []byte("ready")); err != nil {
		return &terminalEnd{code: websocket.StatusInternalError, reason: "connection lost"}
	}
	buffer := make([]byte, 32<<10)
	for {
		n, err := terminal.Read(buffer)
		if n > 0 {
			if err := conn.Write(ctx, websocket.MessageBinary, buffer[:n]); err != nil {
				return &terminalEnd{code: websocket.StatusInternalError, reason: "connection lost"}
			}
		}
		if err != nil {
			return terminalExit(terminal)
		}
	}
}

func terminalExit(terminal Terminal) *terminalEnd {
	reason, err := terminal.Wait()
	if err != nil {
		return &terminalEnd{code: websocket.StatusInternalError, reason: "the terminal failed", err: err}
	}
	// A close frame holds at most 123 bytes of reason.
	return &terminalEnd{code: websocket.StatusNormalClosure, reason: strings.ToValidUTF8(reason[:min(len(reason), 120)], "")}
}

func terminalPings(ctx context.Context, conn *websocket.Conn) *terminalEnd {
	ticker := time.NewTicker(terminalPingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
		ping, cancel := context.WithTimeout(ctx, terminalPingTimeout)
		err := conn.Ping(ping)
		cancel()
		if err != nil {
			return &terminalEnd{code: websocket.StatusInternalError, reason: "connection lost"}
		}
	}
}

// logTerminal records who used a terminal, never what passed through it.
func (h *Handler) logTerminal(r *http.Request, message string, attributes ...any) {
	if h.options.Logger == nil {
		return
	}
	from := r.RemoteAddr
	if fromParent(r) {
		from = "muxplane"
		if machine := r.Header.Get(parent.CallerMachineHeader); machine != "" {
			from = clip(machine)
		}
		if session := r.Header.Get(parent.CallerSessionHeader); session != "" {
			attributes = append(attributes, "session", clip(session))
		}
	}
	h.options.Logger.Info(message, append([]any{"from", from}, attributes...)...)
}
