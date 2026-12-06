package herdr

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/moutansos/op/internal/domain"
)

func TestOpenProjectCreatesWorkspaceAndReusesIt(t *testing.T) {
	script := &herdrScript{}
	session := Session{Client: Client{RunCommand: script.run}}
	project := domain.Project{ID: "project-1", Name: "demo", Path: `C:\repos\demo`}

	created, err := session.OpenProject(context.Background(), OpenProjectRequest{
		Project: project, Profile: "herdr", EditorCommand: "nvim .",
	})
	if err != nil {
		t.Fatalf("OpenProject() error = %v", err)
	}
	if created.Reused || created.Mode != domain.ProjectOpenModeHerdr || created.Window.ID != "w1" {
		t.Fatalf("created = %+v", created)
	}
	if want := []string{
		"workspace list",
		"workspace create --cwd C:\\repos\\demo --label demo --no-focus",
		"workspace report-metadata w1 --source op --token op-project=project-1 --token op-profile=herdr",
		"pane run w1:p1 nvim .",
		"workspace focus w1",
	}; !sameCommands(script.commands, want) {
		t.Fatalf("commands = %v\nwant %v", script.commands, want)
	}

	script.commands = nil
	reused, err := session.OpenProject(context.Background(), OpenProjectRequest{
		Project: project, Profile: "herdr", EditorCommand: "nvim .",
	})
	if err != nil {
		t.Fatalf("reuse OpenProject() error = %v", err)
	}
	if !reused.Reused || reused.Window.ID != "w1" {
		t.Fatalf("reused = %+v", reused)
	}
	if want := []string{"workspace list", "pane list --workspace w1", "workspace focus w1"}; !sameCommands(script.commands, want) {
		t.Fatalf("reuse commands = %v", script.commands)
	}
}

func TestOpenProjectRollsBackWhenEditorFails(t *testing.T) {
	script := &herdrScript{fail: "pane run"}
	session := Session{Client: Client{RunCommand: script.run}}
	_, err := session.OpenProject(context.Background(), OpenProjectRequest{
		Project: domain.Project{ID: "project-1", Name: "demo", Path: `C:\repos\demo`}, Profile: "herdr", EditorCommand: "nvim .",
	})
	if err == nil {
		t.Fatal("OpenProject() error = nil, want editor failure")
	}
	if !strings.Contains(script.commands[len(script.commands)-1], "workspace close w1") {
		t.Fatalf("commands = %v, want a rollback close", script.commands)
	}
}

func TestActivityForHerdrStatus(t *testing.T) {
	cases := map[string]domain.AgentActivity{
		"working": domain.AgentActivityWorking,
		"blocked": domain.AgentActivityAwaitingInput,
		"done":    domain.AgentActivityIdle,
		"idle":    domain.AgentActivityIdle,
		"other":   domain.AgentActivityUnknown,
	}
	for status, want := range cases {
		if got := activityFor(status); got != want {
			t.Errorf("activityFor(%q) = %q, want %q", status, got, want)
		}
	}
}

func TestSnapshotListsHerdrAgents(t *testing.T) {
	script := &herdrScript{created: true}
	client := Client{RunCommand: script.run}
	snapshot, agents, err := client.Snapshot(context.Background())
	if err != nil {
		t.Fatalf("Snapshot() error = %v", err)
	}
	if snapshot.Session == nil || len(snapshot.Session.Windows) != 1 || snapshot.Session.Windows[0].Name != "demo" {
		t.Fatalf("snapshot = %+v", snapshot.Session)
	}
	if len(agents) != 1 || agents[0].AgentName != "opencode" || agents[0].Activity != domain.AgentActivityWorking || agents[0].WindowName != "demo" {
		t.Fatalf("agents = %+v", agents)
	}
}

func TestWorkspaceByIDFindsRecordedProject(t *testing.T) {
	script := &herdrScript{created: true}
	client := Client{RunCommand: script.run}
	workspace, found, err := client.WorkspaceByID(context.Background(), "w1")
	if err != nil || !found {
		t.Fatalf("WorkspaceByID() = %+v, %v, %v", workspace, found, err)
	}
	if workspace.ProjectID != "project-1" || workspace.Label != "demo" {
		t.Fatalf("workspace = %+v", workspace)
	}
	if _, found, err := client.WorkspaceByID(context.Background(), "missing"); err != nil || found {
		t.Fatalf("missing workspace found = %v, err = %v", found, err)
	}
}

func TestWindowsPathPassesThrough(t *testing.T) {
	got, err := windowsPath(context.Background(), `C:\repos\demo`)
	if err != nil || got != `C:\repos\demo` {
		t.Fatalf("windowsPath() = %q, %v", got, err)
	}
}

// herdrScript answers the CLI calls OpenProject makes, in Herdr's JSON shape.
type herdrScript struct {
	commands []string
	created  bool
	fail     string
}

func (s *herdrScript) run(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
	command := strings.Join(args, " ")
	s.commands = append(s.commands, command)
	if s.fail != "" && strings.HasPrefix(command, s.fail) {
		return nil, []byte("boom"), errors.New("exit")
	}
	switch {
	case command == "workspace list":
		if !s.created {
			return []byte(`{"result":{"workspaces":[]}}`), nil, nil
		}
		return []byte(`{"result":{"workspaces":[{"workspace_id":"w1","label":"demo","tokens":{"op-project":"project-1","op-profile":"herdr"}}]}}`), nil, nil
	case strings.HasPrefix(command, "workspace create"):
		s.created = true
		return []byte(`{"result":{"workspace":{"workspace_id":"w1","label":"demo"},"root_pane":{"pane_id":"w1:p1"}}}`), nil, nil
	case strings.HasPrefix(command, "pane split"):
		return []byte(`{"result":{"pane":{"pane_id":"w1:p2"}}}`), nil, nil
	case command == "pane list --workspace w1":
		return []byte(`{"result":{"panes":[{"pane_id":"w1:p1"},{"pane_id":"w1:p2"}]}}`), nil, nil
	case command == "agent list":
		return []byte(`{"result":{"agents":[{"pane_id":"w1:p1","workspace_id":"w1","agent":"opencode","agent_status":"working","terminal_title_stripped":"OC | demo"}]}}`), nil, nil
	default:
		return []byte(`{"result":{"type":"ok"}}`), nil, nil
	}
}

func sameCommands(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
