package herdr

import (
	"os"
	"os/exec"
	"slices"
	"strings"

	"github.com/moutansos/op/internal/ptyclient"
)

// Attach starts Herdr's own client, which shows the whole session: sidebar,
// tabs, and split panes. It shares the session's focus with its other clients,
// so focus a pane first to start there. Herdr starts a server if none is
// running, so first check that there is one.
//
// This also works for a Windows Herdr. WSL interop gives a Windows program
// started on a pseudo-terminal a Windows console, passes on size changes, and
// ends the program when the process on this side ends.
func (c Client) Attach(cols, rows int) (*ptyclient.Terminal, error) {
	var args []string
	if c.Session != "" {
		args = []string{"--session", c.Session}
	}
	command := exec.Command(c.executable(), args...)
	command.Env = terminalEnvironment(os.Environ())
	terminal, err := ptyclient.Start(command, cols, rows)
	if err != nil {
		return nil, DependencyError("herdr.attach_terminal", "start the herdr client", err)
	}
	return terminal, nil
}

// terminalEnvironment lets the client start when op itself runs in a Herdr
// pane, where HERDR_ENV=1 makes Herdr refuse to nest. Under WSL a Windows
// program can inherit that from Windows, so WSLENV has to pass on the
// replacement. Other variables stay, because they may name the session.
func terminalEnvironment(environment []string) []string {
	var shared []string
	for _, entry := range environment {
		if value, ok := strings.CutPrefix(entry, "WSLENV="); ok {
			shared = strings.Split(value, ":")
		}
	}
	shared = slices.DeleteFunc(shared, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "/")
		return name == "" || name == "HERDR_ENV"
	})
	return append(ptyclient.Environment(environment, "HERDR_ENV", "WSLENV"),
		"HERDR_ENV=0", "WSLENV="+strings.Join(append(shared, "HERDR_ENV"), ":"))
}
