package herdr

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/moutansos/op/internal/domain"
)

// Session manages one Herdr session. A project opens as its own workspace and
// the editor runs in that workspace's pane. Opening the project again focuses
// the same workspace. Herdr panes are Windows terminals reached from WSL, so
// the workspace is not given the extra shell pane a tmux project window has:
// that shell would be a Windows shell, and actions that need one are not
// offered from inside Herdr.
type Session struct {
	Client Client
}

// OpenProjectRequest describes one project to open in the session.
type OpenProjectRequest struct {
	Project       domain.Project
	Profile       string
	EditorCommand string
	// NewInstance creates another workspace even when one already exists.
	NewInstance bool
	// DeferFocus records the workspace without selecting it.
	DeferFocus bool
}

// OpenProject reuses the workspace op created for this project and profile, or
// creates one. The workspace is focused unless DeferFocus is set.
func (s Session) OpenProject(ctx context.Context, request OpenProjectRequest) (domain.OpenProjectResult, error) {
	const op = "herdr.open_project"
	if strings.TrimSpace(request.EditorCommand) == "" {
		return domain.OpenProjectResult{}, domain.FieldError(domain.ErrorCodeInvalidArgument, op, "editorCommand", "must not be empty")
	}
	if request.Project.Path == "" {
		return domain.OpenProjectResult{}, domain.FieldError(domain.ErrorCodeInvalidArgument, op, "project.path", "must not be empty")
	}
	directory, err := windowsPath(ctx, request.Project.Path)
	if err != nil {
		return domain.OpenProjectResult{}, DependencyError(op, "convert project path for herdr", err)
	}

	if !request.NewInstance {
		existing, found, err := s.find(ctx, request.Project.ID, request.Profile)
		if err != nil {
			return domain.OpenProjectResult{}, DependencyError(op, "list herdr workspaces", err)
		}
		if found {
			if !request.DeferFocus {
				if err := s.Client.Focus(ctx, existing.ID); err != nil {
					return domain.OpenProjectResult{}, DependencyError(op, "focus herdr workspace", err)
				}
			}
			return resultOf(request, existing, true), nil
		}
	}

	label := request.Project.Name
	if request.NewInstance {
		label, err = s.instanceLabel(ctx, label)
		if err != nil {
			return domain.OpenProjectResult{}, DependencyError(op, "list herdr workspaces", err)
		}
	}
	created, err := s.Client.CreateWorkspace(ctx, directory, label, request.Project.ID, request.Profile)
	if err != nil {
		return domain.OpenProjectResult{}, DependencyError(op, "create herdr workspace", err)
	}
	rollback := true
	defer func() {
		if rollback {
			_ = s.Client.CloseWorkspace(context.WithoutCancel(ctx), created.ID)
		}
	}()

	if err := s.Client.Run(ctx, created.EditorPane, request.EditorCommand); err != nil {
		return domain.OpenProjectResult{}, DependencyError(op, "start editor in herdr", err)
	}
	if !request.DeferFocus {
		if err := s.Client.Focus(ctx, created.ID); err != nil {
			return domain.OpenProjectResult{}, DependencyError(op, "focus herdr workspace", err)
		}
	}
	rollback = false
	return resultOf(request, created, false), nil
}

func (s Session) find(ctx context.Context, projectID, profile string) (Workspace, bool, error) {
	workspaces, err := s.Client.ListWorkspaces(ctx)
	if err != nil {
		return Workspace{}, false, err
	}
	for _, workspace := range workspaces {
		if workspace.ProjectID == projectID && workspace.Profile == profile {
			panes, err := s.Client.Panes(ctx, workspace.ID)
			if err != nil {
				return Workspace{}, false, err
			}
			if len(panes) == 0 {
				continue
			}
			workspace.EditorPane = panes[0]
			if len(panes) > 1 {
				workspace.ShellPane = panes[1]
			}
			return workspace, true, nil
		}
	}
	return Workspace{}, false, nil
}

func (s Session) instanceLabel(ctx context.Context, base string) (string, error) {
	workspaces, err := s.Client.ListWorkspaces(ctx)
	if err != nil {
		return "", err
	}
	used := make(map[string]bool, len(workspaces))
	for _, workspace := range workspaces {
		used[workspace.Label] = true
	}
	if !used[base] {
		return base, nil
	}
	for index := 2; index < 1000; index++ {
		candidate := fmt.Sprintf("%s-%d", base, index)
		if !used[candidate] {
			return candidate, nil
		}
	}
	return "", errors.New("exhausted herdr workspace names")
}

func resultOf(request OpenProjectRequest, workspace Workspace, reused bool) domain.OpenProjectResult {
	panes := []domain.TmuxPane{{ID: workspace.EditorPane, Index: 0, Active: true, CurrentPath: request.Project.Path}}
	if workspace.ShellPane != "" {
		panes = append(panes, domain.TmuxPane{ID: workspace.ShellPane, Index: 1, CurrentPath: request.Project.Path})
	}
	return domain.OpenProjectResult{
		Project: request.Project,
		Profile: request.Profile,
		Mode:    domain.ProjectOpenModeHerdr,
		Reused:  reused,
		Window: domain.TmuxWindow{
			ID: workspace.ID, Name: workspace.Label, Active: true,
			ProjectID: request.Project.ID, Profile: request.Profile, Panes: panes,
		},
	}
}
