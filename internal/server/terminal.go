package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/parent"
)

// Terminal is a program on a pseudo-terminal.
type Terminal interface {
	io.ReadWriteCloser
	Resize(cols, rows int) error
	// Wait returns once the program has exited, with nil if it ended normally.
	Wait() error
}

const (
	maxTerminals         = 16
	maxTerminalMessage   = 64 << 10
	terminalHelloTimeout = 10 * time.Second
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
		return &terminalEnd{websocket.StatusGoingAway, "op is stopping"}
	}
	if s.open >= maxTerminals {
		return &terminalEnd{closeTooManyTerminals, "too many open terminals"}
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

// close ends every terminal, and waits briefly for clients to hear about it.
func (s *terminalSet) close() {
	s.mu.Lock()
	s.stop()
	s.mu.Unlock()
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
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{CompressionMode: websocket.CompressionDisabled})
	if err != nil {
		return
	}
	conn.SetReadLimit(maxTerminalMessage)
	// Canceling this drops the connection, so it outlives the closing handshake.
	ctx, drop := context.WithCancel(context.Background())
	defer drop()
	end := h.terminals.add()
	if end == nil {
		defer h.terminals.remove()
		end = h.runTerminal(ctx, conn, r)
	}
	timer := time.AfterFunc(terminalCloseTimeout, drop)
	defer timer.Stop()
	_ = conn.Close(end.code, end.reason)
}

func (h *Handler) runTerminal(ctx context.Context, conn *websocket.Conn, r *http.Request) *terminalEnd {
	var hello struct {
		terminalSize
		PaneID string `json:"paneId"`
	}
	helloCtx, cancel := context.WithTimeout(h.terminals.ctx, terminalHelloTimeout)
	defer cancel()
	kind, data, err := conn.Read(helloCtx)
	if err != nil || kind != websocket.MessageText || json.Unmarshal(data, &hello) != nil || !hello.valid() {
		return &terminalEnd{closeInvalidRequest, "expected a pane and a terminal size"}
	}
	// Herdr and Rex panes have other IDs and no tmux client to attach.
	if !strings.HasPrefix(hello.PaneID, "%") {
		return &terminalEnd{closeInvalidPane, "not a tmux pane"}
	}

	setup, cancel := context.WithTimeout(h.terminals.ctx, terminalSetupTimeout)
	defer cancel()
	// Selecting also proves that the pane is in the managed session.
	selected, err := h.service.SelectPane(setup, domain.SelectPaneRequest{PaneID: hello.PaneID})
	var terminal Terminal
	if err == nil {
		terminal, err = h.options.AttachTerminal(setup, selected.Window.ID, hello.Cols, hello.Rows)
	}
	if h.terminals.ctx.Err() != nil {
		if err == nil {
			_ = terminal.Close()
		}
		return &terminalEnd{websocket.StatusGoingAway, "op is stopping"}
	}
	if err != nil {
		switch domain.CodeOf(err) {
		case domain.ErrorCodeNotFound, domain.ErrorCodeConflict, domain.ErrorCodeInvalidArgument:
			return &terminalEnd{closeInvalidPane, "the pane is not open in op's tmux session"}
		}
		h.logTerminal(r, "terminal failed", "pane", hello.PaneID, "err", err)
		return &terminalEnd{websocket.StatusInternalError, "could not attach to the pane"}
	}
	defer terminal.Close()
	started := time.Now()
	h.logTerminal(r, "terminal opened", "pane", hello.PaneID)
	defer func() {
		h.logTerminal(r, "terminal closed", "pane", hello.PaneID, "duration", time.Since(started).Round(time.Second))
	}()
	if err := conn.Write(setup, websocket.MessageText, []byte("ready")); err != nil {
		return &terminalEnd{websocket.StatusInternalError, "connection lost"}
	}

	ended := make(chan *terminalEnd, 3)
	go func() { ended <- terminalInput(ctx, conn, terminal) }()
	go func() { ended <- terminalOutput(ctx, conn, terminal) }()
	go func() { ended <- terminalPings(ctx, conn) }()
	select {
	case end := <-ended:
		return end
	case <-h.terminals.ctx.Done():
		return &terminalEnd{websocket.StatusGoingAway, "op is stopping"}
	}
}

func terminalInput(ctx context.Context, conn *websocket.Conn, terminal Terminal) *terminalEnd {
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			return &terminalEnd{websocket.StatusNormalClosure, ""}
		}
		if kind == websocket.MessageBinary {
			if _, err := terminal.Write(data); err != nil {
				return terminalExit(terminal)
			}
			continue
		}
		var size terminalSize
		if json.Unmarshal(data, &size) != nil || !size.valid() {
			return &terminalEnd{closeInvalidRequest, "invalid terminal size"}
		}
		if err := terminal.Resize(size.Cols, size.Rows); err != nil {
			return terminalExit(terminal)
		}
	}
}

func terminalOutput(ctx context.Context, conn *websocket.Conn, terminal Terminal) *terminalEnd {
	buffer := make([]byte, 32<<10)
	for {
		n, err := terminal.Read(buffer)
		if n > 0 {
			if err := conn.Write(ctx, websocket.MessageBinary, buffer[:n]); err != nil {
				return &terminalEnd{websocket.StatusInternalError, "connection lost"}
			}
		}
		if err != nil {
			return terminalExit(terminal)
		}
	}
}

func terminalExit(terminal Terminal) *terminalEnd {
	if err := terminal.Wait(); err != nil {
		return &terminalEnd{websocket.StatusInternalError, "the tmux client failed"}
	}
	return &terminalEnd{websocket.StatusNormalClosure, "detached"}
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
			return &terminalEnd{websocket.StatusInternalError, "connection lost"}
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
