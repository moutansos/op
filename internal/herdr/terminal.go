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

// hiddenFromHerdr are variables the client must not see as op has them. TMUX
// would make it treat the remote terminal as tmux, and HERDR_ENV=1, which op has
// in a Herdr pane, makes it refuse to nest.
var hiddenFromHerdr = []string{"OP_API_TOKEN", "TMUX", "TMUX_PANE", "HERDR_ENV"}

// terminalEnvironment returns environment for the client. Under WSL a Windows
// program also inherits variables from Windows. Naming one in WSLENV without
// flags replaces it there, or removes it if it is not set here. Other Herdr
// variables stay, because they may name the session.
func terminalEnvironment(environment []string) []string {
	var shared []string
	for _, entry := range environment {
		if value, ok := strings.CutPrefix(entry, "WSLENV="); ok {
			shared = strings.Split(value, ":")
		}
	}
	shared = slices.DeleteFunc(shared, func(entry string) bool {
		name, _, _ := strings.Cut(entry, "/")
		return name == "" || slices.Contains(hiddenFromHerdr, name)
	})
	return append(ptyclient.Environment(environment, append([]string{"WSLENV"}, hiddenFromHerdr...)...),
		"HERDR_ENV=0", "WSLENV="+strings.Join(append(shared, hiddenFromHerdr...), ":"))
}
