package herdr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/moutansos/op/internal/domain"
)

const (
	// terminalReleaseTimeout is how long Herdr may take to let go of a pane
	// before its process is killed.
	terminalReleaseTimeout = 750 * time.Millisecond
	// maxTerminalCells keeps a full frame well under the size at which Herdr
	// silently sends none.
	maxTerminalCells = 40_000
)

// ErrReplaced means another controller took the pane while Attach was waiting.
var ErrReplaced = errors.New("another terminal took over the pane")

// Terminal controls one existing pane through "herdr terminal session control".
// Herdr exchanges JSON lines over pipes, which reach a Windows Herdr from WSL
// where a Linux pseudo-terminal would not. Only one goroutine may call Read.
type Terminal struct {
	input   *os.File
	writing sync.Mutex

	pending []byte
	frames  chan []byte
	closing chan struct{}
	close   sync.Once
	kill    func()

	// exited closes once the process has ended, after which reason and err are
	// set.
	exited chan struct{}
	reason string
	err    error
}

type terminalCommand struct {
	Type  string `json:"type"`
	Bytes []byte `json:"bytes,omitempty"`
	Cols  int    `json:"cols,omitempty"`
	Rows  int    `json:"rows,omitempty"`
}

type terminalRecord struct {
	Type   string `json:"type"`
	Bytes  []byte `json:"bytes"`
	Reason string `json:"reason"`
}

// Attach takes control of paneID, replacing any earlier controller. It returns
// once Herdr has drawn the pane, so a pane that cannot be attached is an error.
// The pane keeps this size until the terminal closes.
func (c Client) Attach(ctx context.Context, paneID string, cols, rows int) (*Terminal, error) {
	const op = "herdr.attach_terminal"
	cols, rows = terminalSize(cols, rows)
	var args []string
	if c.Session != "" {
		args = append(args, "--session", c.Session)
	}
	args = append(args, "terminal", "session", "control", paneID, "--takeover", "--cols", strconv.Itoa(cols), "--rows", strconv.Itoa(rows))
	command := exec.Command(c.executable(), args...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	command.WaitDelay = terminalReleaseTimeout
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, DependencyError(op, "open herdr terminal", err)
	}
	stdin, input, err := os.Pipe()
	if err != nil {
		_ = stdout.Close()
		return nil, DependencyError(op, "open herdr terminal", err)
	}
	command.Stdin = stdin
	err = command.Start()
	_ = stdin.Close()
	if err != nil {
		_ = input.Close()
		return nil, DependencyError(op, "start herdr terminal", err)
	}
	terminal := &Terminal{
		input: input, frames: make(chan []byte), closing: make(chan struct{}), exited: make(chan struct{}),
		kill: func() { _ = command.Process.Kill(); _ = stdout.Close() },
	}
	go func() {
		defer close(terminal.exited)
		reason, streamErr := terminal.receive(stdout)
		if streamErr != nil {
			// Nothing reads the output any more, so do not let Herdr block on it.
			_ = stdout.Close()
			terminal.release()
		}
		expire := time.AfterFunc(terminalReleaseTimeout, terminal.kill)
		waitErr := command.Wait()
		expire.Stop()
		switch {
		case streamErr != nil && !errors.Is(streamErr, io.EOF):
			terminal.err = fmt.Errorf("read herdr output: %w", streamErr)
		case streamErr != nil && waitErr != nil:
			terminal.err = cliError(waitErr, stderr.String())
		case streamErr != nil:
			terminal.err = errors.New("herdr ended the terminal without a reason")
		case strings.Contains(reason, "shutting down"), strings.Contains(reason, "live update"):
			// The pane comes back, so the client should too.
			terminal.err = errors.New(reason)
		default:
			terminal.reason = reason
		}
	}()

	select {
	case terminal.pending = <-terminal.frames:
		return terminal, nil
	case <-terminal.exited:
		_ = terminal.Close()
		if terminal.err != nil {
			return nil, DependencyError(op, "attach to herdr pane", terminal.err)
		}
		if strings.Contains(terminal.reason, "not found") {
			return nil, domain.ResourceError(domain.ErrorCodeNotFound, op, paneID, "herdr pane was not found", errors.New(terminal.reason))
		}
		if strings.Contains(terminal.reason, "taken over") {
			return nil, domain.ResourceError(domain.ErrorCodeConflict, op, paneID, ErrReplaced.Error(), ErrReplaced)
		}
		return nil, DependencyError(op, "attach to herdr pane", errors.New(terminal.reason))
	case <-ctx.Done():
		_ = terminal.Close()
		return nil, DependencyError(op, "attach to herdr pane", ctx.Err())
	}
}

// receive passes on frames until Herdr says why the terminal closed. It returns
// an error if the output ends or breaks without that.
func (t *Terminal) receive(stdout io.Reader) (reason string, err error) {
	decoder := json.NewDecoder(stdout)
	for {
		var record terminalRecord
		if err := decoder.Decode(&record); err != nil {
			return "", err
		}
		switch record.Type {
		case "terminal.frame":
			select {
			case t.frames <- record.Bytes:
			case <-t.closing:
			}
		case "terminal.closed":
			return record.Reason, nil
		}
	}
}

// terminalSize limits rows so that Herdr can send a full frame.
func terminalSize(cols, rows int) (int, int) {
	return cols, min(rows, max(1, maxTerminalCells/cols))
}

func (t *Terminal) Read(p []byte) (int, error) {
	for len(t.pending) == 0 {
		select {
		case t.pending = <-t.frames:
		case <-t.exited:
			return 0, io.EOF
		}
	}
	n := copy(p, t.pending)
	t.pending = t.pending[n:]
	return n, nil
}

func (t *Terminal) Write(p []byte) (int, error) {
	if err := t.send(terminalCommand{Type: "terminal.input", Bytes: p}); err != nil {
		return 0, err
	}
	return len(p), nil
}

// Resize changes the pane's size.
func (t *Terminal) Resize(cols, rows int) error {
	cols, rows = terminalSize(cols, rows)
	return t.send(terminalCommand{Type: "terminal.resize", Cols: cols, Rows: rows})
}

func (t *Terminal) send(command terminalCommand) error {
	line, err := json.Marshal(command)
	if err != nil {
		return err
	}
	t.writing.Lock()
	defer t.writing.Unlock()
	_, err = t.input.Write(append(line, '\n'))
	return err
}

// Wait returns once Herdr has let go of the pane, with why, or an error if the
// connection to it failed.
func (t *Terminal) Wait() (string, error) {
	<-t.exited
	return t.reason, t.err
}

// Close releases the pane. Its program keeps running.
func (t *Terminal) Close() error {
	t.close.Do(func() {
		close(t.closing)
		t.release()
		select {
		case <-t.exited:
		case <-time.After(terminalReleaseTimeout):
			t.kill()
			<-t.exited
		}
	})
	return nil
}

// release asks Herdr to let go of the pane. Asking matters under WSL, where
// killing the process here does not reliably end the Windows one. The deadline
// also frees a Write that Herdr stopped reading.
func (t *Terminal) release() {
	_ = t.input.SetWriteDeadline(time.Now().Add(terminalReleaseTimeout / 3))
	_ = t.send(terminalCommand{Type: "terminal.release"})
	_ = t.input.Close()
}
