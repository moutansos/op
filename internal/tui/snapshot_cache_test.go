package tui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
