package herdr

import (
	"context"
	"os"

	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/workspace"
)

var _ workspace.Backend = Session{}

func (Session) Mode() domain.ProjectOpenMode { return domain.ProjectOpenModeHerdr }

func (Session) OwnsPane(paneID string) bool { return IsPaneID(paneID) }

// SelectPane focuses a pane in Herdr's own client.
func (s Session) SelectPane(ctx context.Context, paneID string) (domain.SelectPaneResult, error) {
	const op = "herdr.select_pane"
	// Focusing falls back to the workspace, which would hide a missing pane.
	exists, err := s.Client.PaneExists(ctx, paneID)
	if err != nil {
		return domain.SelectPaneResult{}, DependencyError(op, "find herdr pane", err)
	}
	if !exists {
		return domain.SelectPaneResult{}, domain.ResourceError(domain.ErrorCodeNotFound, op, paneID, "herdr pane was not found", nil)
	}
	if err := s.Client.FocusPane(ctx, paneID); err != nil {
		return domain.SelectPaneResult{}, DependencyError(op, "focus herdr pane", err)
	}
	return domain.SelectPaneResult{
		Window: domain.TmuxWindow{ID: WorkspaceOfPane(paneID)},
		Pane:   domain.TmuxPane{ID: paneID, Active: true},
	}, nil
}

func (s Session) Snapshot(ctx context.Context) ([]domain.TmuxSession, []domain.PaneAgentState, error) {
	snapshot, agents, err := s.Client.Snapshot(ctx)
	if err != nil {
		return nil, nil, err
	}
	return []domain.TmuxSession{*snapshot.Session}, agents, nil
}

// CurrentProject identifies the workspace op was launched in.
// HERDR_WORKSPACE_ID is set for every process Herdr starts, and the Windows
// proxy forwards it into WSL.
func (s Session) CurrentProject(ctx context.Context) (workspace.Current, bool) {
	current, found, err := s.Client.WorkspaceByID(ctx, os.Getenv("HERDR_WORKSPACE_ID"))
	if err != nil || !found {
		return workspace.Current{}, false
	}
	return workspace.Current{ProjectID: current.ProjectID, Name: current.Label}, true
}
