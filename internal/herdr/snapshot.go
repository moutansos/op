package herdr

import (
	"context"
	"strings"
	"time"

	"github.com/moutansos/op/internal/domain"
)

const (
	// DashboardLabel is the workspace that runs the op dashboard.
	DashboardLabel = "op"
	dashboardToken = "op-dashboard"
)

// activityFor maps Herdr's agent status onto op's activity vocabulary.
// Herdr's "blocked" is an agent waiting on the operator, which is the state
// the dashboard highlights. "done" is Herdr's unseen completion; op folds it
// into idle because the dashboard has no unseen marker of its own.
func activityFor(status string) domain.AgentActivity {
	switch status {
	case "working":
		return domain.AgentActivityWorking
	case "blocked":
		return domain.AgentActivityAwaitingInput
	case "idle", "done":
		return domain.AgentActivityIdle
	default:
		return domain.AgentActivityUnknown
	}
}

// Snapshot reads the Herdr session into the shape the dashboard renders for
// tmux. Every workspace becomes a window and every agent becomes a classified
// pane, so the existing tree, badges, and waiting count work unchanged.
func (c Client) Snapshot(ctx context.Context) (domain.TmuxSnapshot, []domain.PaneAgentState, error) {
	workspaces, err := c.ListWorkspaces(ctx)
	if err != nil {
		return domain.TmuxSnapshot{}, nil, err
	}
	labels := make(map[string]string, len(workspaces))
	windows := make([]domain.TmuxWindow, 0, len(workspaces))
	for index, workspace := range workspaces {
		labels[workspace.ID] = workspace.Label
		windows = append(windows, domain.TmuxWindow{
			ID: workspace.ID, Index: index + 1, Name: workspace.Label, Active: workspace.Focused,
			ProjectID: workspace.ProjectID, Profile: workspace.Profile,
		})
	}

	listed, err := c.ListAgents(ctx)
	if err != nil {
		return domain.TmuxSnapshot{}, nil, err
	}
	agents := make([]domain.PaneAgentState, 0, len(listed))
	panesByWorkspace := make(map[string][]domain.TmuxPane, len(workspaces))
	for _, agent := range listed {
		label := labels[agent.WorkspaceID]
		if label == "" {
			label = agent.WorkspaceID
		}
		panesByWorkspace[agent.WorkspaceID] = append(panesByWorkspace[agent.WorkspaceID], domain.TmuxPane{
			ID: agent.PaneID, CurrentCommand: agent.Name, Active: agent.Focused,
		})
		agents = append(agents, domain.PaneAgentState{
			PaneID: agent.PaneID, WindowName: label, AgentName: agent.Name,
			ForegroundCommand: agent.Name, Activity: activityFor(agent.Status), Detail: agent.Title,
		})
	}
	withAgents := make([]domain.TmuxWindow, 0, len(panesByWorkspace))
	for index := range windows {
		panes := panesByWorkspace[windows[index].ID]
		if len(panes) == 0 {
			continue
		}
		windows[index].Panes = panes
		windows[index].Index = len(withAgents) + 1
		withAgents = append(withAgents, windows[index])
	}
	windows = withAgents
	return domain.TmuxSnapshot{CapturedAt: time.Now(), Session: &domain.TmuxSession{ID: "herdr", Name: "herdr", Attached: true, Windows: windows}}, agents, nil
}

// EnsureDashboard makes sure the session has a workspace running the op
// dashboard and returns its id. An existing dashboard workspace is reused, so
// the dashboard survives detach and reappears in the same place.
func (s Session) EnsureDashboard(ctx context.Context, directory, command string) (Workspace, error) {
	workspaces, err := s.Client.ListWorkspaces(ctx)
	if err != nil {
		return Workspace{}, err
	}
	for _, workspace := range workspaces {
		if workspace.Profile == dashboardToken {
			return workspace, nil
		}
	}
	created, err := s.Client.CreateWorkspace(ctx, directory, DashboardLabel, "", dashboardToken)
	if err != nil {
		return Workspace{}, err
	}
	if strings.TrimSpace(command) != "" {
		if err := s.Client.Run(ctx, created.EditorPane, command); err != nil {
			_ = s.Client.CloseWorkspace(context.WithoutCancel(ctx), created.ID)
			return Workspace{}, err
		}
	}
	return created, nil
}
