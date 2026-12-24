package rex

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/moutansos/op/internal/agents"
	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/workspace"
)

const (
	demoPane  = "block:00000000-0000-7000-8000-000000000001"
	otherPane = "block:00000000-0000-7000-8000-000000000002"
)

func TestOpenProjectSharesOneSession(t *testing.T) {
	outsideRex(t)
	script := &rexScript{sessions: `{}`}
	backend := newTestBackend(t, script)
	request := workspace.OpenRequest{
		Project: domain.Project{ID: "project-1", Name: "demo", Path: `C:\repos\demo`}, Profile: "nvim", EditorCommand: "nvim .",
	}

	created, err := backend.OpenProject(context.Background(), request)
	if err != nil {
		t.Fatalf("OpenProject() error = %v", err)
	}
	if created.Reused || created.Mode != domain.ProjectOpenModeRex || created.Window.ID != "window:new" || created.Window.Name != "demo" || len(created.Warnings) != 0 {
		t.Fatalf("created = %+v", created)
	}
	if want := []string{"list", "session.create", "session.select session_id=session:new window_id=window:new"}; !equal(script.calls, want) {
		t.Fatalf("calls = %v, want %v", script.calls, want)
	}
	var session struct {
		Label   string       `json:"label"`
		Windows []sentWindow `json:"initial_windows"`
	}
	if err := json.Unmarshal([]byte(script.created), &session); err != nil {
		t.Fatal(err)
	}
	if session.Label != "code" || len(session.Windows) != 1 {
		t.Fatalf("created request = %s", script.created)
	}
	session.Windows[0].check(t, "demo", "op:project-1:nvim")

	script.calls, script.sessions = nil, demoSessions
	reused, err := backend.OpenProject(context.Background(), request)
	if err != nil {
		t.Fatalf("reuse OpenProject() error = %v", err)
	}
	if !reused.Reused || reused.Window.ID != "window:demo" || reused.Window.Panes[0].ID != demoPane {
		t.Fatalf("reused = %+v", reused)
	}
	if want := []string{"list", "session.focus_block", "session.select session_id=session:code window_id=window:demo"}; !equal(script.calls, want) {
		t.Fatalf("reuse calls = %v, want %v", script.calls, want)
	}

	script.calls = nil
	request.NewInstance = true
	second, err := backend.OpenProject(context.Background(), request)
	if err != nil || second.Reused || second.Window.Name != "demo-2" {
		t.Fatalf("new instance = %+v, %v", second, err)
	}
	if want := []string{"list", "session.new_window", "session.select session_id=session:code window_id=window:new"}; !equal(script.calls, want) {
		t.Fatalf("new instance calls = %v, want %v", script.calls, want)
	}
	var window sentWindow
	if err := json.Unmarshal([]byte(script.created), &window); err != nil {
		t.Fatal(err)
	}
	if window.SessionID != "session:code" || !window.Focus {
		t.Fatalf("new window request = %s", script.created)
	}
	window.check(t, "demo-2", "op:project-1:nvim")
}

type sentWindow struct {
	SessionID string `json:"session_id"`
	Focus     bool   `json:"focus"`
	Label     string `json:"window_label"`
	Layout    struct {
		Block struct {
			Label   string `json:"label"`
			Options struct {
				Cwd          string `json:"cwd"`
				InitialInput string `json:"initial_input"`
			} `json:"options"`
		} `json:"block"`
	} `json:"layout"`
}

func (w sentWindow) check(t *testing.T, label, tag string) {
	t.Helper()
	block := w.Layout.Block
	if w.Label != label || block.Label != tag || block.Options.Cwd != `C:\repos\demo` || block.Options.InitialInput != "nvim .\r" {
		t.Fatalf("window request = %+v", w)
	}
}

func TestOpenProjectSwitchesTheAppOnlyFromAnotherSession(t *testing.T) {
	request := workspace.OpenRequest{
		Project: domain.Project{ID: "project-1", Name: "demo", Path: `C:\repos\demo`}, Profile: "nvim", EditorCommand: "nvim .",
	}
	for name, test := range map[string]struct {
		terminal string
		sessions string
		warns    bool
	}{
		"inside the managed session": {terminal: demoPane, sessions: twoSessions},
		"inside another session":     {terminal: otherPane, sessions: twoSessions, warns: true},
		"outside rex":                {sessions: twoSessions, warns: true},
		"only one session":           {sessions: demoSessions},
	} {
		t.Run(name, func(t *testing.T) {
			outsideRex(t)
			t.Setenv("REX_BLOCK", test.terminal)
			script := &rexScript{sessions: test.sessions, fail: "session.select", failure: "Error: Rex is not accepting actions."}
			result, err := newTestBackend(t, script).OpenProject(context.Background(), request)
			if err != nil || !result.Reused {
				t.Fatalf("OpenProject() = %+v, %v", result, err)
			}
			if (len(result.Warnings) != 0) != test.warns {
				t.Fatalf("warnings = %q", result.Warnings)
			}
			if test.warns && result.Warnings[0] != "rex did not switch to session code: Rex is not accepting actions." {
				t.Fatalf("warnings = %q", result.Warnings)
			}
		})
	}
}

func TestOpenProjectStartsAServerThatIsNotRunning(t *testing.T) {
	outsideRex(t)
	script := &rexScript{fail: "list", failure: "Error: no Rex server is running at pipe, and autostart is disabled"}
	result, err := newTestBackend(t, script).OpenProject(context.Background(), workspace.OpenRequest{
		Project: domain.Project{ID: "project-1", Name: "demo", Path: `C:\repos\demo`}, Profile: "nvim", EditorCommand: "nvim .", DeferFocus: true,
	})
	if err != nil || result.Window.ID != "window:new" {
		t.Fatalf("OpenProject() = %+v, %v", result, err)
	}
	if want := []string{"list", "session.create"}; !equal(script.calls, want) {
		t.Fatalf("calls = %v, want %v", script.calls, want)
	}
}

func TestEnsureDashboardRunsOnceInTheManagedSession(t *testing.T) {
	script := &rexScript{sessions: demoSessions}
	backend := newTestBackend(t, script)
	if err := backend.EnsureDashboard(context.Background(), `C:\repos`, "op dashboard"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"list", "session.new_window"}; !equal(script.calls, want) {
		t.Fatalf("calls = %v, want %v", script.calls, want)
	}
	if !strings.Contains(script.created, `"label":"op-dashboard"`) || !strings.Contains(script.created, `"focus":false`) {
		t.Fatalf("created request = %s", script.created)
	}
	script.calls = nil
	script.sessions = strings.Replace(demoSessions, "op:project-1:nvim", "op-dashboard", 1)
	if err := backend.EnsureDashboard(context.Background(), `C:\repos`, "op dashboard"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"list"}; !equal(script.calls, want) {
		t.Fatalf("calls = %v, want %v", script.calls, want)
	}
}

func TestOpenProjectStartsTheSessionWithTheDashboard(t *testing.T) {
	outsideRex(t)
	request := workspace.OpenRequest{
		Project: domain.Project{ID: "project-1", Name: "demo", Path: `C:\repos\demo`}, Profile: "nvim", EditorCommand: "nvim .",
		DashboardDirectory: `C:\repos`, DashboardCommand: "op dashboard",
	}
	started := `{"sessions":[{"id":"session:new","label":"code","windows":[{"id":"window:op","label":"op","active":true,"panes":[{"id":"` + otherPane + `","label":"op-dashboard"}]}]}]}`
	script := &rexScript{sessions: `{}`, afterCreate: started}
	result, err := newTestBackend(t, script).OpenProject(context.Background(), request)
	if err != nil || result.Reused || result.Window.Name != "demo" || len(result.Warnings) != 0 {
		t.Fatalf("OpenProject() = %+v, %v", result, err)
	}
	want := []string{"list", "list", "session.create", "list", "session.new_window", "session.select session_id=session:new window_id=window:new"}
	if !equal(script.calls, want) {
		t.Fatalf("calls = %v, want %v", script.calls, want)
	}
	if !strings.Contains(script.createdSession, `"label":"op-dashboard"`) || !strings.Contains(script.createdSession, `"initial_input":"op dashboard\r"`) {
		t.Fatalf("created session = %s", script.createdSession)
	}

	script = &rexScript{sessions: demoSessions}
	request.NewInstance = true
	if _, err := newTestBackend(t, script).OpenProject(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	if script.createdSession != "" || strings.Contains(script.created, "op-dashboard") {
		t.Fatalf("a running session got another dashboard: %v", script.calls)
	}
}

func TestSelectPaneFailsWhenRexWillNotSwitch(t *testing.T) {
	outsideRex(t)
	script := &rexScript{sessions: demoSessions, fail: "session.select", failure: "Error: refused"}
	backend := newTestBackend(t, script)
	selected, err := backend.SelectPane(context.Background(), demoPane)
	if err != nil || selected.Window.Name != "demo" || selected.Pane.ID != demoPane {
		t.Fatalf("only session: SelectPane() = %+v, %v", selected, err)
	}
	if want := []string{"list", "session.focus_block", "session.select session_id=session:code window_id=window:demo"}; !equal(script.calls, want) {
		t.Fatalf("calls = %v, want %v", script.calls, want)
	}
	if _, err := backend.SelectPane(context.Background(), otherPane); !domain.IsCode(err, domain.ErrorCodeNotFound) {
		t.Fatalf("missing SelectPane() error = %v", err)
	}
	script.sessions = twoSessions
	if _, err := backend.SelectPane(context.Background(), demoPane); !domain.IsCode(err, domain.ErrorCodeDependency) {
		t.Fatalf("two sessions: SelectPane() error = %v", err)
	}
}

func TestCurrentProjectIgnoresTmuxStartedFromRex(t *testing.T) {
	outsideRex(t)
	backend := newTestBackend(t, &rexScript{sessions: twoSessions})
	t.Setenv("REX_BLOCK", demoPane)
	current, found := backend.CurrentProject(context.Background())
	if !found || current.ProjectID != "project-1" || current.Name != "demo" {
		t.Fatalf("CurrentProject() = %+v, %v", current, found)
	}
	t.Setenv("REX_BLOCK", otherPane)
	if current, found = backend.CurrentProject(context.Background()); !found || current.ProjectID != "" || current.Name != "dawn-tundra" {
		t.Fatalf("unnamed window: CurrentProject() = %+v, %v", current, found)
	}
	t.Setenv("TMUX", "/tmp/tmux-1000/default,1,0")
	if _, found := backend.CurrentProject(context.Background()); found {
		t.Fatal("CurrentProject() found a Rex window inside tmux")
	}
}

func TestSnapshotListsTheManagedSessionFirst(t *testing.T) {
	sessions, _, err := newTestBackend(t, &rexScript{sessions: twoSessions}).Snapshot(context.Background())
	if err != nil || len(sessions) != 2 {
		t.Fatalf("Snapshot() = %+v, %v", sessions, err)
	}
	if sessions[0].Name != "code" || sessions[1].Name != "dawn-tundra" || sessions[1].Windows[0].Name != "dawn-tundra" || !sessions[0].Windows[0].Active {
		t.Fatalf("sessions = %+v", sessions)
	}
}

func TestSnapshotReportsAgentStatus(t *testing.T) {
	shell := `{"pid":10,"name":"pwsh.exe"}`
	cases := map[string]struct {
		pane     string
		agent    string
		activity domain.AgentActivity
		detail   string
	}{
		"permission": {
			pane:  `"process":{"child":` + shell + `,"foreground":{"pid":11,"name":"wsl.exe"}},"records":[{"state":"idle","effective_app":"claude-code","updated_at":"2026-01-02T03:04:05Z"},{"id":"a","state":"blocked","kind":"permission","effective_app":"claude-code","msg":"Run make?","updated_at":"2026-01-02T03:04:05Z"}]`,
			agent: "claude", activity: domain.AgentActivityPermissionRequired, detail: "Run make?",
		},
		"record without a program name": {
			pane:  `"process":{"child":` + shell + `,"foreground":{"pid":11,"name":"opencode.exe"}},"records":[{"state":"working","updated_at":"2026-01-02T03:04:05Z"}]`,
			agent: "opencode", activity: domain.AgentActivityWorking,
		},
		"agent running a tool": {
			pane:  `"process":{"child":` + shell + `,"foreground":{"pid":12,"name":"git.exe"},"ancestors":[{"pid":11,"name":"opencode.exe"},` + shell + `]},"records":{},"screen":"esc to interrupt"`,
			agent: "opencode", activity: domain.AgentActivityWorking, detail: "esc to interrupt",
		},
		"status from another program": {
			pane: `"process":{"child":` + shell + `,"foreground":{"pid":11,"name":"cargo.exe"}},"records":[{"state":"working","effective_app":"cargo","updated_at":"2026-01-02T03:04:05Z"}]`,
		},
		"status left by an agent that exited": {
			pane: `"process":{"child":` + shell + `,"foreground":` + shell + `},"records":[{"state":"done","effective_app":"opencode","updated_at":"2026-01-02T03:04:05Z"}]`,
		},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			script := &rexScript{sessions: `{"sessions":[{"id":"session:code","label":"code","attached":true,"windows":[{"id":"window:demo","label":"demo","active":true,"panes":[{"id":"` + demoPane + `","label":"op:project-1:nvim","active":true,` + test.pane + `}]}]}]}`}
			sessions, states, err := newTestBackend(t, script).Snapshot(context.Background())
			if err != nil || len(sessions) != 1 {
				t.Fatalf("Snapshot() = %+v, %v", sessions, err)
			}
			session := sessions[0]
			if session.Mode != domain.ProjectOpenModeRex || !session.Attached || len(session.Windows) != 1 {
				t.Fatalf("session = %+v", session)
			}
			window := session.Windows[0]
			if window.Name != "demo" || window.ProjectID != "project-1" || window.Profile != "nvim" || len(window.Panes) != 1 {
				t.Fatalf("window = %+v", window)
			}
			if test.agent == "" {
				if len(states) != 0 {
					t.Fatalf("agents = %+v, want none", states)
				}
				return
			}
			if len(states) != 1 {
				t.Fatalf("agents = %+v, want one", states)
			}
			state := states[0]
			if state.PaneID != demoPane || state.WindowName != "demo" || state.AgentName != test.agent || state.Activity != test.activity || state.Detail != test.detail {
				t.Fatalf("agent = %+v", state)
			}
		})
	}
}

func TestIsPaneID(t *testing.T) {
	for id, want := range map[string]bool{
		demoPane: true, "%1": false, "w1:p1": false, "block:": false,
		"block:00000000-0000-7000-8000-00000000000/": false,
	} {
		if got := IsPaneID(id); got != want {
			t.Errorf("IsPaneID(%q) = %v, want %v", id, got, want)
		}
	}
}

const (
	demoSession  = `{"id":"session:code","label":"code","attached":true,"windows":[{"id":"window:demo","label":"demo","active":true,"panes":[{"id":"` + demoPane + `","label":"op:project-1:nvim"}]}]}`
	demoSessions = `{"sessions":[` + demoSession + `]}`
	twoSessions  = `{"sessions":[{"id":"session:other","label":"dawn-tundra","attached":true,"windows":[{"id":"window:0000abcd1234","label":"Window abcd1234","active":true,"panes":[{"id":"` + otherPane + `","label":"shell"}]}]},` + demoSession + `]}`
)

func outsideRex(t *testing.T) {
	t.Helper()
	t.Setenv("TMUX", "")
	t.Setenv("REX_BLOCK", "")
}

func newTestBackend(t *testing.T, script *rexScript) *Backend {
	t.Helper()
	detector, err := agents.New(agents.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return New(Client{RunCommand: script.run}, "code", detector)
}

func equal(got, want []string) bool {
	return strings.Join(got, "\n") == strings.Join(want, "\n")
}

// rexScript answers the CLI calls the backend makes.
type rexScript struct {
	calls    []string
	sessions string
	created  string
	// afterCreate replaces sessions once a session has been created.
	afterCreate    string
	createdSession string
	fail           string
	failure        string
}

func (s *rexScript) run(_ context.Context, args []string, stdin string) ([]byte, []byte, error) {
	call := strings.Join(args, " ")
	switch {
	case strings.Contains(call, "session.create"):
		call = "session.create"
	case strings.Contains(call, "session.new_window"):
		call = "session.new_window"
	case strings.Contains(call, "session.focus_block"):
		call = "session.focus_block"
	case strings.Contains(call, "session.select"):
		call = strings.TrimPrefix(call, "--autostart=false do ")
	default:
		call = "list"
	}
	s.calls = append(s.calls, call)
	if s.fail != "" && strings.HasPrefix(call, s.fail) {
		return nil, []byte(s.failure), errors.New("exit status 1")
	}
	switch call {
	case "session.create":
		s.created, s.createdSession = stdin, stdin
		if s.afterCreate != "" {
			s.sessions = s.afterCreate
		}
		return []byte(`{"session_id":"session:new","initial_windows":[{"window_id":"window:new","block_ids":["` + otherPane + `"]}]}`), nil, nil
	case "session.new_window":
		s.created = stdin
		return []byte(`{"window_id":"window:new","block_ids":["` + otherPane + `"],"revision":2}`), nil, nil
	case "list":
		return []byte(s.sessions), nil, nil
	default:
		return []byte(`{}`), nil, nil
	}
}
