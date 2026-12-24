package rex

import (
	"context"
	"errors"
	"sort"
	"time"

	"github.com/moutansos/op/internal/agents"
	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/workspace"
)

// Snapshot reads every Rex session, not only the managed one, because agents in
// the others are worth seeing too. The managed session comes first.
func (b *Backend) Snapshot(ctx context.Context) ([]domain.TmuxSession, []domain.PaneAgentState, error) {
	sessions, err := b.client.Sessions(ctx, true)
	if err != nil {
		return nil, nil, err
	}
	sort.SliceStable(sessions, func(i, j int) bool {
		return sessions[i].Label == b.session && sessions[j].Label != b.session
	})
	// From WSL, Rex's processes and directories belong to Windows, so they
	// would not mean anything to the callers that look them up.
	sameHost := !workspace.WSL()
	results := make([]domain.TmuxSession, 0, len(sessions))
	for _, session := range sessions {
		result := domain.TmuxSession{ID: session.ID, Name: session.Label, Mode: domain.ProjectOpenModeRex, Attached: session.Attached}
		for index, window := range session.Windows {
			projectID, profile := window.project()
			entry := domain.TmuxWindow{
				ID: window.ID, Index: index + 1, Name: window.name(session), Active: window.Active,
				ProjectID: projectID, Profile: profile,
			}
			for paneIndex, pane := range window.Panes {
				terminal := domain.TmuxPane{
					ID: pane.ID, Index: paneIndex, Active: pane.Active,
					CurrentCommand: pane.Process.Foreground.Name,
				}
				if sameHost && !pane.Remote {
					terminal.PID, terminal.CurrentPath = pane.Process.Child.PID, pane.Process.Foreground.Cwd
				}
				entry.Panes = append(entry.Panes, terminal)
			}
			result.Windows = append(result.Windows, entry)
		}
		results = append(results, result)
	}
	return results, b.agentStates(ctx, time.Now(), sessions), nil
}

// agentStates prefers the status an agent reports to Rex. An agent that
// reports nothing is classified from its screen, as op does for tmux.
func (b *Backend) agentStates(ctx context.Context, now time.Time, sessions []Session) []domain.PaneAgentState {
	if b.detector == nil {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()

	var reported []domain.PaneAgentState
	var unreported []agents.Pane
	captured := make(screens)
	for _, session := range sessions {
		for _, window := range session.Windows {
			name := window.name(session)
			for _, pane := range window.Panes {
				process, agent, running := b.agentProcess(pane)
				if !running && pane.Process.atPrompt() {
					// Rex keeps a finished program's last status, but the agent
					// that reported it is gone.
					continue
				}
				if state, ok := b.reportedState(now, pane, agent); ok {
					state.WindowName = name
					state.ForegroundPID, state.ForegroundCommand = process.PID, process.Name
					reported = append(reported, state)
					continue
				}
				if !running {
					continue
				}
				captured[pane.ID] = pane.Screen
				unreported = append(unreported, agents.Pane{
					PaneID: pane.ID, WindowName: name, RootPID: pane.Process.Child.PID,
					Command: process.Name, Foreground: foreground(process),
				})
			}
		}
	}
	return append(reported, b.detector.Classify(ctx, now, unreported, captured)...)
}

// agentProcess finds the agent running in a pane. The foreground process may be
// a tool the agent started, so the processes above it are checked as well. It
// returns the foreground process when none of them is an agent.
func (b *Backend) agentProcess(pane Pane) (Process, string, bool) {
	for _, process := range append([]Process{pane.Process.Foreground}, pane.Process.Ancestors...) {
		if name, ok := b.detector.Match(agents.Pane{Command: process.Name, Foreground: foreground(process)}); ok {
			return process, name, true
		}
	}
	return pane.Process.Foreground, "", false
}

// reportedState returns the most urgent status an agent reported. Records from
// other programs, such as a build, are ignored. running names the agent that
// owns a record without a program name.
func (b *Backend) reportedState(now time.Time, pane Pane, running string) (domain.PaneAgentState, bool) {
	var best Record
	agentName := ""
	for _, record := range pane.Records {
		name := running
		if record.App != "" {
			name, _ = b.detector.Match(agents.Pane{Command: record.App})
		}
		if name == "" {
			continue
		}
		if agentName == "" || urgency(record) > urgency(best) ||
			urgency(record) == urgency(best) && record.UpdatedAt.After(best.UpdatedAt) {
			best, agentName = record, name
		}
	}
	if agentName == "" {
		return domain.PaneAgentState{}, false
	}
	state := domain.PaneAgentState{
		PaneID: pane.ID, AgentName: agentName, Activity: activityFor(best),
		Detail: best.Message, ChangedAt: best.UpdatedAt,
	}
	if state.Detail == "" {
		state.Detail = best.Title
	}
	if quiet := now.Sub(best.UpdatedAt); !best.UpdatedAt.IsZero() && quiet > 0 {
		state.QuietSeconds = uint64(quiet / time.Second)
	}
	return state, true
}

func urgency(record Record) int {
	switch record.State {
	case "blocked":
		return 4
	case "working":
		return 3
	case "error":
		return 2
	case "done":
		return 1
	default:
		return 0
	}
}

// activityFor maps a program status onto op's activity vocabulary. "done" is
// folded into idle as it is for Herdr. An agent that failed has stopped until
// the operator acts, so it counts as waiting for input.
func activityFor(record Record) domain.AgentActivity {
	switch record.State {
	case "working":
		return domain.AgentActivityWorking
	case "blocked":
		if record.Kind == "permission" {
			return domain.AgentActivityPermissionRequired
		}
		return domain.AgentActivityAwaitingInput
	case "error":
		return domain.AgentActivityAwaitingInput
	default:
		return domain.AgentActivityIdle
	}
}

// atPrompt reports whether the terminal's own shell has the foreground, so no
// program is running in it.
func (p Processes) atPrompt() bool {
	return p.Foreground.PID != 0 && p.Foreground.PID == p.Child.PID
}

func foreground(process Process) agents.Foreground {
	return agents.Foreground{PID: process.PID, Command: process.Name, Args: []string{process.Name}, Valid: process.PID != 0}
}

// screens serves the detector the terminal contents the snapshot already read.
type screens map[string]string

func (s screens) CapturePane(_ context.Context, paneID string) (string, error) {
	screen, ok := s[paneID]
	if !ok {
		return "", errors.New("rex terminal was not captured")
	}
	return screen, nil
}
