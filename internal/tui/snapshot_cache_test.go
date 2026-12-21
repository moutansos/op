package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/moutansos/op/internal/domain"
)

func TestSnapshotCacheRoundTripAndFreshness(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	path := filepath.Join(t.TempDir(), "op", "snapshot.json")
	want := cachedDashboardSnapshot{
		Version: snapshotCacheVersion, PublishedAt: now,
		Tmux: domain.TmuxSnapshot{CapturedAt: now, Session: &domain.TmuxSession{
			Name: "code", Windows: []domain.TmuxWindow{{Panes: []domain.TmuxPane{{ID: "%7"}}}},
		}},
		Stats: domain.StatsSnapshot{CapturedAt: now, Agents: []domain.PaneAgentState{{
			PaneID: "%7", Activity: domain.AgentActivityAwaitingInput, QuietSeconds: 12,
		}}},
	}
	if err := writeSnapshotCache(path, want); err != nil {
		t.Fatalf("write cache: %v", err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat cache: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("cache permissions = %o", info.Mode().Perm())
	}
	got, ok := readSnapshotCache(path, 10*time.Second, now.Add(time.Second))
	if !ok || got.Stats.Agents[0].Activity != domain.AgentActivityAwaitingInput {
		t.Fatalf("read cache = %+v, valid = %v", got, ok)
	}
	if _, ok := readSnapshotCache(path, 10*time.Second, now.Add(11*time.Second)); ok {
		t.Fatal("stale cache was accepted")
	}
}

func TestAgentsModelStartsFromCachedAgentState(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "snapshot.json")
	snapshot := cachedDashboardSnapshot{
		Version: snapshotCacheVersion, PublishedAt: now,
		Tmux: domain.TmuxSnapshot{CapturedAt: now, Session: &domain.TmuxSession{
			Name: "code", Windows: []domain.TmuxWindow{{Panes: []domain.TmuxPane{{ID: "%7"}}}},
		}},
		Stats: domain.StatsSnapshot{CapturedAt: now, Agents: []domain.PaneAgentState{{
			PaneID: "%7", AgentName: "claude", Activity: domain.AgentActivityAwaitingInput, QuietSeconds: 12,
		}}},
	}
	if err := writeSnapshotCache(path, snapshot); err != nil {
		t.Fatalf("write cache: %v", err)
	}
	model := newAgentsModel(t.Context(), &fakeService{}, Options{SnapshotCachePath: path})
	if !model.haveTmux || !model.haveStats {
		t.Fatal("agents model did not hydrate cached snapshots")
	}
	if !strings.Contains(model.View(), "● 1 waiting") {
		t.Fatalf("cached agents view:\n%s", model.View())
	}
}

func agentsCacheSnapshot(published time.Time, activity domain.AgentActivity) cachedDashboardSnapshot {
	return cachedDashboardSnapshot{
		Version: snapshotCacheVersion, PublishedAt: published,
		Tmux: domain.TmuxSnapshot{CapturedAt: published, Session: &domain.TmuxSession{
			Name: "code", Windows: []domain.TmuxWindow{{ID: "@1", Name: "op", Active: true, Panes: []domain.TmuxPane{{ID: "%7"}}}},
		}},
		Stats: domain.StatsSnapshot{CapturedAt: published, Agents: []domain.PaneAgentState{{
			PaneID: "%7", AgentName: "opencode", ForegroundPID: 123, Activity: activity,
		}}},
	}
}

func updateAgents(t *testing.T, model agentsModel, msg tea.Msg) (agentsModel, tea.Cmd) {
	t.Helper()
	updated, cmd := model.Update(msg)
	return updated.(agentsModel), cmd
}

func TestAgentsModelFollowsDashboardCache(t *testing.T) {
	now := time.Now()
	path := filepath.Join(t.TempDir(), "snapshot.json")
	if err := writeSnapshotCache(path, agentsCacheSnapshot(now, domain.AgentActivityWorking)); err != nil {
		t.Fatalf("write cache: %v", err)
	}
	model := newAgentsModel(t.Context(), &fakeService{}, Options{SnapshotCachePath: path})
	if model.source != agentsFromCache || model.statsRefreshing {
		t.Fatalf("source = %v statsRefreshing = %v, want the cache without a live stats load", model.source, model.statsRefreshing)
	}

	// The popup's own cold collector must not replace the dashboard's state.
	model, _ = updateAgents(t, model, statsLoadedMsg{snapshot: domain.StatsSnapshot{}})
	if !strings.Contains(model.View(), "◐ working") {
		t.Fatalf("a live sample replaced the cached agents:\n%s", model.View())
	}
	if ticked, cmd := updateAgents(t, model, statsTickMsg{}); cmd == nil {
		t.Fatal("stats tick should reschedule")
	} else if ticked.statsRefreshing {
		t.Fatal("stats tick started a live load while the cache is fresh")
	}

	next := agentsCacheSnapshot(now.Add(2*time.Second), domain.AgentActivityAwaitingInput)
	model, _ = updateAgents(t, model, agentsCacheLoadedMsg{snapshot: next, ok: true})
	if !strings.Contains(model.View(), "● 1 waiting") {
		t.Fatalf("newer cache was not applied:\n%s", model.View())
	}
}

func TestAgentsModelFallsBackToLiveWhenCacheGoesStale(t *testing.T) {
	model := agentsModel{Model: NewModel(t.Context(), &fakeService{}, Options{SnapshotCachePath: "unused"})}
	model.width, model.height = 80, 24
	model.tmuxRefreshing, model.statsRefreshing = false, false
	model.applyCache(agentsCacheSnapshot(time.Now(), domain.AgentActivityAwaitingInput))

	model, cmd := updateAgents(t, model, agentsCacheLoadedMsg{})
	if model.source != agentsFromLive || cmd == nil || !model.statsRefreshing {
		t.Fatalf("source = %v statsRefreshing = %v cmd = %v, want a live load", model.source, model.statsRefreshing, cmd != nil)
	}

	// Until the Windows sampler replies and the detector has a baseline, the
	// last known state stays on screen instead of an empty or starting list.
	warming := domain.StatsSnapshot{WindowsHost: &domain.WindowsHostStats{}}
	model, _ = updateAgents(t, model, statsLoadedMsg{snapshot: warming})
	starting := domain.StatsSnapshot{
		WindowsHost: &domain.WindowsHostStats{Ready: true},
		Agents:      []domain.PaneAgentState{{PaneID: "%7", AgentName: "opencode", ForegroundPID: 123, Activity: domain.AgentActivityStarting}},
	}
	model, _ = updateAgents(t, model, statsLoadedMsg{snapshot: starting})
	if !strings.Contains(model.View(), "● 1 waiting") {
		t.Fatalf("warming samples replaced the known state:\n%s", model.View())
	}

	settled := starting
	settled.Agents = []domain.PaneAgentState{{PaneID: "%7", AgentName: "opencode", ForegroundPID: 123, Activity: domain.AgentActivityWorking}}
	model, _ = updateAgents(t, model, statsLoadedMsg{snapshot: settled})
	if !strings.Contains(model.View(), "◐ working") {
		t.Fatalf("settled live sample was not applied:\n%s", model.View())
	}
}

func TestAgentsModelWithoutCacheLoadsUntilLiveSamplesSettle(t *testing.T) {
	model := newAgentsModel(t.Context(), &fakeService{}, Options{})
	model, _ = updateAgents(t, model, tmuxLoadedMsg{snapshot: agentsCacheSnapshot(time.Now(), "").Tmux})
	model, _ = updateAgents(t, model, statsLoadedMsg{snapshot: domain.StatsSnapshot{WindowsHost: &domain.WindowsHostStats{}}})
	starting := domain.StatsSnapshot{
		WindowsHost: &domain.WindowsHostStats{Ready: true},
		Agents:      []domain.PaneAgentState{{PaneID: "%7", AgentName: "opencode", Activity: domain.AgentActivityStarting}},
	}
	model, _ = updateAgents(t, model, statsLoadedMsg{snapshot: starting})
	if view := model.View(); !strings.Contains(view, "Loading agents...") {
		t.Fatalf("warming samples were shown:\n%s", view)
	}
	settled := starting
	settled.Agents = []domain.PaneAgentState{{PaneID: "%7", AgentName: "opencode", Activity: domain.AgentActivityIdle}}
	model, _ = updateAgents(t, model, statsLoadedMsg{snapshot: settled})
	if view := model.View(); !strings.Contains(view, "○ idle") {
		t.Fatalf("settled sample was not shown:\n%s", view)
	}
}

func TestTreeModelKeepsCacheThroughFirstLiveBaseline(t *testing.T) {
	cached := []domain.PaneAgentState{{PaneID: "%7", ForegroundPID: 123, Activity: domain.AgentActivityAwaitingInput, QuietSeconds: 12}}
	current := []domain.PaneAgentState{{PaneID: "%7", ForegroundPID: 123, Activity: domain.AgentActivityStarting}}
	got := preserveStartingAgents(current, cached)
	if got[0].Activity != domain.AgentActivityAwaitingInput || got[0].QuietSeconds != 12 {
		t.Fatalf("preserved agents = %+v", got)
	}
}

func TestTreeModelDoesNotPreserveCacheAcrossFreshForegroundProcess(t *testing.T) {
	cached := []domain.PaneAgentState{{PaneID: "%7", ForegroundPID: 123, Activity: domain.AgentActivityAwaitingInput, QuietSeconds: 12}}
	current := []domain.PaneAgentState{{PaneID: "%7", ForegroundPID: 456, Activity: domain.AgentActivityStarting}}
	got := preserveStartingAgents(current, cached)
	if got[0].Activity != domain.AgentActivityStarting {
		t.Fatalf("preserved agents = %+v", got)
	}
}
