// Package rex drives a running Rex server through its CLI.
//
// Rex keeps terminals in sessions on a local server and shows them in its own
// app. On WSL the CLI is rex.exe: the Windows server owns the sessions, and
// WSL interop reaches it the same way op reaches Herdr.
package rex

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/moutansos/op/internal/domain"
)

const terminalFlavor = "com.superlogical.terminal.shell"

//go:embed snapshot.lua
var snapshotScript string

var errNotInstalled = errors.New("rex executable was not found")

// Client runs the Rex CLI against the local server.
type Client struct {
	// RunCommand overrides process execution, used in tests.
	RunCommand func(ctx context.Context, args []string, stdin string) (stdout []byte, stderr []byte, err error)
}

// Session is one Rex session.
type Session struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	// Attached reports whether a Rex app is connected to the session. The app
	// connects to every session, and Rex does not say which one it shows.
	Attached bool         `json:"attached"`
	Windows  list[Window] `json:"windows"`
}

// Window is one window of a session, which the Rex app shows as a tab.
type Window struct {
	ID     string     `json:"id"`
	Label  string     `json:"label"`
	Active bool       `json:"active"`
	Panes  list[Pane] `json:"panes"`
}

// Pane is one terminal block. Process, Records, and Screen are only read for
// a detailed listing.
type Pane struct {
	ID     string `json:"id"`
	Label  string `json:"label"`
	Active bool   `json:"active"`
	// Remote reports whether the terminal runs on another of the server's hosts.
	Remote  bool         `json:"remote"`
	Process Processes    `json:"process"`
	Records list[Record] `json:"records"`
	Screen  string       `json:"screen"`
}

// Processes describes what runs in a terminal. Child is the program the
// terminal started, usually a shell, and Ancestors lead from Foreground to it.
type Processes struct {
	Child      Process       `json:"child"`
	Foreground Process       `json:"foreground"`
	Ancestors  list[Process] `json:"ancestors"`
}

type Process struct {
	PID   int32  `json:"pid"`
	Name  string `json:"name"`
	Argv0 string `json:"argv0"`
	Cwd   string `json:"cwd"`
}

// Record is a status a program reported about itself. See
// https://www.superlogical.com/rex/docs/build/program-status.
type Record struct {
	State     string    `json:"state"`
	Kind      string    `json:"kind"`
	App       string    `json:"effective_app"`
	Title     string    `json:"title"`
	Message   string    `json:"msg"`
	UpdatedAt time.Time `json:"updated_at"`
}

// list decodes a Lua table, which Rex prints as {} instead of [] when empty.
type list[T any] []T

func (l *list[T]) UnmarshalJSON(data []byte) error {
	if bytes.Equal(bytes.Join(bytes.Fields(data), nil), []byte("{}")) {
		*l = nil
		return nil
	}
	var items []T
	if err := json.Unmarshal(data, &items); err != nil {
		return err
	}
	*l = items
	return nil
}

// Sessions lists every session. It never starts a Rex server.
func (c Client) Sessions(ctx context.Context, details bool) ([]Session, error) {
	args := []string{"--autostart=false", "do", "--json"}
	if details {
		args = append(args, "--args", `{"details":true}`)
	}
	var decoded struct {
		Sessions list[Session] `json:"sessions"`
	}
	if err := c.call(ctx, &decoded, snapshotScript, append(args, "-")...); err != nil {
		return nil, err
	}
	return decoded.Sessions, nil
}

// newWindow describes a window with one terminal that starts in Directory and
// types Command into its shell.
type newWindow struct {
	Label     string
	PaneLabel string
	Directory string
	Command   string
}

func (w newWindow) layout() map[string]any {
	return map[string]any{"block": map[string]any{
		"flavor": terminalFlavor,
		"label":  w.PaneLabel,
		"options": map[string]any{
			"cwd":           w.Directory,
			"initial_input": w.Command + "\r",
		},
	}}
}

func (w newWindow) created(id string, blockIDs []string) (Window, error) {
	if id == "" || len(blockIDs) == 0 {
		return Window{}, errors.New("rex created no terminal")
	}
	return Window{ID: id, Label: w.Label, Panes: list[Pane]{{ID: blockIDs[0], Label: w.PaneLabel, Active: true}}}, nil
}

// CreateSession creates a session with one window. It starts the Rex server
// when needed.
func (c Client) CreateSession(ctx context.Context, label string, window newWindow) (Session, error) {
	var decoded struct {
		SessionID string `json:"session_id"`
		Windows   []struct {
			ID       string   `json:"window_id"`
			BlockIDs []string `json:"block_ids"`
		} `json:"initial_windows"`
	}
	if err := c.api(ctx, &decoded, "session.create", map[string]any{
		"label":           label,
		"initial_windows": []any{map[string]any{"window_label": window.Label, "layout": window.layout()}},
	}); err != nil {
		return Session{}, err
	}
	if decoded.SessionID == "" || len(decoded.Windows) == 0 {
		return Session{}, errors.New("rex created no session")
	}
	created, err := window.created(decoded.Windows[0].ID, decoded.Windows[0].BlockIDs)
	if err != nil {
		return Session{}, err
	}
	created.Active = true
	return Session{ID: decoded.SessionID, Label: label, Windows: list[Window]{created}}, nil
}

// CreateWindow adds a window to a session. focus makes it the active one.
func (c Client) CreateWindow(ctx context.Context, sessionID string, window newWindow, focus bool) (Window, error) {
	var decoded struct {
		ID       string   `json:"window_id"`
		BlockIDs []string `json:"block_ids"`
	}
	if err := c.api(ctx, &decoded, "session.new_window", map[string]any{
		"session_id": sessionID, "window_label": window.Label, "layout": window.layout(), "focus": focus,
	}); err != nil {
		return Window{}, err
	}
	created, err := window.created(decoded.ID, decoded.BlockIDs)
	created.Active = focus
	return created, err
}

// FocusPane makes a terminal the focused one of its session and its window the
// active one.
func (c Client) FocusPane(ctx context.Context, sessionID, paneID string) error {
	return c.api(ctx, nil, "session.focus_block", map[string]any{"session_id": sessionID, "block_id": paneID})
}

// Show switches the Rex app to a window. The app refuses unless its Remote
// Control setting is on.
func (c Client) Show(ctx context.Context, sessionID, windowID string) error {
	return c.call(ctx, nil, "", "--autostart=false", "do", "session.select", "session_id="+sessionID, "window_id="+windowID)
}

func (c Client) api(ctx context.Context, into any, method string, arguments map[string]any) error {
	request, err := json.Marshal(arguments)
	if err != nil {
		return err
	}
	return c.call(ctx, into, string(request), "api", "call", method, "-")
}

func (c Client) call(ctx context.Context, into any, stdin string, args ...string) error {
	run := c.RunCommand
	if run == nil {
		run = runExecutable
	}
	stdout, stderr, err := run(ctx, args, stdin)
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	if err != nil {
		if detail := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(stderr)), "Error:")); detail != "" {
			return errors.New(detail)
		}
		return err
	}
	if into == nil {
		return nil
	}
	if err := json.Unmarshal(stdout, into); err != nil {
		return fmt.Errorf("decode rex response: %w", err)
	}
	return nil
}

func runExecutable(ctx context.Context, args []string, stdin string) ([]byte, []byte, error) {
	executable, err := findExecutable(ctx)
	if err != nil {
		return nil, nil, err
	}
	var stdout, stderr bytes.Buffer
	command := exec.CommandContext(ctx, executable, args...)
	command.Stdin = strings.NewReader(stdin)
	command.Stdout = &stdout
	command.Stderr = &stderr
	command.WaitDelay = time.Second
	err = command.Run()
	return stdout.Bytes(), stderr.Bytes(), err
}

func notRunning(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no Rex server is running")
}

func dependencyError(op, action string, err error) error {
	if errors.Is(err, errNotInstalled) {
		return domain.ResourceError(domain.ErrorCodeDependency, op, "rex", "rex was not found in PATH or in its Windows install directory", err)
	}
	return domain.NewError(domain.ErrorCodeDependency, op, action, err)
}
