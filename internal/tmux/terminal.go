package tmux

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/charmbracelet/x/term"
	"github.com/creack/pty"

	"github.com/moutansos/op/internal/domain"
)

// Terminal is a tmux client on its own pseudo-terminal. Read returns what it
// draws, and Write sends it input.
type Terminal struct {
	*os.File
	command *exec.Cmd
	wait    func() error
	// closed keeps Resize off a file that Close may have released.
	mu     sync.Mutex
	closed bool
}

// Attach starts a tmux client on windowID of the managed session. It shares
// that session's current window with the session's other clients.
func Attach(ctx context.Context, config ManagerConfig, windowID string, cols, rows int) (*Terminal, error) {
	const op = "tmux.attach_terminal"
	if err := validateWindowID(windowID); err != nil {
		return nil, domain.FieldError(domain.ErrorCodeInvalidArgument, op, "windowID", err.Error())
	}
	executable, err := exec.LookPath("tmux")
	if err != nil {
		return nil, domain.NewError(domain.ErrorCodeDependency, op, "tmux executable was not found", err)
	}
	// The client runs without TMUX, which tmux refuses to nest in, but which
	// may also be what names the server.
	raw := rawTmux{executable: executable, socket: config.Socket}
	socket, err := raw.run(ctx, "display-message", "-p", "#{socket_path}")
	if err != nil {
		return nil, domain.NewError(domain.ErrorCodeDependency, op, "find the tmux server", err)
	}
	raw.socket = trimOneLineEnding(socket)
	// -T names what the remote terminal supports, which TERM alone does not.
	// -E keeps this process's environment out of the session.
	arguments := append([]string{"-N", "-u", "-T", "RGB,mouse,hyperlinks,clipboard"},
		raw.commandArgs([]string{"attach-session", "-E", "-t", "=" + config.Session + ":" + windowID})...)
	command := exec.Command(raw.executable, arguments...)
	command.Env = terminalEnvironment(os.Environ())
	file, err := pty.StartWithSize(command, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		return nil, domain.NewError(domain.ErrorCodeDependency, op, "start the tmux client", err)
	}
	terminal := &Terminal{File: file, command: command, wait: sync.OnceValue(command.Wait)}
	// Until tmux does this itself, the kernel would turn Enter into a newline
	// and Ctrl-C into a signal that ends the client.
	if _, err := term.MakeRaw(file.Fd()); err != nil {
		_ = terminal.Close()
		return nil, domain.NewError(domain.ErrorCodeDependency, op, "prepare the terminal", err)
	}
	return terminal, nil
}

func terminalEnvironment(environment []string) []string {
	result := make([]string, 0, len(environment)+2)
	for _, entry := range environment {
		switch name, _, _ := strings.Cut(entry, "="); name {
		case "TMUX", "TMUX_PANE", "TERM", "COLORTERM", "OP_API_TOKEN":
		default:
			result = append(result, entry)
		}
	}
	return append(result, "TERM=xterm-256color", "COLORTERM=truecolor")
}

// Resize changes the terminal's size.
func (t *Terminal) Resize(cols, rows int) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return os.ErrClosed
	}
	if err := pty.Setsize(t.File, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)}); err != nil {
		return fmt.Errorf("resize terminal: %w", err)
	}
	return nil
}

// Wait returns once the client has exited, with an error if it did not detach
// normally.
func (t *Terminal) Wait() (string, error) { return "detached", t.wait() }

// Close ends the client. The session and its programs keep running.
func (t *Terminal) Close() error {
	_ = t.command.Process.Kill()
	_ = t.wait()
	t.mu.Lock()
	defer t.mu.Unlock()
	t.closed = true
	return t.File.Close()
}
