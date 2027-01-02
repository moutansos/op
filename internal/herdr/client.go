// Package herdr drives a running Herdr session through its CLI.
//
// Herdr's CLI prints the same JSON the socket API returns, so op never speaks
// the socket protocol itself. On WSL that CLI is herdr.exe: the Windows Herdr
// server owns the session, and WSL interop reaches it the same way op reaches
// Git for Windows.
package herdr

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/moutansos/op/internal/domain"
)

const (
	// DefaultExecutable is Herdr for Windows as reached through WSL interop.
	DefaultExecutable = "herdr.exe"

	tokenProject   = "op-project"
	tokenProfile   = "op-profile"
	metadataSource = "op"
)

// Workspace is one Herdr workspace and the panes op cares about.
type Workspace struct {
	ID         string
	Label      string
	Focused    bool
	ProjectID  string
	Profile    string
	EditorPane string
	ShellPane  string
}

// Client runs one Herdr executable.
type Client struct {
	// Executable is the herdr binary. Empty uses DefaultExecutable.
	Executable string
	// Session selects a named Herdr session. Empty uses Herdr's default.
	Session string
	// RunCommand overrides process execution, used in tests.
	RunCommand func(ctx context.Context, name string, args []string) (stdout []byte, stderr []byte, err error)
}

type envelope struct {
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// apiError is a failure Herdr itself reported.
type apiError struct{ code, message string }

func (e *apiError) Error() string { return "herdr " + e.code + ": " + e.message }

type workspaceRecord struct {
	ID      string            `json:"workspace_id"`
	Label   string            `json:"label"`
	Focused bool              `json:"focused"`
	Tokens  map[string]string `json:"tokens"`
}

type paneRecord struct {
	ID          string `json:"pane_id"`
	TabID       string `json:"tab_id"`
	WorkspaceID string `json:"workspace_id"`
	Focused     bool   `json:"focused"`
}

func (c Client) executable() string {
	if c.Executable != "" {
		return c.Executable
	}
	return DefaultExecutable
}

// ListWorkspaces returns every workspace in the session, including ones op
// did not create. Tokens recorded by op are copied onto the result.
func (c Client) ListWorkspaces(ctx context.Context) ([]Workspace, error) {
	var decoded struct {
		Workspaces []workspaceRecord `json:"workspaces"`
	}
	if err := c.call(ctx, &decoded, "workspace", "list"); err != nil {
		return nil, err
	}
	workspaces := make([]Workspace, 0, len(decoded.Workspaces))
	for _, record := range decoded.Workspaces {
		workspaces = append(workspaces, Workspace{
			ID: record.ID, Label: record.Label, Focused: record.Focused,
			ProjectID: record.Tokens[tokenProject], Profile: record.Tokens[tokenProfile],
		})
	}
	return workspaces, nil
}

// WorkspaceByID returns the workspace with id. The second result is false when
// no workspace has that id, which happens for a pane whose workspace was closed.
func (c Client) WorkspaceByID(ctx context.Context, id string) (Workspace, bool, error) {
	if id == "" {
		return Workspace{}, false, nil
	}
	workspaces, err := c.ListWorkspaces(ctx)
	if err != nil {
		return Workspace{}, false, err
	}
	for _, workspace := range workspaces {
		if workspace.ID == id {
			return workspace, true, nil
		}
	}
	return Workspace{}, false, nil
}

// CreateWorkspace opens a workspace rooted at directory and records which
// project and opener it belongs to, so a later open can reuse it.
func (c Client) CreateWorkspace(ctx context.Context, directory, label, projectID, profile string) (Workspace, error) {
	var decoded struct {
		Workspace workspaceRecord `json:"workspace"`
		RootPane  paneRecord      `json:"root_pane"`
	}
	if err := c.call(ctx, &decoded, "workspace", "create", "--cwd", directory, "--label", label, "--no-focus"); err != nil {
		return Workspace{}, err
	}
	workspace := Workspace{
		ID: decoded.Workspace.ID, Label: label, ProjectID: projectID, Profile: profile,
		EditorPane: decoded.RootPane.ID,
	}
	if err := c.call(ctx, nil, "workspace", "report-metadata", workspace.ID,
		"--source", metadataSource, "--token", tokenProject+"="+projectID, "--token", tokenProfile+"="+profile); err != nil {
		return Workspace{}, err
	}
	return workspace, nil
}

// SplitShell splits a shell pane off the bottom of the editor pane.
func (c Client) SplitShell(ctx context.Context, editorPane, directory string) (string, error) {
	var decoded struct {
		Pane paneRecord `json:"pane"`
	}
	if err := c.call(ctx, &decoded, "pane", "split", editorPane, "--direction", "down", "--cwd", directory, "--ratio", "0.75", "--no-focus"); err != nil {
		return "", err
	}
	if decoded.Pane.ID == "" {
		return "", errors.New("herdr pane split returned no pane id")
	}
	return decoded.Pane.ID, nil
}

// Run submits a command to a pane. Herdr appends Enter, so the command runs
// in the pane's shell.
func (c Client) Run(ctx context.Context, paneID, command string) error {
	return c.call(ctx, nil, "pane", "run", paneID, command)
}

// Agent is one agent Herdr is tracking, with the status Herdr computed.
type Agent struct {
	PaneID      string
	WorkspaceID string
	Label       string
	Name        string
	Status      string
	Title       string
	Focused     bool
}

// ListAgents returns the agents Herdr is tracking. Herdr reports blocked,
// working, done, and idle directly, so op does not have to read pane contents.
func (c Client) ListAgents(ctx context.Context) ([]Agent, error) {
	var decoded struct {
		Agents []struct {
			PaneID      string `json:"pane_id"`
			WorkspaceID string `json:"workspace_id"`
			Agent       string `json:"agent"`
			Status      string `json:"agent_status"`
			Title       string `json:"terminal_title_stripped"`
			Focused     bool   `json:"focused"`
		} `json:"agents"`
	}
	if err := c.call(ctx, &decoded, "agent", "list"); err != nil {
		return nil, err
	}
	agents := make([]Agent, 0, len(decoded.Agents))
	for _, agent := range decoded.Agents {
		agents = append(agents, Agent{
			PaneID: agent.PaneID, WorkspaceID: agent.WorkspaceID, Name: agent.Agent,
			Status: agent.Status, Title: agent.Title, Focused: agent.Focused,
		})
	}
	return agents, nil
}

// Focus selects a workspace in the attached Herdr client.
func (c Client) Focus(ctx context.Context, workspaceID string) error {
	return c.call(ctx, nil, "workspace", "focus", workspaceID)
}

// CloseWorkspace removes a workspace, used to roll back one op failed to set up.
func (c Client) CloseWorkspace(ctx context.Context, workspaceID string) error {
	return c.call(ctx, nil, "workspace", "close", workspaceID)
}

// Panes lists the panes of one workspace in Herdr's order, which is creation
// order: the root pane first, then panes split from it.
func (c Client) Panes(ctx context.Context, workspaceID string) ([]string, error) {
	var decoded struct {
		Panes []paneRecord `json:"panes"`
	}
	if err := c.call(ctx, &decoded, "pane", "list", "--workspace", workspaceID); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(decoded.Panes))
	for _, pane := range decoded.Panes {
		ids = append(ids, pane.ID)
	}
	return ids, nil
}

// focusedPane returns the session's focused pane, which has no ID when nothing
// is focused.
func (c Client) focusedPane(ctx context.Context) (paneRecord, error) {
	var decoded struct {
		Panes []paneRecord `json:"panes"`
	}
	if err := c.call(ctx, &decoded, "pane", "list"); err != nil {
		return paneRecord{}, err
	}
	for _, pane := range decoded.Panes {
		if pane.Focused {
			return pane, nil
		}
	}
	return paneRecord{}, nil
}

// PaneExists reports whether the session has a pane with exactly this ID.
func (c Client) PaneExists(ctx context.Context, paneID string) (bool, error) {
	var decoded struct {
		Pane paneRecord `json:"pane"`
	}
	err := c.call(ctx, &decoded, "pane", "get", paneID)
	if paneNotFound(err) {
		return false, nil
	}
	return err == nil && decoded.Pane.ID == paneID, err
}

func paneNotFound(err error) bool {
	var reported *apiError
	return errors.As(err, &reported) && reported.code == "pane_not_found"
}

func (c Client) call(ctx context.Context, into any, args ...string) error {
	if c.Session != "" {
		args = append([]string{"--session", c.Session}, args...)
	}
	var stdout, stderr bytes.Buffer
	var err error
	if c.RunCommand != nil {
		var out, errOut []byte
		out, errOut, err = c.RunCommand(ctx, c.executable(), args)
		stdout.Write(out)
		stderr.Write(errOut)
	} else {
		command := exec.CommandContext(ctx, c.executable(), args...)
		command.Stdout = &stdout
		command.Stderr = &stderr
		err = command.Run()
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return ctxErr
	}
	output := bytes.TrimSpace(stdout.Bytes())
	if len(output) == 0 {
		if err != nil {
			// Herdr reports its own failures on stderr.
			var failed envelope
			if json.Unmarshal(stderr.Bytes(), &failed) == nil && failed.Error != nil {
				return &apiError{failed.Error.Code, failed.Error.Message}
			}
			return cliError(err, stderr.String())
		}
		return nil
	}
	var decoded envelope
	if jsonErr := json.Unmarshal(output, &decoded); jsonErr != nil {
		if err != nil {
			return cliError(err, firstText(stderr.String(), string(output)))
		}
		return fmt.Errorf("decode herdr response: %w", jsonErr)
	}
	if decoded.Error != nil {
		return &apiError{decoded.Error.Code, decoded.Error.Message}
	}
	if err != nil {
		return cliError(err, stderr.String())
	}
	if into != nil && len(decoded.Result) > 0 {
		if jsonErr := json.Unmarshal(decoded.Result, into); jsonErr != nil {
			return fmt.Errorf("decode herdr result: %w", jsonErr)
		}
	}
	return nil
}

func cliError(err error, detail string) error {
	detail = strings.TrimSpace(detail)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if detail == "" {
			return fmt.Errorf("herdr exited with status %d", exitErr.ExitCode())
		}
		return fmt.Errorf("herdr exited with status %d: %s", exitErr.ExitCode(), detail)
	}
	if detail != "" {
		return fmt.Errorf("%w: %s", err, detail)
	}
	return err
}

func firstText(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return value
		}
	}
	return ""
}

// Unavailable wraps an error from a missing or unreachable Herdr so callers
// can report it as a dependency failure.
func Unavailable(err error) bool {
	var pathErr *exec.Error
	return errors.As(err, &pathErr)
}

// DependencyError reports a Herdr failure with op's dependency error code.
func DependencyError(op, action string, err error) error {
	if Unavailable(err) {
		return domain.ResourceError(domain.ErrorCodeDependency, op, DefaultExecutable, "herdr executable was not found in PATH", err)
	}
	return domain.NewError(domain.ErrorCodeDependency, op, action, err)
}
