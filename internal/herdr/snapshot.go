package herdr

import (
	"context"
	"slices"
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
// pane, so the existing tree, badges, and waiting count work unchanged. The
// focused pane is listed even without an agent, so that a client can open a
// terminal where the operator is. Other plain terminals are left out.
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
	focused, err := c.focusedPane(ctx)
	if err != nil {
		return domain.TmuxSnapshot{}, nil, err
	}
	isFocused := func(pane domain.TmuxPane) bool { return pane.ID == focused.ID }
	if focused.ID != "" && !slices.ContainsFunc(panesByWorkspace[focused.WorkspaceID], isFocused) {
		panesByWorkspace[focused.WorkspaceID] = append(panesByWorkspace[focused.WorkspaceID], domain.TmuxPane{
			ID: focused.ID, CurrentCommand: "terminal", Active: true,
		})
	}
	listedWindows := make([]domain.TmuxWindow, 0, len(panesByWorkspace))
	for index := range windows {
		panes := panesByWorkspace[windows[index].ID]
		if len(panes) == 0 {
			continue
		}
		windows[index].Panes = panes
		windows[index].Index = len(listedWindows) + 1
		listedWindows = append(listedWindows, windows[index])
	}
	windows = listedWindows
	return domain.TmuxSnapshot{CapturedAt: time.Now(), Session: &domain.TmuxSession{ID: "herdr", Name: "herdr", Mode: domain.ProjectOpenModeHerdr, Attached: true, Windows: windows}}, agents, nil
}

// EnsureDashboard makes sure the session has a workspace running the op
// dashboard. An existing dashboard workspace is reused, so the dashboard
// survives detach and reappears in the same place.
func (s Session) EnsureDashboard(ctx context.Context, directory, command string) error {
	workspaces, err := s.Client.ListWorkspaces(ctx)
	if err != nil {
		return err
	}
	for _, workspace := range workspaces {
		if workspace.Profile == dashboardToken {
			return nil
		}
	}
	created, err := s.Client.CreateWorkspace(ctx, directory, DashboardLabel, "", dashboardToken)
	if err != nil {
		return err
	}
	if strings.TrimSpace(command) != "" {
		if err := s.Client.Run(ctx, created.EditorPane, command); err != nil {
			_ = s.Client.CloseWorkspace(context.WithoutCancel(ctx), created.ID)
			return err
		}
	}
	return nil
}
