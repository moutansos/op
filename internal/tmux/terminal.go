package tmux

import (
	"context"
	"os"
	"os/exec"

	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/ptyclient"
)

// Attach starts a tmux client on windowID of the managed session. It shares
// that session's current window with the session's other clients.
func Attach(ctx context.Context, config ManagerConfig, windowID string, cols, rows int) (*ptyclient.Terminal, error) {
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
	command.Env = ptyclient.Environment(os.Environ(), "TMUX", "TMUX_PANE")
	terminal, err := ptyclient.Start(command, cols, rows)
	if err != nil {
		return nil, domain.NewError(domain.ErrorCodeDependency, op, "start the tmux client", err)
	}
	return terminal, nil
}
