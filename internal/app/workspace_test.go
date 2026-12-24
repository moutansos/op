package app_test

import (
	"context"
	"errors"
	"testing"

	"github.com/moutansos/op/internal/app"
	"github.com/moutansos/op/internal/config"
	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/workspace"
)

func TestOpenProjectUsesTheWorkspaceBackendOfItsOpener(t *testing.T) {
	catalog := newFakeCatalog()
	project := domain.Project{ID: "p1", Name: "demo", Path: "/repos/demo", Kind: domain.ProjectKindRepository}
	catalog.byID[project.ID] = project
	tmux := &fakeTmux{}
	herdr := &fakeWorkspace{mode: domain.ProjectOpenModeHerdr}
	rex := &fakeWorkspace{mode: domain.ProjectOpenModeRex, dashboardErr: errors.New("busy"), warnings: []string{"not shown"}}
	service := newTestService(t, rexConfig(), withWorkspaces(catalog, tmux, &fakeStats{}, herdr, rex))

	result, err := service.OpenProject(context.Background(), domain.OpenProjectRequest{ProjectID: project.ID, NewInstance: true, DeferSelection: true})
	if err != nil {
		t.Fatalf("OpenProject() error = %v", err)
	}
	if result.Mode != domain.ProjectOpenModeRex || len(result.Warnings) != 2 || result.Warnings[0] != "rex dashboard was not started: busy" || result.Warnings[1] != "not shown" {
		t.Fatalf("result = %+v", result)
	}
	if len(rex.opened) != 1 || rex.opened[0].Project.ID != project.ID || !rex.opened[0].NewInstance || !rex.opened[0].DeferFocus || rex.opened[0].DashboardCommand != "op dashboard" || rex.dashboards != 1 {
		t.Fatalf("rex opened = %+v, dashboards = %d", rex.opened, rex.dashboards)
	}
	if len(herdr.opened) != 0 || len(tmux.openRequests) != 0 || tmux.ensureCalls != 0 {
		t.Fatal("opening in Rex also used another multiplexer")
	}
}

func TestSelectPaneUsesTheBackendThatOwnsIt(t *testing.T) {
	tmux := &fakeTmux{}
	rex := &fakeWorkspace{mode: domain.ProjectOpenModeRex}
	service := newTestService(t, testConfig(), withWorkspaces(newFakeCatalog(), tmux, &fakeStats{}, rex))
	for _, paneID := range []string{"rex-pane", "%1"} {
		if _, err := service.SelectPane(context.Background(), domain.SelectPaneRequest{PaneID: paneID}); err != nil {
			t.Fatalf("SelectPane(%q) error = %v", paneID, err)
		}
	}
	if len(rex.selected) != 1 || rex.selected[0] != "rex-pane" || tmux.selectPaneID != "%1" {
		t.Fatalf("rex selected %v, tmux selected %q", rex.selected, tmux.selectPaneID)
	}
}

func TestSnapshotMergesEveryMultiplexer(t *testing.T) {
	agent := domain.PaneAgentState{PaneID: "rex-pane", AgentName: "claude", Activity: domain.AgentActivityWorking}
	rex := &fakeWorkspace{mode: domain.ProjectOpenModeRex, agents: []domain.PaneAgentState{agent}}
	stopped := &fakeWorkspace{mode: domain.ProjectOpenModeHerdr, snapshotErr: errors.New("not running")}
	tmux := &fakeTmux{snapshot: domain.TmuxSnapshot{Session: &domain.TmuxSession{ID: "$1", Name: "code"}}}
	collector := &fakeStats{result: domain.StatsSnapshot{AgentsError: "unavailable", Agents: []domain.PaneAgentState{{PaneID: "%1"}}}}
	service := newTestService(t, testConfig(), withWorkspaces(newFakeCatalog(), tmux, collector, stopped, rex))

	snapshot, err := service.GetTmuxSnapshot(context.Background())
	if err != nil || snapshot.Session.Name != "code" || len(snapshot.Workspaces) != 1 || snapshot.Workspaces[0].Mode != domain.ProjectOpenModeRex {
		t.Fatalf("GetTmuxSnapshot() = %+v, %v", snapshot, err)
	}
	stats, err := service.GetStatsSnapshot(context.Background())
	if err != nil || len(stats.Agents) != 2 || stats.Agents[1] != agent || stats.AgentsError != "" {
		t.Fatalf("GetStatsSnapshot() = %+v, %v", stats, err)
	}
	if rex.snapshots != 2 || len(collector.input.Workspaces) != 1 {
		t.Fatalf("rex snapshots = %d, stats input = %+v", rex.snapshots, collector.input)
	}

	tmux.snapshot = domain.TmuxSnapshot{}
	snapshot, err = service.GetTmuxSnapshot(context.Background())
	if err != nil || snapshot.Session == nil || snapshot.Session.Mode != domain.ProjectOpenModeRex || len(snapshot.Workspaces) != 0 {
		t.Fatalf("without tmux: GetTmuxSnapshot() = %+v, %v", snapshot, err)
	}
}

func TestSnapshotNeedsTmuxOnlyWhenProjectsOpenThere(t *testing.T) {
	for name, test := range map[string]struct {
		config config.Config
		fails  bool
	}{
		"tmux opener": {config: testConfig(), fails: true},
		"rex opener":  {config: rexConfig()},
	} {
		t.Run(name, func(t *testing.T) {
			tmux := &fakeTmux{snapshotErr: errors.New("tmux is not installed")}
			rex := &fakeWorkspace{mode: domain.ProjectOpenModeRex}
			service := newTestService(t, test.config, withWorkspaces(newFakeCatalog(), tmux, &fakeStats{}, rex))
			snapshot, err := service.GetTmuxSnapshot(context.Background())
			if (err != nil) != test.fails {
				t.Fatalf("GetTmuxSnapshot() = %+v, %v", snapshot, err)
			}
		})
	}
}

func TestResolveCurrentProjectFromWorkspace(t *testing.T) {
	catalog := newFakeCatalog()
	tagged := domain.Project{ID: "tagged", Name: "tagged-project"}
	named := domain.Project{ID: "named", Name: "named-project"}
	catalog.byID[tagged.ID], catalog.byName[named.Name] = tagged, named
	tmux := &fakeTmux{currentName: named.Name, currentNameFound: true}
	rex := &fakeWorkspace{mode: domain.ProjectOpenModeRex, inside: true}
	service := newTestService(t, testConfig(), withWorkspaces(catalog, tmux, &fakeStats{}, rex))
	t.Setenv("TMUX", "")

	for _, test := range []struct {
		current workspace.Current
		want    string
	}{
		{current: workspace.Current{ProjectID: tagged.ID, Name: named.Name}, want: tagged.ID},
		{current: workspace.Current{Name: named.Name}, want: named.ID},
		{current: workspace.Current{ProjectID: "removed", Name: "dawn-tundra"}},
	} {
		rex.current = test.current
		project, found, err := service.ResolveCurrentProject(context.Background())
		if err != nil || found != (test.want != "") || project.ID != test.want {
			t.Errorf("ResolveCurrentProject(%+v) = %+v, %v, %v", test.current, project, found, err)
		}
	}
	if tmux.currentNameCalls != 0 {
		t.Fatal("a Rex terminal outside tmux consulted tmux")
	}
}

func rexConfig() config.Config {
	cfg := testConfig()
	cfg.ProjectOpeners[0].Mode = domain.ProjectOpenModeRex
	return cfg
}

func withWorkspaces(catalog app.Catalog, tmux app.TmuxManager, stats app.StatsCollector, backends ...workspace.Backend) app.Dependencies {
	result := dependencies(catalog, &fakeRepository{}, &fakeLauncher{}, tmux, stats)
	result.Workspaces = backends
	return result
}

type fakeWorkspace struct {
	mode         domain.ProjectOpenMode
	opened       []workspace.OpenRequest
	warnings     []string
	dashboards   int
	dashboardErr error
	selected     []string
	agents       []domain.PaneAgentState
	snapshots    int
	snapshotErr  error
	current      workspace.Current
	inside       bool
}

func (f *fakeWorkspace) Mode() domain.ProjectOpenMode { return f.mode }

func (f *fakeWorkspace) OpenProject(_ context.Context, request workspace.OpenRequest) (domain.OpenProjectResult, error) {
	f.opened = append(f.opened, request)
	return domain.OpenProjectResult{Project: request.Project, Mode: f.mode, Warnings: f.warnings}, nil
}

func (f *fakeWorkspace) EnsureDashboard(context.Context, string, string) error {
	f.dashboards++
	return f.dashboardErr
}

func (f *fakeWorkspace) OwnsPane(paneID string) bool { return paneID == string(f.mode)+"-pane" }

func (f *fakeWorkspace) SelectPane(_ context.Context, paneID string) (domain.SelectPaneResult, error) {
	f.selected = append(f.selected, paneID)
	return domain.SelectPaneResult{Pane: domain.TmuxPane{ID: paneID}}, nil
}

func (f *fakeWorkspace) Snapshot(context.Context) ([]domain.TmuxSession, []domain.PaneAgentState, error) {
	f.snapshots++
	return []domain.TmuxSession{{ID: string(f.mode), Name: string(f.mode), Mode: f.mode}}, f.agents, f.snapshotErr
}

func (f *fakeWorkspace) CurrentProject(context.Context) (workspace.Current, bool) {
	return f.current, f.inside
}
