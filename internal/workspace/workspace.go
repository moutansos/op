// Package workspace defines how op drives a terminal multiplexer other than
// tmux. tmux stays separate because op owns its session, attaches to it, and
// measures its processes; these multiplexers have their own app and server.
package workspace

import (
	"context"
	"errors"
	"fmt"

	"github.com/moutansos/op/internal/domain"
)

// OpenRequest describes one project to open.
type OpenRequest struct {
	Project       domain.Project
	Profile       string
	EditorCommand string
	// NewInstance creates another workspace even when one already exists.
	NewInstance bool
	// DeferFocus opens the workspace without showing it.
	DeferFocus bool
	// DashboardCommand runs in DashboardDirectory, ahead of the project, when
	// opening it has to start the session that op manages.
	DashboardDirectory string
	DashboardCommand   string
}

// Current identifies the workspace op was launched from. ProjectID is empty
// for a workspace op did not open, which Name may still match to a project.
type Current struct {
	ProjectID string
	Name      string
}

// Backend is one multiplexer. Each project opens as its own workspace, and
// opening it again with the same profile reuses that workspace.
type Backend interface {
	Mode() domain.ProjectOpenMode
	OpenProject(context.Context, OpenRequest) (domain.OpenProjectResult, error)
	// EnsureDashboard runs command in a workspace of its own unless one
	// already does.
	EnsureDashboard(ctx context.Context, directory, command string) error
	// OwnsPane reports whether paneID has the shape of this backend's pane IDs.
	OwnsPane(paneID string) bool
	SelectPane(ctx context.Context, paneID string) (domain.SelectPaneResult, error)
	// Snapshot must not start a multiplexer that is not running.
	Snapshot(context.Context) ([]domain.TmuxSession, []domain.PaneAgentState, error)
	CurrentProject(context.Context) (Current, bool)
}

// InstanceName returns base, or base with the first free numeric suffix when
// base is already used.
func InstanceName(base string, used map[string]bool) (string, error) {
	if !used[base] {
		return base, nil
	}
	for index := 2; index < 1000; index++ {
		candidate := fmt.Sprintf("%s-%d", base, index)
		if !used[candidate] {
			return candidate, nil
		}
	}
	return "", errors.New("exhausted workspace names")
}
