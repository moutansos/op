package tui

import (
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/moutansos/op/internal/domain"
	"github.com/muesli/termenv"
)

func agentsFixture() agentsModel {
	model := agentsModel{Model: Model{haveTmux: true, haveStats: true}}
	model.width, model.height = 80, 24
	model.tmux = domain.TmuxSnapshot{Session: &domain.TmuxSession{
		Name: "code", Attached: true,
		Windows: []domain.TmuxWindow{
			{
				ID: "@1", Index: 1, Name: "notifier", Active: true,
				Panes: []domain.TmuxPane{
					{ID: "%45", Index: 0, CurrentCommand: "zsh"},
					{ID: "%46", Index: 1, CurrentCommand: "claude"},
				},
			},
			{
				ID: "@2", Index: 2, Name: "op",
				Panes: []domain.TmuxPane{
					{ID: "%6", Index: 0, CurrentCommand: "opencode"},
					{ID: "%7", Index: 1, CurrentCommand: "nvim"},
				},
			},
			{
				ID: "@3", Index: 3, Name: "idle",
				Panes: []domain.TmuxPane{{ID: "%8", Index: 0, CurrentCommand: "codex"}},
			},
		},
	}}
	model.stats = domain.StatsSnapshot{Agents: []domain.PaneAgentState{
		{PaneID: "%46", WindowName: "notifier", AgentName: "claude", Activity: domain.AgentActivityWorking, QuietSeconds: 134},
		{PaneID: "%6", WindowName: "op", AgentName: "opencode", Activity: domain.AgentActivityWorking},
		{PaneID: "%7", WindowName: "op", AgentName: "codex", Activity: domain.AgentActivityAwaitingApproval, QuietSeconds: 4, Detail: "Do   you want   to proceed?"},
		{PaneID: "%8", WindowName: "idle", AgentName: "codex", Activity: domain.AgentActivityIdle, QuietSeconds: 90},
	}}
	model.syncLines()
	return model
}

func pressAgentKeys(model agentsModel, keys string) agentsModel {
	for _, r := range keys {
		updated, _ := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
		model = updated.(agentsModel)
	}
	return model
}

func TestAgentsViewRanksAndHidesNonAgents(t *testing.T) {
	model := agentsFixture()
	view := model.View()
	for _, want := range []string{"Agents", "[+] op  2 agents", "[+] notifier  claude", "[+] idle  codex", "● 1 waiting", "◐ working", "○ idle", "space expand/collapse"} {
		if !strings.Contains(view, want) {
			t.Errorf("view missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "zsh") || strings.Contains(view, "nvim") || strings.Contains(view, "%45") {
		t.Fatalf("agents view kept non-agent panes:\n%s", view)
	}
	// Input outranks working, which outranks idle, even when the active window
	// is one of the quieter projects.
	op := strings.Index(view, "op  2 agents")
	notifier := strings.Index(view, "notifier")
	idle := strings.Index(view, "idle  codex")
	if op < 0 || notifier < 0 || idle < 0 || !(op < notifier && notifier < idle) {
		t.Fatalf("rank order:\n%s", view)
	}
	if model.lines[model.cursor].windowID != "@1" {
		t.Fatalf("cursor window = %s, want the active window", model.lines[model.cursor].windowID)
	}
}

func TestAgentsViewStartsOnTheActiveWindowWhenItHasAgents(t *testing.T) {
	model := agentsFixture()
	model.stats.Agents = []domain.PaneAgentState{
		{PaneID: "%46", AgentName: "claude", Activity: domain.AgentActivityIdle, QuietSeconds: 3},
		{PaneID: "%6", AgentName: "opencode", Activity: domain.AgentActivityWorking},
	}
	model.placed = false
	model.syncLines()
	if model.lines[model.cursor].windowID != "@1" {
		t.Fatalf("cursor window = %s, want the active window", model.lines[model.cursor].windowID)
	}
	if !strings.Contains(model.View(), "[+]") || strings.Contains(model.View(), "[-]") {
		t.Fatalf("projects should start folded:\n%s", model.View())
	}
}

func TestAgentsViewSpaceExpandsAndCollapses(t *testing.T) {
	model := agentsFixture()
	model = pressAgentKeys(model, "gg ")
	view := model.View()
	if !strings.Contains(view, "[-] op  2 agents") || !strings.Contains(view, "%7  codex") || !strings.Contains(view, "▲ approve 4s") {
		t.Fatalf("expanded view:\n%s", view)
	}
	if !strings.Contains(view, "↳ Do you want to proceed?") {
		t.Fatalf("approval question missing:\n%s", view)
	}
	if strings.Contains(view, "%45") || strings.Contains(view, "nvim") {
		t.Fatalf("expanded view kept a non-agent:\n%s", view)
	}
	// The approval agent outranks the working one inside the project.
	approve := strings.Index(view, "%7")
	working := strings.Index(view, "%6")
	if approve < 0 || working < 0 || approve > working {
		t.Fatalf("pane order:\n%s", view)
	}
	model = pressAgentKeys(model, "j ")
	if strings.Contains(model.View(), "[-] op") || strings.Contains(model.View(), "%7") {
		t.Fatalf("space on a pane should collapse the project:\n%s", model.View())
	}
}

func TestAgentsViewEnterSelectsFoldedProjectsTopAgent(t *testing.T) {
	service := &fakeService{}
	model := agentsFixture()
	model.service = service
	model.ctx = t.Context()
	model.cancel = func() {}
	model = pressAgentKeys(model, "gg")
	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEnter})
	model = updated.(agentsModel)
	if cmd == nil {
		t.Fatal("enter did not select a pane")
	}
	if _, next := model.Update(cmd()); next == nil {
		t.Fatal("select should quit")
	}
	if service.selectPaneReq.PaneID != "%7" {
		t.Fatalf("selected pane = %s, want the approval agent", service.selectPaneReq.PaneID)
	}
}

func TestAgentsViewVimMotions(t *testing.T) {
	model := agentsFixture()
	model.cursor = 0
	model = pressAgentKeys(model, "j")
	if model.lines[model.cursor].windowID != "@1" {
		t.Fatalf("j landed on %s", model.lines[model.cursor].windowID)
	}
	model = pressAgentKeys(model, "k")
	if model.cursor != 0 {
		t.Fatalf("k cursor = %d", model.cursor)
	}
	model = pressAgentKeys(model, "G")
	if model.cursor != len(model.lines)-1 {
		t.Fatalf("G cursor = %d, want %d", model.cursor, len(model.lines)-1)
	}
	model = pressAgentKeys(model, "gg")
	if model.cursor != 0 {
		t.Fatalf("gg cursor = %d", model.cursor)
	}
	model = pressAgentKeys(model, "2G")
	if model.cursor != 1 {
		t.Fatalf("2G cursor = %d, want line 2", model.cursor)
	}
	model = pressAgentKeys(model, "j")
	model = pressAgentKeys(model, "g")
	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyEsc})
	model = updated.(agentsModel)
	if cmd != nil || model.gPending || model.cursor != 2 {
		t.Fatalf("esc should cancel a pending g, cursor = %d pending = %v cmd = %v", model.cursor, model.gPending, cmd != nil)
	}
	// Counts wrap, like muxplane.
	model.lines = make([]agentLine, 10)
	model.cursor = 0
	model = pressAgentKeys(model, "15k")
	if model.cursor != 5 || model.count != 0 {
		t.Fatalf("15k cursor = %d count = %d, want 5 and 0", model.cursor, model.count)
	}
	view := model.View()
	if !strings.Contains(view, "0") {
		t.Fatal("relative gutter missing")
	}
}

func TestAgentsViewEmptyAndDead(t *testing.T) {
	model := agentsModel{}
	model.width, model.height = 40, 8
	if !strings.Contains(model.View(), "Loading agents...") {
		t.Fatalf("unloaded view = %q", model.View())
	}
	model.haveTmux, model.haveStats = true, true
	if !strings.Contains(model.View(), "No agents discovered") {
		t.Fatalf("empty view = %q", model.View())
	}
	model.tmux = domain.TmuxSnapshot{Session: &domain.TmuxSession{Windows: []domain.TmuxWindow{{
		ID: "@1", Name: "gone",
		Panes: []domain.TmuxPane{{ID: "%1", Dead: true}},
	}}}}
	model.stats = domain.StatsSnapshot{Agents: []domain.PaneAgentState{{
		PaneID: "%1", AgentName: "claude", Activity: domain.AgentActivityWorking,
	}}}
	model.syncLines()
	view := model.View()
	if !strings.Contains(view, "× exited") {
		t.Fatalf("dead agent:\n%s", view)
	}
	model = pressAgentKeys(model, " ")
	if !strings.Contains(model.View(), "[dead]") || !strings.Contains(model.View(), "× exited") {
		t.Fatalf("expanded dead agent:\n%s", model.View())
	}
}

func TestAgentsViewBadgesUseMuxplaneColors(t *testing.T) {
	profile, dark := lipgloss.ColorProfile(), lipgloss.HasDarkBackground()
	t.Cleanup(func() {
		lipgloss.SetColorProfile(profile)
		lipgloss.SetHasDarkBackground(dark)
	})
	lipgloss.SetColorProfile(termenv.TrueColor)
	lipgloss.SetHasDarkBackground(true)

	model := agentsModel{Model: Model{haveTmux: true, haveStats: true}}
	model.width, model.height = 80, 12
	model.tmux = domain.TmuxSnapshot{Session: &domain.TmuxSession{Windows: []domain.TmuxWindow{{
		ID: "@1", Name: "op",
		Panes: []domain.TmuxPane{{ID: "%1", CurrentCommand: "claude"}},
	}}}}
	model.stats = domain.StatsSnapshot{Agents: []domain.PaneAgentState{{
		PaneID: "%1", AgentName: "claude", Activity: domain.AgentActivityAwaitingInput, QuietSeconds: 0,
	}}}
	model.syncLines()
	view := model.View()
	fg := termenv.RGBColor("#ffc075").Sequence(false)
	if !strings.Contains(view, fg) || !strings.Contains(view, "● 1 waiting") {
		t.Fatalf("waiting badge color missing:\n%s", view)
	}
	model = pressAgentKeys(model, " ")
	view = model.View()
	if !strings.Contains(view, fg) || !strings.Contains(view, "● input 0s") || !strings.Contains(view, "▸") {
		t.Fatalf("pane badge:\n%s", view)
	}
	for _, line := range strings.Split(view, "\n") {
		if lipgloss.Width(line) > model.width {
			t.Fatalf("line wider than %d: %q", model.width, line)
		}
	}
}

func TestLiveTmuxReplacesCachedCursor(t *testing.T) {
	model := agentsFixture()
	if model.placed || model.liveTmux {
		t.Fatal("a cache preview must not own the cursor")
	}
	snapshot := model.tmux
	for i := range snapshot.Session.Windows {
		snapshot.Session.Windows[i].Active = snapshot.Session.Windows[i].ID == "@2"
	}
	updated, _ := model.Update(tmuxLoadedMsg{snapshot: snapshot})
	model = updated.(agentsModel)
	if !model.placed || model.lines[model.cursor].windowID != "@2" {
		t.Fatalf("cursor window = %s placed = %v, want the live active window", model.lines[model.cursor].windowID, model.placed)
	}
}

func TestInitialCursorFollowsProjectThenNearestWindow(t *testing.T) {
	model := agentsFixture()
	model.tmux.Session.Windows = append([]domain.TmuxWindow{{
		ID: "@0", Index: 0, Name: "editor", Active: true, ProjectID: "op",
		Panes: []domain.TmuxPane{{ID: "%1", CurrentCommand: "nvim"}},
	}}, model.tmux.Session.Windows...)
	for i := range model.tmux.Session.Windows {
		window := &model.tmux.Session.Windows[i]
		window.Active = window.ID == "@0"
		if window.ID == "@2" {
			window.ProjectID = "op"
		}
	}
	model.placed = false
	model.syncLines()
	if model.lines[model.cursor].windowID != "@2" {
		t.Fatalf("same-project cursor = %s, want op", model.lines[model.cursor].windowID)
	}

	model.tmux.Session.Windows[0].ProjectID = "notes"
	model.placed = false
	model.syncLines()
	if model.lines[model.cursor].windowID != "@1" {
		t.Fatalf("nearest cursor = %s, want notifier", model.lines[model.cursor].windowID)
	}
}

func TestAgentsRefreshKeepsDetailLineAndCount(t *testing.T) {
	model := agentsFixture()
	model = pressAgentKeys(model, "gg ")
	detail := -1
	for i, line := range model.lines {
		if line.kind == agentDetailLine {
			detail = i
			break
		}
	}
	if detail < 0 {
		t.Fatal("missing detail line")
	}
	model.cursor = detail
	model.count = 4
	updated, _ := model.Update(statsLoadedMsg{snapshot: model.stats})
	model = updated.(agentsModel)
	if model.cursor != detail || model.lines[model.cursor].kind != agentDetailLine || model.count != 4 {
		t.Fatalf("cursor = %d kind = %d count = %d", model.cursor, model.lines[model.cursor].kind, model.count)
	}
}

func TestAgentsRefreshIgnoresRepeatWhileLoading(t *testing.T) {
	model := agentsFixture()
	model.tmuxRefreshing = true
	model.statsRefreshing = true
	model.count = 3
	updated, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	model = updated.(agentsModel)
	if cmd != nil || model.count != 3 {
		t.Fatalf("count = %d cmd = %v, want the in-flight load left alone", model.count, cmd != nil)
	}
}

func TestAgentsViewKeepsBadgeWhenNarrow(t *testing.T) {
	model := agentsFixture()
	model.width = 24
	view := model.View()
	if !strings.Contains(view, "● 1 waiting") {
		t.Fatalf("narrow view dropped the badge:\n%s", view)
	}
	for _, line := range strings.Split(view, "\n") {
		if lipgloss.Width(line) > model.width {
			t.Fatalf("line wider than %d: %q", model.width, line)
		}
	}
}

func TestAgentsViewNamesOtherMultiplexers(t *testing.T) {
	model := agentsFixture()
	session := rexSession()
	model.tmux.Workspaces = []domain.TmuxSession{session}
	model.stats.Agents = append(model.stats.Agents, domain.PaneAgentState{
		PaneID: session.Windows[0].Panes[0].ID, WindowName: "memex", AgentName: "claude", Activity: domain.AgentActivityWorking,
	})
	model.syncLines()
	if view := model.View(); !strings.Contains(view, "memex  claude  Rex") || strings.Contains(view, "agents  Rex") {
		t.Fatalf("agents view:\n%s", view)
	}
}
