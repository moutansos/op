// Package ptyclient runs a multiplexer's own client on a pseudo-terminal.
package ptyclient

import (
	"os"
	"os/exec"
	"strings"
)

// Terminal is a client on its own pseudo-terminal. Read returns what it draws,
// and Write sends it input.
type Terminal struct {
	file    *os.File
	command *exec.Cmd
	wait    func() error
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

func (t *Terminal) Read(p []byte) (int, error) { return t.file.Read(p) }

func (t *Terminal) Write(p []byte) (int, error) { return t.file.Write(p) }

// Wait returns once the client has exited, with an error if it did not detach
// normally.
func (t *Terminal) Wait() (string, error) { return "detached", t.wait() }

// Close ends the client and any Read or Write in progress. The session and its
// programs keep running.
func (t *Terminal) Close() error {
	_ = t.command.Process.Kill()
	_ = t.wait()
	return t.file.Close()
}
