package rex

import (
	"context"
	"os"
	"strings"
	"sync"

	"github.com/moutansos/op/internal/agents"
	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/workspace"
)

const (
	maxLabelLength = 128
	tagPrefix      = "op:"
	dashboardLabel = "op"
	dashboardTag   = "op-dashboard"
	paneIDPrefix   = "block:"
)

// Backend keeps projects in one managed Rex session, each in its own window
// with the editor in its terminal. Rex has no metadata for windows, so the
// terminal's label records which project and opener it belongs to.
type Backend struct {
	client  Client
	session string

	mu       sync.Mutex
	detector *agents.Detector
}

var _ workspace.Backend = (*Backend)(nil)

// New returns a backend that opens projects in the session labeled session. It
// recognizes agents with detector, which it must not share with another caller.
// A nil detector reports no agents.
func New(client Client, session string, detector *agents.Detector) *Backend {
	return &Backend{client: client, session: session, detector: detector}
}

func (*Backend) Mode() domain.ProjectOpenMode { return domain.ProjectOpenModeRex }

func (*Backend) OwnsPane(paneID string) bool { return IsPaneID(paneID) }

// IsPaneID reports whether id has the shape of a Rex terminal's ID, such as
// "block:01234567-89ab-cdef-0123-456789abcdef".
func IsPaneID(id string) bool {
	uuid, ok := strings.CutPrefix(id, paneIDPrefix)
	if !ok || len(uuid) != 36 {
		return false
	}
	return strings.IndexFunc(uuid, func(r rune) bool {
		return r != '-' && (r < '0' || r > '9') && (r < 'a' || r > 'f')
	}) < 0
}

func (b *Backend) OpenProject(ctx context.Context, request workspace.OpenRequest) (domain.OpenProjectResult, error) {
	const op = "rex.open_project"
	if strings.TrimSpace(request.EditorCommand) == "" {
		return domain.OpenProjectResult{}, domain.FieldError(domain.ErrorCodeInvalidArgument, op, "editorCommand", "must not be empty")
	}
	if request.Project.Path == "" {
		return domain.OpenProjectResult{}, domain.FieldError(domain.ErrorCodeInvalidArgument, op, "project.path", "must not be empty")
	}
	directory, err := workspace.WindowsPath(ctx, request.Project.Path)
	if err != nil {
		return domain.OpenProjectResult{}, dependencyError(op, "convert project path for rex", err)
	}
	sessions, err := b.runningSessions(ctx)
	if err != nil {
		return domain.OpenProjectResult{}, dependencyError(op, "list rex sessions", err)
	}
	tag := projectTag(request.Project.ID, request.Profile)
	found, reused := findPane(sessions, func(pane Pane) bool { return pane.Label == tag })
	if request.NewInstance {
		reused = false
	}
	var warnings []string
	if _, running := b.managed(sessions); !reused && !running && request.DashboardCommand != "" {
		if err := b.EnsureDashboard(ctx, request.DashboardDirectory, request.DashboardCommand); err != nil {
			warnings = append(warnings, "rex dashboard was not started: "+err.Error())
		}
		if sessions, err = b.runningSessions(ctx); err != nil {
			return domain.OpenProjectResult{}, dependencyError(op, "list rex sessions", err)
		}
	}
	if !reused {
		found, err = b.addWindow(ctx, sessions, newWindow{
			Label: request.Project.Name, PaneLabel: tag, Directory: directory, Command: request.EditorCommand,
		}, !request.DeferFocus)
		if err != nil {
			return domain.OpenProjectResult{}, dependencyError(op, "create rex window", err)
		}
	} else if !request.DeferFocus {
		if err := b.client.FocusPane(ctx, found.session.ID, found.pane.ID); err != nil {
			return domain.OpenProjectResult{}, dependencyError(op, "focus rex window", err)
		}
	}
	result := domain.OpenProjectResult{
		Project: request.Project, Profile: request.Profile, Mode: domain.ProjectOpenModeRex, Reused: reused, Warnings: warnings,
		Window: domain.TmuxWindow{
			ID: found.window.ID, Name: found.window.name(found.session), Active: !request.DeferFocus,
			ProjectID: request.Project.ID, Profile: request.Profile,
			Panes: []domain.TmuxPane{{ID: found.pane.ID, Active: true, CurrentPath: request.Project.Path}},
		},
	}
	if !request.DeferFocus {
		// The project is open either way, so a Rex app that will not switch to
		// it is worth a warning rather than an error.
		if err := b.show(ctx, sessions, found); err != nil {
			if ctx.Err() != nil {
				return domain.OpenProjectResult{}, dependencyError(op, "show rex window", err)
			}
			result.Warnings = append(result.Warnings, "rex did not switch to session "+found.session.Label+": "+err.Error())
		}
	}
	return result, nil
}

func (b *Backend) EnsureDashboard(ctx context.Context, directory, command string) error {
	sessions, err := b.runningSessions(ctx)
	if err != nil {
		return err
	}
	if _, found := findPane(sessions, func(pane Pane) bool { return pane.Label == dashboardTag }); found {
		return nil
	}
	directory, err = workspace.WindowsPath(ctx, directory)
	if err != nil {
		return err
	}
	_, err = b.addWindow(ctx, sessions, newWindow{
		Label: dashboardLabel, PaneLabel: dashboardTag, Directory: directory, Command: command,
	}, false)
	return err
}

func (b *Backend) managed(sessions []Session) (Session, bool) {
	for _, session := range sessions {
		if session.Label == b.session {
			return session, true
		}
	}
	return Session{}, false
}

// addWindow adds a window to the managed session, creating the session when it
// is not among sessions.
func (b *Backend) addWindow(ctx context.Context, sessions []Session, window newWindow, focus bool) (location, error) {
	managed, running := b.managed(sessions)
	used := make(map[string]bool, len(managed.Windows))
	for _, existing := range managed.Windows {
		used[existing.Label] = true
	}
	var err error
	if window.Label, err = workspace.InstanceName(window.Label, used); err != nil {
		return location{}, err
	}
	window.Label = truncate(window.Label)
	if !running {
		managed, err = b.client.CreateSession(ctx, b.session, window)
		if err != nil {
			return location{}, err
		}
		return location{session: managed, window: managed.Windows[0], pane: managed.Windows[0].Panes[0]}, nil
	}
	created, err := b.client.CreateWindow(ctx, managed.ID, window, focus)
	if err != nil {
		return location{}, err
	}
	return location{session: managed, window: created, pane: created.Panes[0]}, nil
}

// show switches the Rex app to a window that is already the active one of its
// session. An app that shows the session has followed by then, so it is only
// asked to switch when it may be showing another session.
func (b *Backend) show(ctx context.Context, sessions []Session, target location) error {
	if current, inside := currentLocation(sessions); inside && current.session.ID == target.session.ID {
		return nil
	}
	err := b.client.Show(ctx, target.session.ID, target.window.ID)
	if err != nil && len(sessions) == 1 && sessions[0].ID == target.session.ID {
		return nil
	}
	return err
}

func (b *Backend) SelectPane(ctx context.Context, paneID string) (domain.SelectPaneResult, error) {
	const op = "rex.select_pane"
	sessions, err := b.client.Sessions(ctx, false)
	if err != nil {
		return domain.SelectPaneResult{}, dependencyError(op, "list rex sessions", err)
	}
	target, found := findPane(sessions, func(pane Pane) bool { return pane.ID == paneID })
	if !found {
		return domain.SelectPaneResult{}, domain.ResourceError(domain.ErrorCodeNotFound, op, paneID, "rex terminal was not found", nil)
	}
	if err := b.client.FocusPane(ctx, target.session.ID, paneID); err != nil {
		return domain.SelectPaneResult{}, dependencyError(op, "focus rex terminal", err)
	}
	if err := b.show(ctx, sessions, target); err != nil {
		return domain.SelectPaneResult{}, dependencyError(op, "show rex window", err)
	}
	return domain.SelectPaneResult{
		Window: domain.TmuxWindow{ID: target.window.ID, Name: target.window.name(target.session), Active: true},
		Pane:   domain.TmuxPane{ID: paneID, Active: true},
	}, nil
}

// CurrentProject identifies the window op was launched in.
func (b *Backend) CurrentProject(ctx context.Context) (workspace.Current, bool) {
	if currentPaneID() == "" {
		return workspace.Current{}, false
	}
	sessions, err := b.client.Sessions(ctx, false)
	if err != nil {
		return workspace.Current{}, false
	}
	current, found := currentLocation(sessions)
	if !found {
		return workspace.Current{}, false
	}
	projectID, _ := current.window.project()
	return workspace.Current{ProjectID: projectID, Name: current.window.name(current.session)}, true
}

// currentPaneID returns the terminal op was launched in from REX_BLOCK, which
// Rex sets in every terminal and the Windows proxy forwards into WSL. A tmux
// started from Rex passes the variable on to its own panes, where the tmux
// window is the one that counts.
func currentPaneID() string {
	if os.Getenv("TMUX") != "" {
		return ""
	}
	return os.Getenv("REX_BLOCK")
}

func currentLocation(sessions []Session) (location, bool) {
	id := currentPaneID()
	return findPane(sessions, func(pane Pane) bool { return id != "" && pane.ID == id })
}

// runningSessions lists sessions, or none when no server is running yet:
// creating a session starts it.
func (b *Backend) runningSessions(ctx context.Context) ([]Session, error) {
	sessions, err := b.client.Sessions(ctx, false)
	if notRunning(err) {
		return nil, nil
	}
	return sessions, err
}

func projectTag(projectID, profile string) string {
	return truncate(tagPrefix + projectID + ":" + profile)
}

// project returns the project and opener op recorded in the window.
func (w Window) project() (projectID, profile string) {
	for _, pane := range w.Panes {
		if tag, ok := strings.CutPrefix(pane.Label, tagPrefix); ok {
			projectID, profile, _ = strings.Cut(tag, ":")
			return projectID, profile
		}
	}
	return "", ""
}

// name returns the window's label. Rex labels a window it was given no name
// for after its ID, which says less than the name of its session.
func (w Window) name(session Session) string {
	suffix, generated := strings.CutPrefix(w.Label, "Window ")
	if w.Label == "" || generated && suffix != "" && strings.HasSuffix(w.ID, suffix) {
		return session.Label
	}
	return w.Label
}

// location is a terminal and where it is.
type location struct {
	session Session
	window  Window
	pane    Pane
}

func findPane(sessions []Session, match func(Pane) bool) (location, bool) {
	for _, session := range sessions {
		for _, window := range session.Windows {
			for _, pane := range window.Panes {
				if match(pane) {
					return location{session: session, window: window, pane: pane}, true
				}
			}
		}
	}
	return location{}, false
}

func truncate(label string) string {
	runes := []rune(label)
	if len(runes) > maxLabelLength {
		runes = runes[:maxLabelLength]
	}
	return strings.TrimSpace(string(runes))
}
