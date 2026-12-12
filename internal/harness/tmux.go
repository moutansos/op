package harness

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// runOption tags a run's tmux window with its id, so op never acts on a
// window that merely reused a pane id.
const runOption = "@op-run"

type tmux struct {
	runner Runner
	bin    string
	socket string
}

func (t tmux) run(ctx context.Context, args ...string) (string, error) {
	full := args
	if t.socket != "" {
		full = append([]string{"-S", t.socket}, args...)
	}
	result, err := t.runner.Run(ctx, Command{Path: t.bin, Args: full})
	return result.Stdout, err
}

func tmuxSessionName(id string) string { return "op-" + strings.ReplaceAll(id, "_", "-") }
func tmuxWindowName(id string) string  { return strings.ReplaceAll(id, "_", "-") }

type tmuxTarget struct {
	Session string
	Window  string
	Pane    string
}

// open starts a run's launcher. With no session it gets a detached session
// of its own, which op's dashboard does not list; otherwise a detached
// window in that session. Either way the pane stays after the agent exits so
// its exit status and last screen can be read.
//
// A visible run's window is not tagged with its project: opening a project
// selects its tagged window, and that should stay the editor, not an agent.
func (t tmux) open(ctx context.Context, runID, session, dir, launcher string) (tmuxTarget, error) {
	format := "#{session_id} #{window_id} #{pane_id}"
	// tmux expands formats in -c, so a #( ) in a directory name would run a
	// command. ## is a literal #. The shell command is not expanded.
	start := strings.ReplaceAll(dir, "#", "##")
	command := "exec sh " + shellQuote(launcher)
	var create []string
	var window string
	if session == "" {
		name := tmuxSessionName(runID)
		create = []string{"new-session", "-d", "-P", "-F", format, "-s", name, "-x", "200", "-y", "50", "-c", start, command}
		window = "=" + name + ":"
	} else {
		name := tmuxWindowName(runID)
		create = []string{"new-window", "-d", "-P", "-F", format, "-t", "=" + session + ":", "-n", name, "-c", start, command}
		window = "=" + session + ":=" + name
	}
	// One tmux invocation, so the pane cannot exit before remain-on-exit is set.
	out, err := t.run(ctx, tmuxSequence(
		create,
		[]string{"set-option", "-w", "-t", window, "remain-on-exit", "on"},
		[]string{"set-option", "-w", "-t", window, runOption, runID},
	)...)
	if err != nil {
		return tmuxTarget{}, fmt.Errorf("open the run's tmux window: %w", err)
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 3 && strings.HasPrefix(fields[0], "$") && strings.HasPrefix(fields[1], "@") && strings.HasPrefix(fields[2], "%") {
			return tmuxTarget{Session: fields[0], Window: fields[1], Pane: fields[2]}, nil
		}
	}
	return tmuxTarget{}, fmt.Errorf("open the run's tmux window: tmux did not report the new pane")
}

// tmuxSequence joins commands into one tmux argument list. Every argument is
// escaped first, so only the separators added here end a command.
func tmuxSequence(commands ...[]string) []string {
	var args []string
	for i, command := range commands {
		if i > 0 {
			args = append(args, ";")
		}
		for _, arg := range command {
			args = append(args, tmuxLiteral(arg))
		}
	}
	return args
}

type paneState struct {
	Dead       bool
	ExitCode   int
	Signal     int
	PID        int32
	Command    string
	WindowName string
}

var errPaneGone = errors.New("the run's tmux pane is gone")

// pane reads a run's pane, checking that it is still the run's.
func (t tmux) pane(ctx context.Context, paneID, runID string) (paneState, error) {
	// window_name goes last: an agent can rename its window, tabs and all.
	out, err := t.run(ctx, "display-message", "-p", "-t", paneID, "#{pane_dead}\t#{pane_dead_status}\t#{pane_dead_signal}\t#{pane_pid}\t#{pane_current_command}\t#{"+runOption+"}\t#{window_name}")
	if err != nil {
		if strings.Contains(err.Error(), "can't find") || strings.Contains(err.Error(), "no server running") || strings.Contains(err.Error(), "error connecting") {
			return paneState{}, errPaneGone
		}
		return paneState{}, err
	}
	fields := strings.SplitN(strings.TrimRight(out, "\r\n"), "\t", 7)
	if len(fields) != 7 || fields[5] != runID {
		return paneState{}, errPaneGone
	}
	state := paneState{Dead: fields[0] == "1", Command: fields[4], WindowName: fields[6]}
	state.ExitCode, _ = strconv.Atoi(fields[1])
	state.Signal, _ = strconv.Atoi(fields[2])
	pid, _ := strconv.ParseInt(fields[3], 10, 32)
	state.PID = int32(pid)
	return state, nil
}

func (t tmux) capture(ctx context.Context, paneID string, lines int) (string, error) {
	return t.run(ctx, "capture-pane", "-p", "-J", "-S", "-"+strconv.Itoa(lines), "-t", paneID)
}

// visible captures only what is on screen, for the agent detector.
func (t tmux) visible(ctx context.Context, paneID string) (string, error) {
	out, err := t.run(ctx, "capture-pane", "-p", "-t", paneID)
	return strings.ReplaceAll(out, "\r\n", "\n"), err
}

// close removes every window tagged with the run, wherever it is.
func (t tmux) close(ctx context.Context, runID string) error {
	out, err := t.run(ctx, "list-windows", "-a", "-F", "#{window_id}\t#{"+runOption+"}")
	if err != nil {
		if strings.Contains(err.Error(), "no server running") || strings.Contains(err.Error(), "error connecting") {
			return nil
		}
		return err
	}
	for _, line := range strings.Split(out, "\n") {
		window, tag, ok := strings.Cut(strings.TrimRight(line, "\r"), "\t")
		if ok && tag == runID {
			if _, err := t.run(ctx, "kill-window", "-t", window); err != nil && !strings.Contains(err.Error(), "can't find") {
				return err
			}
		}
	}
	return nil
}

// hasSession reports whether a session with this exact name exists.
func (t tmux) hasSession(ctx context.Context, name string) bool {
	_, err := t.run(ctx, "has-session", "-t", "="+name)
	return err == nil
}

// tmuxLiteral keeps an argument that ends in a semicolon from being read as
// the end of a tmux command. tmux drops one backslash before a final
// semicolon, so an argument already ending in \; needs another.
func tmuxLiteral(arg string) string {
	if strings.HasSuffix(arg, ";") {
		return arg[:len(arg)-1] + `\;`
	}
	return arg
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'"'"'`) + "'"
}

func shellWords(words []string) string {
	quoted := make([]string, len(words))
	for i, word := range words {
		quoted[i] = shellQuote(word)
	}
	return strings.Join(quoted, " ")
}

// launcher runs the harness in its directory. exec replaces the shell, so
// the pane's foreground process is the agent itself, which op's agent
// detector recognizes, and tmux records the agent's own exit status.
func launcher(dir, path string, argv []string) string {
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	// The agent must not inherit op's own credentials, or it could start
	// more runs.
	fmt.Fprintf(&b, "unset %s\n", strings.Join(scrubbedEnv, " "))
	fmt.Fprintf(&b, "PATH=%s; export PATH\n", shellQuote(path))
	fmt.Fprintf(&b, "cd %s || exit 1\n", shellQuote(dir))
	fmt.Fprintf(&b, "exec %s\n", shellWords(argv))
	return b.String()
}

// harnessArgv builds a tmux-hosted harness's command line.
func harnessArgv(harness, bin, model, sessionID, prompt string, addDirs []string) []string {
	args := []string{bin}
	switch harness {
	case Claude:
		if model != "" {
			args = append(args, "--model", model)
		}
		if sessionID != "" {
			args = append(args, "--session-id", sessionID)
		}
		for _, dir := range addDirs {
			args = append(args, "--add-dir", dir)
		}
	case Codex:
		if model != "" {
			args = append(args, "--model", model)
		}
	}
	return append(args, "--", prompt)
}
