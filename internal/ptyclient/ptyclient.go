// Package ptyclient runs a multiplexer's own client on a pseudo-terminal.
package ptyclient

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"sync"

	"github.com/charmbracelet/x/term"
	"github.com/creack/pty"
)

// Terminal is a client on its own pseudo-terminal. Read returns what it draws,
// and Write sends it input.
type Terminal struct {
	*os.File
	command *exec.Cmd
	wait    func() error
	// closed keeps Resize off a file that Close may have released.
	mu     sync.Mutex
	closed bool
}

// Start runs command on a new terminal of the given size.
func Start(command *exec.Cmd, cols, rows int) (*Terminal, error) {
	file, err := pty.StartWithSize(command, &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows)})
	if err != nil {
		return nil, err
	}
	terminal := &Terminal{File: file, command: command, wait: sync.OnceValue(command.Wait)}
	// Until the client does this itself, the kernel would turn Enter into a
	// newline and Ctrl-C into a signal that ends the client.
	if _, err := term.MakeRaw(file.Fd()); err != nil {
		_ = terminal.Close()
		return nil, fmt.Errorf("prepare the terminal: %w", err)
	}
	return terminal, nil
}

// Environment returns environment for a client whose terminal is remote,
// without op's API token and the variables named in without.
func Environment(environment []string, without ...string) []string {
	drop := map[string]bool{"TERM": true, "COLORTERM": true, "OP_API_TOKEN": true}
	for _, name := range without {
		drop[name] = true
	}
	result := make([]string, 0, len(environment)+2)
	for _, entry := range environment {
		if name, _, _ := strings.Cut(entry, "="); !drop[name] {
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
