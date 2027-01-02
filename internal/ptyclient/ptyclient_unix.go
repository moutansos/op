//go:build !windows

package ptyclient

import (
	"fmt"
	"os"
	"os/exec"
	"sync"
	"syscall"

	"github.com/charmbracelet/x/term"
	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

// Start runs command on a new terminal of the given size.
func Start(command *exec.Cmd, cols, rows int) (*Terminal, error) {
	controller, tty, err := pty.Open()
	if err != nil {
		return nil, err
	}
	defer tty.Close()
	file, err := pollable(controller)
	if err != nil {
		return nil, err
	}
	terminal := &Terminal{file: file, command: command, wait: sync.OnceValue(command.Wait)}
	if err := terminal.Resize(cols, rows); err != nil {
		_ = file.Close()
		return nil, err
	}
	// Until the client does this itself, the kernel would turn Enter into a
	// newline and Ctrl-C into a signal that ends the client.
	if _, err := term.MakeRaw(tty.Fd()); err != nil {
		_ = file.Close()
		return nil, fmt.Errorf("prepare the terminal: %w", err)
	}
	command.Stdin, command.Stdout, command.Stderr = tty, tty, tty
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := command.Start(); err != nil {
		_ = file.Close()
		return nil, err
	}
	return terminal, nil
}

// pollable replaces file with one whose Close interrupts a blocked Write, which
// Go cannot do for the blocking file that the pty package opens. Calling Fd on
// the result would undo this.
func pollable(file *os.File) (*os.File, error) {
	defer file.Close()
	fd, err := unix.FcntlInt(file.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("prepare the terminal: %w", err)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("prepare the terminal: %w", err)
	}
	return os.NewFile(uintptr(fd), file.Name()), nil
}

// Resize changes the terminal's size.
func (t *Terminal) Resize(cols, rows int) error {
	conn, err := t.file.SyscallConn()
	if err != nil {
		return err
	}
	var resizeErr error
	if err := conn.Control(func(fd uintptr) {
		resizeErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Col: uint16(cols), Row: uint16(rows)})
	}); err != nil {
		return os.ErrClosed
	}
	if resizeErr != nil {
		return fmt.Errorf("resize terminal: %w", resizeErr)
	}
	return nil
}
