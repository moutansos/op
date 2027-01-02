package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/herdr"
	"github.com/moutansos/op/internal/parent"
	"github.com/moutansos/op/internal/parent/parenttest"
)

const terminalHello = `{"paneId":"%1","cols":100,"rows":30}`

// fakeTerminal echoes input until closed or detached.
type fakeTerminal struct {
	io.Reader
	output *io.PipeWriter
	sizes  chan terminalSize
	once   sync.Once
	closed chan struct{}
	exit   error
}

func newFakeTerminal() *fakeTerminal {
	reader, writer := io.Pipe()
	return &fakeTerminal{Reader: reader, output: writer, sizes: make(chan terminalSize, 4), closed: make(chan struct{})}
}

func (f *fakeTerminal) Write(p []byte) (int, error) { return f.output.Write(p) }
func (f *fakeTerminal) Resize(cols, rows int) error { f.sizes <- terminalSize{cols, rows}; return nil }
func (f *fakeTerminal) Wait() (string, error)       { return "detached", f.exit }
func (f *fakeTerminal) Close() error {
	f.once.Do(func() { close(f.closed); f.output.Close() })
	return nil
}

func terminalService() *fakeService {
	return &fakeService{selectPane: func(_ context.Context, request domain.SelectPaneRequest) (domain.SelectPaneResult, error) {
		if request.PaneID != "%1" {
			return domain.SelectPaneResult{}, domain.ResourceError(domain.ErrorCodeNotFound, "test", request.PaneID, "no such pane", nil)
		}
		return domain.SelectPaneResult{Window: domain.TmuxWindow{ID: "@7"}}, nil
	}}
}

// terminalServer serves terminals from open, and returns its handler and URL.
func terminalServer(t *testing.T, logs io.Writer, open func(windowID string, size terminalSize) (Terminal, error)) (*Handler, string) {
	t.Helper()
	options := DefaultOptions()
	options.Token = testToken
	options.Logger = slog.New(slog.NewTextHandler(logs, nil))
	options.AttachTerminal = func(_ context.Context, _, windowID string, cols, rows int) (Terminal, error) {
		return open(windowID, terminalSize{cols, rows})
	}
	handler, err := NewHandler(terminalService(), options)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(func() { handler.Close(); server.Close() })
	return handler, server.URL + "/v1/terminal"
}

func dialTerminal(t *testing.T, url string, options *websocket.DialOptions, hello string) *websocket.Conn {
	t.Helper()
	if options == nil {
		options = &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + testToken}}}
	}
	conn, _, err := websocket.Dial(t.Context(), url, options)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.CloseNow() })
	sendFrame(t, conn, websocket.MessageText, hello)
	return conn
}

func sendFrame(t *testing.T, conn *websocket.Conn, kind websocket.MessageType, data string) {
	t.Helper()
	if err := conn.Write(t.Context(), kind, []byte(data)); err != nil {
		t.Fatal(err)
	}
}

func expectFrame(t *testing.T, conn *websocket.Conn, kind websocket.MessageType, want string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, data, err := conn.Read(ctx)
	if err != nil || got != kind || string(data) != want {
		t.Fatalf("read %v %q, %v; want %v %q", got, data, err, kind, want)
	}
}

func expectClose(t *testing.T, conn *websocket.Conn, want websocket.StatusCode) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		if _, _, err := conn.Read(ctx); err != nil {
			if got := websocket.CloseStatus(err); got != want {
				t.Fatalf("close code %d (%v), want %d", got, err, want)
			}
			return
		}
	}
}

func TestTerminalCarriesInputOutputAndSizes(t *testing.T) {
	terminal, logs := newFakeTerminal(), &logBuffer{}
	_, url := terminalServer(t, logs, func(windowID string, size terminalSize) (Terminal, error) {
		if windowID != "@7" || size != (terminalSize{100, 30}) {
			t.Errorf("attached to %s at %+v", windowID, size)
		}
		return terminal, nil
	})
	conn := dialTerminal(t, url, nil, terminalHello)
	expectFrame(t, conn, websocket.MessageText, "ready")
	sendFrame(t, conn, websocket.MessageBinary, "typed \x1b[A\xff")
	expectFrame(t, conn, websocket.MessageBinary, "typed \x1b[A\xff")
	sendFrame(t, conn, websocket.MessageText, `{"cols":80,"rows":24}`)
	if size := <-terminal.sizes; size != (terminalSize{80, 24}) {
		t.Fatalf("resized to %+v", size)
	}
	conn.Close(websocket.StatusNormalClosure, "")
	select {
	case <-terminal.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the terminal outlived its connection")
	}
	parenttest.Eventually(t, "the log", func() bool { return strings.Contains(logs.String(), "terminal closed") })
	if !strings.Contains(logs.String(), "terminal opened") || strings.Contains(logs.String(), "typed") {
		t.Fatalf("logs:\n%s", logs)
	}
}

func TestTerminalOpensAHerdrPane(t *testing.T) {
	options := DefaultOptions()
	options.Token = testToken
	options.AttachTerminal = func(_ context.Context, paneID, windowID string, _, _ int) (Terminal, error) {
		if paneID != "wQ:p3" || windowID != "wQ" {
			t.Errorf("attached to pane %q in %q", paneID, windowID)
		}
		return newFakeTerminal(), nil
	}
	handler, err := NewHandler(&fakeService{selectPane: func(_ context.Context, request domain.SelectPaneRequest) (domain.SelectPaneResult, error) {
		return domain.SelectPaneResult{Window: domain.TmuxWindow{ID: "wQ"}, Pane: domain.TmuxPane{ID: request.PaneID}}, nil
	}}, options)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(func() { handler.Close(); server.Close() })
	conn := dialTerminal(t, server.URL+"/v1/terminal", nil, `{"paneId":"wQ:p3","cols":100,"rows":30}`)
	expectFrame(t, conn, websocket.MessageText, "ready")
}

func TestTerminalLogsWhyItFailed(t *testing.T) {
	logs := &logBuffer{}
	_, url := terminalServer(t, logs, func(string, terminalSize) (Terminal, error) {
		terminal := newFakeTerminal()
		terminal.exit = errors.New("server is shutting down")
		terminal.output.Close()
		return terminal, nil
	})
	expectClose(t, dialTerminal(t, url, nil, terminalHello), websocket.StatusInternalError)
	parenttest.Eventually(t, "the cause", func() bool {
		return strings.Contains(logs.String(), "terminal closed") && strings.Contains(logs.String(), "server is shutting down")
	})
}

func TestTerminalCloseCodes(t *testing.T) {
	for _, test := range []struct {
		name, hello string
		terminal    func() (Terminal, error)
		then        string
		want        websocket.StatusCode
	}{
		{name: "not JSON", hello: "hi", want: closeInvalidRequest},
		{name: "too wide", hello: `{"paneId":"%1","cols":601,"rows":30}`, want: closeInvalidRequest},
		{name: "too short", hello: `{"paneId":"%1","cols":80,"rows":0}`, want: closeInvalidRequest},
		{name: "unknown pane", hello: `{"paneId":"%9","cols":80,"rows":24}`, want: closeInvalidPane},
		{name: "unknown Herdr pane", hello: `{"paneId":"wQ:p3","cols":80,"rows":24}`, want: closeInvalidPane},
		{name: "Rex pane", hello: `{"paneId":"rex-1","cols":80,"rows":24}`, want: closeInvalidPane},
		{name: "attach fails", hello: terminalHello, want: websocket.StatusInternalError,
			terminal: func() (Terminal, error) { return nil, errors.New("no pty") }},
		{name: "replaced while attaching", hello: terminalHello, want: websocket.StatusNormalClosure,
			terminal: func() (Terminal, error) { return nil, fmt.Errorf("attach: %w", herdr.ErrReplaced) }},
		{name: "detached", hello: terminalHello, want: websocket.StatusNormalClosure,
			terminal: func() (Terminal, error) { f := newFakeTerminal(); f.output.Close(); return f, nil }},
		{name: "client crashed", hello: terminalHello, want: websocket.StatusInternalError,
			terminal: func() (Terminal, error) {
				f := newFakeTerminal()
				f.exit = errors.New("exit 1")
				f.output.Close()
				return f, nil
			}},
		{name: "bad resize", hello: terminalHello, then: `{"cols":1,"rows":1}`, want: closeInvalidRequest,
			terminal: func() (Terminal, error) { return newFakeTerminal(), nil }},
		{name: "oversized message", hello: terminalHello, then: strings.Repeat("x", maxTerminalMessage+1), want: websocket.StatusMessageTooBig,
			terminal: func() (Terminal, error) { return newFakeTerminal(), nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, url := terminalServer(t, io.Discard, func(string, terminalSize) (Terminal, error) {
				if test.terminal == nil {
					t.Error("attached")
					return nil, errors.New("unexpected")
				}
				return test.terminal()
			})
			conn := dialTerminal(t, url, nil, test.hello)
			if test.then != "" {
				sendFrame(t, conn, websocket.MessageText, test.then)
			}
			expectClose(t, conn, test.want)
		})
	}
}

func TestTerminalNeedsATokenAndNoWebPage(t *testing.T) {
	_, url := terminalServer(t, io.Discard, func(string, terminalSize) (Terminal, error) { return newFakeTerminal(), nil })
	for _, test := range []struct {
		header http.Header
		want   int
	}{
		{http.Header{}, http.StatusUnauthorized},
		{http.Header{"Authorization": {"Bearer wrong"}}, http.StatusUnauthorized},
		{http.Header{"Authorization": {"Bearer " + testToken}, "Origin": {strings.TrimSuffix(url, "/v1/terminal")}}, http.StatusForbidden},
	} {
		conn, response, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{HTTPHeader: test.header})
		if err == nil {
			conn.CloseNow()
			t.Fatalf("%v opened a terminal", test.header)
		}
		if response == nil || response.StatusCode != test.want {
			t.Fatalf("%v: %v, %v; want %d", test.header, response, err, test.want)
		}
	}
}

func TestTerminalLimit(t *testing.T) {
	_, url := terminalServer(t, io.Discard, func(string, terminalSize) (Terminal, error) { return newFakeTerminal(), nil })
	var first *websocket.Conn
	for range maxTerminals {
		conn := dialTerminal(t, url, nil, terminalHello)
		expectFrame(t, conn, websocket.MessageText, "ready")
		if first == nil {
			first = conn
		}
	}
	expectClose(t, dialTerminal(t, url, nil, terminalHello), closeTooManyTerminals)
	first.Close(websocket.StatusNormalClosure, "")
	parenttest.Eventually(t, "a free place", func() bool {
		conn := dialTerminal(t, url, nil, terminalHello)
		_, data, err := conn.Read(t.Context())
		return err == nil && string(data) == "ready"
	})
}

func TestStoppingEndsTerminals(t *testing.T) {
	terminal := newFakeTerminal()
	handler, url := terminalServer(t, io.Discard, func(string, terminalSize) (Terminal, error) { return terminal, nil })
	conn := dialTerminal(t, url, nil, terminalHello)
	expectFrame(t, conn, websocket.MessageText, "ready")
	// A client that does not answer must not delay op restart.
	started := time.Now()
	handler.terminals.close()
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("stopping took %s", elapsed)
	}
	select {
	case <-terminal.closed:
	default:
		t.Fatal("the terminal is still open")
	}
	expectClose(t, conn, websocket.StatusGoingAway)
	late, _, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + testToken}}})
	if err != nil {
		t.Fatal(err)
	}
	defer late.CloseNow()
	expectClose(t, late, websocket.StatusGoingAway)
}

func TestSilentClientsGiveTheirPlaceBack(t *testing.T) {
	previous := terminalHelloTimeout
	terminalHelloTimeout = 200 * time.Millisecond
	t.Cleanup(func() { terminalHelloTimeout = previous })
	muxplane := parenttest.New(t, "machine-secret", nil)
	address, _, server := startWithParent(t, muxplane, terminalService(), func(options *Options) {
		options.AttachTerminal = func(context.Context, string, string, int, int) (Terminal, error) { return newFakeTerminal(), nil }
	})
	open := func() int {
		terminals := server.handler.terminals
		terminals.mu.Lock()
		defer terminals.mu.Unlock()
		return terminals.open
	}
	token := http.Header{"Authorization": {"Bearer " + testToken}}
	for name, client := range map[string]struct {
		url     string
		options *websocket.DialOptions
	}{
		"connection": {"http://op/v1/terminal", &websocket.DialOptions{HTTPClient: muxplane.Client(parent.Interactive)}},
		"listener":   {address + "/v1/terminal", &websocket.DialOptions{HTTPHeader: token}},
	} {
		for _, messages := range [][]string{nil, {"invalid"}, {terminalHello, `{"cols":0,"rows":0}`}} {
			// This client keeps its connection open and never reads.
			conn, _, err := websocket.Dial(t.Context(), client.url, client.options)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.CloseNow()
			parenttest.Eventually(t, "the terminal to take a place", func() bool { return open() == 1 })
			for _, message := range messages {
				sendFrame(t, conn, websocket.MessageText, message)
			}
			started := time.Now()
			parenttest.Eventually(t, name+" to give the place back", func() bool { return open() == 0 })
			if elapsed := time.Since(started); elapsed > 3*time.Second {
				t.Fatalf("%s %q held its place for %s", name, messages, elapsed)
			}
			expectClose(t, conn, closeInvalidRequest)
		}
	}
}

func TestStoppingBeforeTheFirstMessage(t *testing.T) {
	handler, url := terminalServer(t, io.Discard, func(string, terminalSize) (Terminal, error) { return newFakeTerminal(), nil })
	conn, _, err := websocket.Dial(t.Context(), url, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + testToken}}})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.CloseNow()
	go handler.terminals.close()
	expectClose(t, conn, websocket.StatusGoingAway)
}

func TestMuxplaneOpensATerminalWithoutAToken(t *testing.T) {
	muxplane := parenttest.New(t, "machine-secret", nil)
	attach := func(context.Context, string, string, int, int) (Terminal, error) { return newFakeTerminal(), nil }
	_, logs := serveWithParent(t, muxplane, terminalService(), func(options *Options) { options.AttachTerminal = attach })
	conn := dialTerminal(t, "http://op/v1/terminal", &websocket.DialOptions{
		HTTPClient: muxplane.Client(parent.Interactive),
		HTTPHeader: http.Header{parent.CallerMachineHeader: {"devbox"}, parent.CallerSessionHeader: {"ses_1"}},
	}, terminalHello)
	expectFrame(t, conn, websocket.MessageText, "ready")
	sendFrame(t, conn, websocket.MessageBinary, "hello")
	expectFrame(t, conn, websocket.MessageBinary, "hello")
	for _, want := range []string{"terminal opened", "from=devbox", "session=ses_1", "pane=%1"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
}
