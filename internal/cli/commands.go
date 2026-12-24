package cli

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"text/tabwriter"

	actionpolicy "github.com/moutansos/op/internal/action"
	"github.com/moutansos/op/internal/config"
	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/harness"
	"github.com/moutansos/op/internal/herdr"
	"github.com/moutansos/op/internal/notify"
	"github.com/moutansos/op/internal/rex"
	"github.com/moutansos/op/internal/serveproc"
	"github.com/moutansos/op/internal/server"
	"github.com/moutansos/op/internal/state"
	"github.com/moutansos/op/internal/tmux"
	"github.com/moutansos/op/internal/tui"
	"github.com/moutansos/op/internal/workspace"
)

// chooseAnotherProjectID is a selector-only action. It is not a project action ID:
// choosing it opens the project catalog and then that project's action menu
// instead of calling RunProjectAction.
const chooseAnotherProjectID = "choose-another-project"

// Repository viewers run in the current terminal.
const (
	pullRequestsID = "pull-requests"
	issuesID       = "issues"
	ciID           = "ci"
)

// openInSessionIDPrefix marks selector-only items that open the project with
// a configured project opener in the managed session instead of running an
// action in the current terminal.
const openInSessionIDPrefix = "open-in-session:"

type projectMenuMode uint8

const (
	projectActionsOnly projectMenuMode = iota
	currentProjectActions
	currentProjectPicker // prefix+P keeps the catalog's Enter/Tab behavior
	terminalActionsFirst
	defaultOpenerFirst
)

func (r *runner) runLocal(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return r.runDefault(ctx)
	}
	switch args[0] {
	case "dashboard":
		return r.runDashboard(ctx, args[1:])
	case "agents":
		return r.runAgents(ctx, args[1:])
	case "pr", issuesID, ciID:
		return r.runCheckoutViewer(ctx, args[0], args[1:])
	case "serve":
		return r.runServe(ctx, args[1:])
	case "service":
		return r.runService(ctx, args[1:])
	case "notify":
		return r.runNotify(ctx, args[1:])
	case "rex":
		return r.runRex(ctx, args[1:])
	case "projects":
		return r.runProjects(ctx, args[1:])
	case "open":
		return r.runOpen(ctx, args[1:])
	case "clone":
		return r.runClone(ctx, args[1:])
	case "new":
		return r.runNew(ctx, args[1:])
	case "worktree":
		return r.runWorktree(ctx, args[1:])
	default:
		return usageError("unknown command %q; run 'op help' for usage", args[0])
	}
}

func (r *runner) runDefault(ctx context.Context) error {
	multiplexer := r.multiplexer()
	dependencies := []string{"git"}
	if multiplexer == "" || multiplexer == domain.ProjectOpenModeTmux {
		dependencies = append(dependencies, "tmux")
	}
	service, err := r.getService(ctx, dependencies...)
	if err != nil {
		return err
	}
	if multiplexer != "" && !r.globals.noTarget {
		menu := currentProjectActions
		if multiplexer == domain.ProjectOpenModeRex {
			// Rex has no op key binding for switching projects, so this menu does it.
			menu = currentProjectPicker
		}
		if handled, err := r.currentProjectMenu(ctx, service, menu); handled || err != nil {
			return err
		}
	}
	if !r.globals.noTarget {
		return r.chooseProjectToOpen(ctx, service, false)
	}
	ensured, err := service.EnsureMainSession(ctx)
	if err != nil {
		return err
	}
	if ensured.StartDashboard {
		return r.runDashboardTUI(ctx, service)
	}
	return service.AttachOrSwitch(ctx)
}

// A canceled action menu still handled the request; only an unmatched pane
// should fall through to the project catalog.
func (r *runner) currentProjectMenu(ctx context.Context, service Service, menu projectMenuMode) (bool, error) {
	project, found, err := service.ResolveCurrentProject(ctx)
	if err != nil || !found {
		return false, err
	}
	return true, r.runProjectMenu(ctx, service, project, menu)
}

// chooseProjectToOpen starts at the catalog even when invoked from a project window.
func (r *runner) chooseProjectToOpen(ctx context.Context, service Service, openDefault bool) error {
	selection, err := r.selectProject(ctx, service, "open project", openDefault)
	if err != nil || selection == nil {
		return err
	}
	if !openDefault {
		return r.runProjectMenu(ctx, service, selection.Project, terminalActionsFirst)
	}
	if selection.ShowActions {
		return r.runProjectMenu(ctx, service, selection.Project, defaultOpenerFirst)
	}
	return r.openInSession(ctx, service, selection.Project, r.defaultProfile())
}

func (r *runner) openInSession(ctx context.Context, service Service, project domain.Project, profile string) error {
	// AttachOrSwitchTo selects a tmux window below. Other multiplexers show the
	// project themselves, so opening it has to select it.
	deferSelection := r.profileMode(profile).WorkspaceLabel() == ""
	result, err := service.OpenProject(ctx, domain.OpenProjectRequest{ProjectID: project.ID, Profile: profile, DeferSelection: deferSelection})
	if err != nil {
		return err
	}
	r.writeOpenWarnings(result)
	if result.Mode == domain.ProjectOpenModeGUI {
		fmt.Fprintf(r.options.Stdout, "Opened %s with %s.\n", result.Project.Name, result.Profile)
		return nil
	}
	if place := result.Mode.WorkspaceLabel(); place != "" {
		fmt.Fprintf(r.options.Stdout, "Opened %s in %s %s.\n", result.Project.Name, place, result.Window.Name)
		return nil
	}
	return service.AttachOrSwitchTo(ctx, result.Window.ID)
}

func (r *runner) writeOpenWarnings(result domain.OpenProjectResult) {
	for _, warning := range result.Warnings {
		fmt.Fprintf(r.options.Stderr, "warning: %s\n", warning)
	}
}

func (r *runner) sessionOpenerActions() []tui.Action {
	ordered := make([]config.ProjectOpener, 0, len(r.config.ProjectOpeners))
	defaultProfile := r.defaultProfile()
	for _, opener := range r.config.ProjectOpeners {
		if opener.ID == defaultProfile {
			ordered = append([]config.ProjectOpener{opener}, ordered...)
		} else {
			ordered = append(ordered, opener)
		}
	}
	actions := make([]tui.Action, 0, len(ordered))
	for _, opener := range ordered {
		description := fmt.Sprintf("opens in tmux session %q", r.config.Tmux.Session)
		switch opener.Mode {
		case domain.ProjectOpenModeGUI:
			description = "opens as a separate application"
		case domain.ProjectOpenModeHerdr:
			description = "opens in the Herdr session"
		case domain.ProjectOpenModeRex:
			description = fmt.Sprintf("opens as a tab in Rex session %q", r.config.Tmux.Session)
		}
		actions = append(actions, tui.Action{
			Name: opener.Name, ID: openInSessionIDPrefix + opener.ID, Description: description,
			Search: opener.Name + " " + opener.ID + " " + description,
		})
	}
	return actions
}

func (r *runner) selectProject(ctx context.Context, service Service, title string, allowActions bool) (*tui.ProjectSelection, error) {
	projects, err := service.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	selection, err := r.options.SelectProject(ctx, title, projects, allowActions, r.options.Stdin, r.options.Stdout)
	if err != nil {
		return nil, domain.NewError(domain.CodeOf(err), "cli.project", "select project", err)
	}
	return selection, nil
}

func (r *runner) chooseAnotherProject(ctx context.Context, service Service) error {
	selection, err := r.selectProject(ctx, service, "choose project", false)
	if err != nil || selection == nil {
		return err
	}
	return r.runProjectMenu(ctx, service, selection.Project, projectActionsOnly)
}

func (r *runner) runProjectMenu(ctx context.Context, service Service, project domain.Project, menu projectMenuMode) error {
	// Inside Herdr the workspace is the project, so a shell in this terminal and
	// openers that cross into tmux or another application are not offered. A Rex
	// session is an ordinary terminal, so it keeps the full menu.
	inHerdr := r.options.LookupEnv("HERDR_WORKSPACE_ID") != ""
	actions := []tui.Action{{Name: "nvim", ID: actionpolicy.NvimID}}
	if !inHerdr {
		actions = append(actions, tui.Action{Name: "cd-here", ID: actionpolicy.ShellID})
	}
	if r.config.Actions.GUIEditors && !inHerdr {
		actions = append(actions, tui.Action{Name: "vs-code", ID: actionpolicy.CodeID})
	}
	if project.GitState != domain.GitStateNotRepository {
		actions = append(actions, tui.Action{Name: pullRequestsID, ID: pullRequestsID}, tui.Action{Name: issuesID, ID: issuesID},
			tui.Action{Name: ciID, ID: ciID, Search: "ci runs workflows actions pipelines"})
	}
	if menu == currentProjectActions || menu == currentProjectPicker {
		actions = append(actions, tui.Action{Name: "choose-another-project", ID: chooseAnotherProjectID})
	}
	for index, command := range r.config.CustomCommands {
		if err := actionpolicy.ValidateCustomName(command.Name); err != nil {
			return domain.FieldError(domain.ErrorCodeConfig, "cli.action", fmt.Sprintf("customCommands[%d].name", index), err.Error())
		}
		name := strings.ToLower(command.Name)
		if name == issuesID || name == pullRequestsID || name == ciID {
			name += " (custom)"
		}
		actions = append(actions, tui.Action{Name: name, ID: command.Name, Custom: true})
	}
	includeOpeners := !inHerdr && (menu == terminalActionsFirst || menu == defaultOpenerFirst)
	if includeOpeners {
		for index := range actions {
			actions[index].Description = "runs in this terminal"
		}
		openers := r.sessionOpenerActions()
		if menu == defaultOpenerFirst {
			actions = append(openers, actions...)
		} else {
			actions = append(actions, openers...)
		}
	}
	chosen, err := r.options.SelectAction(ctx, "actions for "+project.Name, actions, r.options.Stdin, r.options.Stdout)
	if err != nil {
		return domain.NewError(domain.CodeOf(err), "cli.action", "select project action", err)
	}
	if chosen == nil {
		return nil
	}
	if !chosen.Custom {
		switch chosen.ID {
		case chooseAnotherProjectID:
			if menu == currentProjectPicker {
				return r.chooseProjectToOpen(ctx, service, true)
			}
			return r.chooseAnotherProject(ctx, service)
		case pullRequestsID:
			return r.options.RunPullRequestTUI(ctx, r.options.NewPullRequestService(project.Path))
		case issuesID:
			return r.options.RunIssuesTUI(ctx, project.Path)
		case ciID:
			return r.options.RunCITUI(ctx, project.Path)
		}
		if profile, found := strings.CutPrefix(chosen.ID, openInSessionIDPrefix); found && includeOpeners {
			return r.openInSession(ctx, service, project, profile)
		}
	}
	result, err := service.RunProjectAction(ctx, domain.RunProjectActionRequest{ProjectID: project.ID, Action: chosen.ID})
	if err != nil {
		return err
	}
	fmt.Fprintf(r.options.Stdout, "Started %s for %s.\n", result.Action, result.Project.Name)
	return nil
}

func (r *runner) runDashboard(ctx context.Context, args []string) error {
	usage := func() { fmt.Fprintln(r.options.Stdout, "Usage: op dashboard") }
	positionals, err := parseFlags("dashboard", args, nil, usage, func(*flag.FlagSet) {})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usageError("dashboard accepts no arguments")
	}
	dependencies := []string{"git"}
	usesTmux := r.profileMode("").WorkspaceLabel() == ""
	if usesTmux {
		dependencies = append(dependencies, "tmux")
	}
	service, err := r.getService(ctx, dependencies...)
	if err != nil {
		return err
	}
	if usesTmux {
		if _, err := service.EnsureMainSession(ctx); err != nil {
			return err
		}
	}
	refreshGitStatusInBackground(ctx, service)
	return r.runDashboardTUI(ctx, service)
}

// refreshGitStatusInBackground lets long-running commands keep repository
// state warm so project listings never wait on git.
func refreshGitStatusInBackground(ctx context.Context, service Service) {
	if refresher, ok := service.(interface{ RefreshGitStatusInBackground(context.Context) }); ok {
		refresher.RefreshGitStatusInBackground(ctx)
	}
}

func (r *runner) runAgents(ctx context.Context, args []string) error {
	usage := func() { fmt.Fprintln(r.options.Stdout, "Usage: op agents") }
	positionals, err := parseFlags("agents", args, nil, usage, func(*flag.FlagSet) {})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usageError("agents accepts no arguments")
	}
	var dependencies []string
	if r.profileMode("").WorkspaceLabel() == "" {
		dependencies = append(dependencies, "tmux")
	}
	service, err := r.getService(ctx, dependencies...)
	if err != nil {
		return err
	}
	return r.options.RunAgentsTUI(ctx, service, tui.Options{
		TmuxRefreshInterval:  r.config.Stats.TmuxRefreshInterval.Duration,
		StatsRefreshInterval: r.config.Stats.RefreshInterval.Duration,
		SnapshotCachePath:    r.snapshotCachePath(),
	})
}

// runCheckoutViewer opens a repository viewer without starting a tmux session.
func (r *runner) runCheckoutViewer(ctx context.Context, command string, args []string) error {
	usage := func() { fmt.Fprintf(r.options.Stdout, "Usage: op %s [--directory DIR]\n", command) }
	var directory string
	positionals, err := parseFlags(command, args, map[string]optionKind{"--directory": valueOption}, usage, func(set *flag.FlagSet) {
		set.StringVar(&directory, "directory", "", "checkout directory")
	})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usageError("%s accepts no arguments", command)
	}
	if _, err := r.options.LookPath("git"); err != nil {
		return domain.ResourceError(domain.ErrorCodeDependency, "cli.dependencies", "git", "git executable was not found in PATH", err)
	}
	if directory == "" {
		directory, err = r.checkoutDirectory(ctx)
		if err != nil {
			return err
		}
	}
	if command == ciID {
		return r.options.RunCITUI(ctx, directory)
	}
	if command == issuesID {
		return r.options.RunIssuesTUI(ctx, directory)
	}
	return r.options.RunPullRequestTUI(ctx, r.options.NewPullRequestService(directory))
}

// checkoutDirectory is the working directory, unless a checkout popup recorded
// where it was opened from. When the pane shows an OpenCode session, the
// session's working directory comes first: the session may have moved to a
// worktree while the TUI stayed where it started, and the pull request to
// find and merge is the one for that worktree's branch. tmux starts the popup
// in $HOME when it cannot enter the pane path, and $HOME may itself be a
// repository, so the pane path wins over the working directory when it is a
// repository. The project window's checkout is next. An agent session can be
// showing that checkout while its process is not inside a repository. Rex starts
// the popup in the pane path itself, so there only the project is looked up.
func (r *runner) checkoutDirectory(ctx context.Context) (string, error) {
	cwd, err := r.options.Getwd()
	if err != nil {
		return "", domain.NewError(domain.ErrorCodeInternal, "cli.checkout", "read working directory", err)
	}
	pane := strings.TrimSpace(r.options.LookupEnv(tmux.PanePathEnv))
	project := strings.TrimSpace(r.options.LookupEnv(tmux.ProjectPathEnv))
	if pane == "" && project == "" {
		if r.multiplexer() == domain.ProjectOpenModeRex && !r.insideGitRepository(ctx, cwd) {
			if service, err := r.getService(ctx); err == nil {
				if current, found, err := service.ResolveCurrentProject(ctx); err == nil && found {
					return current.Path, nil
				}
			}
		}
		return cwd, nil
	}
	session := r.openCodeSessionDirectory(ctx, pane)
	for _, candidate := range checkoutCandidates(session, pane, cwd, project) {
		if r.insideGitRepository(ctx, candidate) {
			return candidate, nil
		}
	}
	return cwd, nil
}

// checkoutCandidates returns the non-empty directories in order, without
// repeats.
func checkoutCandidates(directories ...string) []string {
	var candidates []string
	seen := make(map[string]bool, len(directories))
	for _, candidate := range directories {
		candidate = strings.TrimSpace(candidate)
		if candidate == "" || seen[candidate] {
			continue
		}
		seen[candidate] = true
		candidates = append(candidates, candidate)
	}
	return candidates
}

func (r *runner) insideGitRepository(ctx context.Context, directory string) bool {
	var stdout, stderr bytes.Buffer
	err := r.options.RunCommand(ctx, "git", []string{"-C", directory, "rev-parse", "--is-inside-work-tree"}, &stdout, &stderr)
	return err == nil && strings.TrimSpace(stdout.String()) == "true"
}

func (r *runner) runDashboardTUI(ctx context.Context, service Service) error {
	if r.config.Server.Enabled {
		return r.runServingDashboard(ctx, service)
	}
	if r.config.Server.State.ParentURL != "" {
		return r.runParentDashboard(ctx, service)
	}
	return r.runDashboardUI(ctx, service, nil)
}

func (r *runner) runDashboardUI(ctx context.Context, service Service, tracker *state.Tracker) error {
	openers := make([]tui.ProjectOpener, 0, len(r.config.ProjectOpeners))
	for _, opener := range r.config.ProjectOpeners {
		openers = append(openers, tui.ProjectOpener{ID: opener.ID, Name: opener.Name, Mode: opener.Mode})
	}
	options := tui.Options{
		DefaultProfile:         r.defaultProfile(),
		ProjectOpeners:         openers,
		ProjectRefreshInterval: r.config.Stats.TmuxRefreshInterval.Duration,
		TmuxRefreshInterval:    r.config.Stats.TmuxRefreshInterval.Duration,
		StatsRefreshInterval:   r.config.Stats.RefreshInterval.Duration,
		SnapshotCachePath:      r.snapshotCachePath(),
	}
	if tracker != nil && tracker.Connection().EventsURL != "" {
		options.ParentStatus = func() tui.ParentLink {
			link := tracker.Connection()
			return tui.ParentLink{State: string(link.State), Detail: link.Detail}
		}
	}
	return r.options.RunTUI(ctx, service, options)
}

func (r *runner) runServe(ctx context.Context, args []string) error {
	var check bool
	usage := func() {
		fmt.Fprintln(r.options.Stdout, `Usage: op serve [--check]

  --check  validate the configuration and server settings without listening

Run op restart (or send SIGUSR1) to restart in place with a rebuilt binary or
new config. The replacement is checked first; if the check fails, the running
server keeps serving.`)
	}
	positionals, err := parseFlags("serve", args, map[string]optionKind{"--check": boolOption}, usage, func(set *flag.FlagSet) {
		set.BoolVar(&check, "check", false, "validate without listening")
	})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usageError("serve accepts no arguments")
	}
	if check {
		service, err := r.getService(ctx)
		if err != nil {
			return err
		}
		if err := r.checkServe(service); err != nil {
			return err
		}
		fmt.Fprintln(r.options.Stdout, "op serve: configuration OK")
		return nil
	}
	serveCtx, cancel := r.options.Signals(ctx)
	defer cancel()
	// Listen for restart requests before slower startup work so an early
	// request is not fatal.
	requests, stopRequests := r.options.RestartRequests()
	runCtx, stopRun := context.WithCancel(serveCtx)
	defer stopRun()
	var restarting atomic.Bool
	go r.watchRestartRequests(runCtx, requests, func() {
		restarting.Store(true)
		stopRun()
	})
	service, err := r.getService(runCtx)
	if err == nil {
		refreshGitStatusInBackground(runCtx, service)
		err = r.serveRuntime(runCtx, service, nil)
	}
	if !restarting.Load() || serveCtx.Err() != nil || (err != nil && !errors.Is(err, context.Canceled)) {
		stopRequests()
		return err
	}
	// The listener and background work have stopped, so the new image can
	// bind. The restart handler stays installed so a repeated request cannot
	// kill the process before exec.
	fmt.Fprintln(r.options.Stderr, "op serve: restarting")
	return r.options.Reexec()
}

// watchRestartRequests calls restart once a requested replacement passes its
// startup check. Rejections are recorded for op restart to report.
func (r *runner) watchRestartRequests(ctx context.Context, requests <-chan os.Signal, restart func()) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-requests:
		}
		fmt.Fprintln(r.options.Stderr, "op serve: restart requested; checking the replacement")
		err := r.options.CheckReplacement(ctx)
		if ctx.Err() != nil {
			return
		}
		if err == nil {
			restart()
			return
		}
		fmt.Fprintf(r.options.Stderr, "op serve: restart aborted, still serving: %v\n", err)
		if err := serveproc.WriteRestartError(runtimeDir(r.options.LookupEnv), os.Getpid(), err); err != nil {
			fmt.Fprintf(r.options.Stderr, "op serve: record restart failure: %v\n", err)
		}
	}
}

// checkServe validates everything serve needs before it binds its listener.
func (r *runner) checkServe(service domain.Service) error {
	options, _, _, err := r.serverOptions(service)
	if err != nil {
		return err
	}
	if runs, ok := options.Harness.(*harness.Service); ok {
		runs.Close()
	}
	srv, err := server.NewServer(service, options)
	if err != nil {
		return err
	}
	srv.Close()
	if options.TLSCertFile != "" {
		if _, err := tls.LoadX509KeyPair(options.TLSCertFile, options.TLSKeyFile); err != nil {
			return domain.ResourceError(domain.ErrorCodeConfig, "cli.serve", options.TLSCertFile, "load TLS certificate: "+err.Error(), err)
		}
	}
	return nil
}

func (r *runner) newStateTracker(service domain.Service) (*state.Tracker, *notify.Service, error) {
	instanceID, err := stateInstanceID(r.config.Server.State.InstanceID)
	if err != nil {
		return nil, nil, err
	}
	stateConfig := r.config.Server.State
	parentToken := strings.TrimSpace(r.options.LookupEnv("OP_PARENT_TOKEN"))
	if parentToken == "" {
		parentToken = stateConfig.ParentToken
	}
	tracker, err := state.New(service, state.Options{
		InstanceID: instanceID, ParentURL: stateConfig.ParentURL, ParentEventsURL: stateConfig.ParentEventsURL, ParentToken: parentToken,
		RefreshInterval:   stateConfig.RefreshInterval.Duration,
		HeartbeatInterval: stateConfig.HeartbeatInterval.Duration,
		StaleAfter:        stateConfig.StaleAfter.Duration,
	})
	if err != nil {
		return nil, nil, err
	}
	if !r.config.Notifications.Enabled {
		return tracker, nil, nil
	}
	logger := slog.New(slog.NewTextHandler(r.options.Stderr, nil))
	notifyService, err := notify.New(notifyOptions(r.config.Notifications, logger))
	if err != nil {
		return nil, nil, err
	}
	notifyService.Notifier.SetObserver(tracker.Observe)
	return tracker, notifyService, nil
}

func (r *runner) runParentWork(ctx context.Context, tracker *state.Tracker, notifyService *notify.Service) {
	if notifyService != nil {
		logger := slog.New(slog.NewTextHandler(r.options.Stderr, nil))
		if r.config.Notifications.OpenCode.BaseURL != "" {
			go func() {
				if err := notifyService.WatchOpenCode(ctx); err != nil && ctx.Err() == nil {
					logger.Error("opencode notification watcher stopped", "err", err)
				}
			}()
		}
		if r.config.Notifications.OpenCode2.Enabled {
			go func() {
				if err := notifyService.WatchOpenCode2(ctx); err != nil && ctx.Err() == nil {
					logger.Error("opencode2 notification watcher stopped", "err", err)
				}
			}()
		}
	}
	_ = tracker.Run(ctx)
}

// serverOptions builds the API server settings along with the state tracker
// and notifications it hosts.
func (r *runner) serverOptions(service domain.Service) (server.Options, *state.Tracker, *notify.Service, error) {
	token, err := r.apiToken()
	if err != nil {
		return server.Options{}, nil, nil, err
	}
	if token == "" {
		return server.Options{}, nil, nil, domain.FieldError(domain.ErrorCodeConfig, "cli.serve", "token", "OP_API_TOKEN, server.token, or a non-empty server token file is required")
	}
	options := server.DefaultOptions()
	options.ListenAddress = r.config.Server.Listen
	options.Token = token
	options.TLSCertFile = r.config.Server.TLSCertFile
	options.TLSKeyFile = r.config.Server.TLSKeyFile
	options.Version = r.options.Version.Version
	tracker, notifyService, err := r.newStateTracker(service)
	if err != nil {
		return server.Options{}, nil, nil, err
	}
	options.State = tracker
	options.Logger = slog.New(slog.NewTextHandler(r.options.Stderr, nil))
	runs, err := r.newHarnessService(service, options.Logger)
	if err != nil {
		return server.Options{}, nil, nil, err
	}
	options.Harness = runs
	if notifyService != nil && r.config.Notifications.Ingest.Enabled {
		options.NotifyIngest = notifyService.Ingest
	}
	return options, tracker, notifyService, nil
}

// serveRuntime is shared by the dashboard and the standalone serve command.
func (r *runner) serveRuntime(ctx context.Context, service domain.Service, ready func(*state.Tracker)) error {
	options, tracker, notifyService, err := r.serverOptions(service)
	if err != nil {
		return err
	}
	serveCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	if runs, ok := options.Harness.(*harness.Service); ok {
		runsDone := make(chan struct{})
		go func() { defer close(runsDone); runs.Run(serveCtx) }()
		defer func() { cancel(); <-runsDone }()
	}
	stateDone := make(chan struct{})
	started := false
	options.OnListening = func() {
		started = true
		go func() { defer close(stateDone); r.runParentWork(serveCtx, tracker, notifyService) }()
		if ready != nil {
			ready(tracker)
		}
	}
	defer func() {
		cancel()
		if started {
			<-stateDone
		}
	}()
	return r.options.RunServer(serveCtx, service, options)
}

func notifyOptions(config config.NotificationsConfig, logger *slog.Logger) notify.Options {
	providers := make([]notify.ProviderConfig, 0, len(config.Providers))
	for _, provider := range config.Providers {
		if !provider.Enabled {
			continue
		}
		providers = append(providers, notify.ProviderConfig{
			Type:            provider.Type,
			WebhookURL:      provider.WebhookURL,
			URL:             provider.URL,
			Method:          provider.Method,
			Headers:         provider.Headers,
			Token:           provider.Token,
			MaxHops:         provider.MaxHops,
			Timeout:         provider.Timeout.Duration,
			MuxplaneURL:     config.Muxplane.URL,
			MuxplaneMachine: config.Muxplane.Machine,
		})
	}
	return notify.Options{
		Debounce:          config.Debounce.Duration,
		IgnoreDirectories: config.IgnoreDirectories,
		OpenCode: notify.OpenCodeConfig{
			BaseURL:        config.OpenCode.BaseURL,
			DesktopBaseURL: config.OpenCode.DesktopBaseURL,
			Username:       config.OpenCode.Username,
			Password:       config.OpenCode.Password,
		},
		OpenCode2: notify.OpenCode2Config{
			Enabled:        config.OpenCode2.Enabled,
			BaseURL:        config.OpenCode2.BaseURL,
			DesktopBaseURL: config.OpenCode2.DesktopBaseURL,
			ServerURL:      config.OpenCode2.ServerURL,
			Password:       config.OpenCode2.Password,
			WindowsHost:    config.OpenCode2.WindowsHost,
		},
		Providers: providers,
		Logger:    logger,
	}
}

func (r *runner) runNotify(ctx context.Context, args []string) error {
	usage := func() {
		fmt.Fprintln(r.options.Stdout, "Usage: op notify install-claude|install-grok|install-codex|install-copilot [--source DIR] [--target DIR]")
	}
	if len(args) == 0 {
		return usageError("notify requires a subcommand")
	}
	kind, ok := notifyInstallKind(args[0])
	if !ok {
		if args[0] == "--help" || args[0] == "-h" {
			usage()
			return errHelp
		}
		return usageError("unknown notify subcommand %q", args[0])
	}
	var source, target string
	positionals, err := parseFlags("notify", args[1:], map[string]optionKind{"--source": valueOption, "--target": valueOption}, usage, func(set *flag.FlagSet) {
		set.StringVar(&source, "source", "", "plugin source directory")
		set.StringVar(&target, "target", "", "install target directory")
	})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usageError("notify %s accepts no arguments", args[0])
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	summary, err := notify.InstallPlugin(notify.InstallOptions{
		Kind:        kind,
		SourceDir:   source,
		TargetDir:   target,
		HomeDir:     home,
		CopilotHome: strings.TrimSpace(r.options.LookupEnv("COPILOT_HOME")),
	})
	if err != nil {
		return err
	}
	fmt.Fprintln(r.options.Stdout, summary)
	fmt.Fprintln(r.options.Stdout)
	fmt.Fprintln(r.options.Stdout, notifyInstallNextSteps(kind, r.config.Server.Listen))
	return nil
}

func notifyInstallKind(command string) (notify.InstallKind, bool) {
	switch command {
	case "install-claude":
		return notify.InstallClaude, true
	case "install-grok":
		return notify.InstallGrok, true
	case "install-codex":
		return notify.InstallCodex, true
	case "install-copilot":
		return notify.InstallCopilot, true
	default:
		return "", false
	}
}

func notifyInstallNextSteps(kind notify.InstallKind, listen string) string {
	if listen == "" {
		listen = "127.0.0.1:8787"
	}
	url := "http://" + listen
	switch kind {
	case notify.InstallClaude:
		return "Next steps:\n  1. Enable notifications.ingest and run op serve\n  2. Restart Claude Code or run /reload-plugins\n  3. Set the plugin notifier URL to " + url + " (ingest does not need the API token)"
	case notify.InstallGrok:
		return "Next steps:\n  1. Enable notifications.ingest and run op serve\n  2. Restart Grok or run /plugins reload\n  3. export OC_NOTIFIER_URL=" + url + " when serve is not on 127.0.0.1:8787"
	case notify.InstallCodex:
		return "Next steps:\n  1. Enable notifications.ingest and run op serve\n  2. In Codex, run /hooks and trust the oc-notifier Stop + PermissionRequest hooks\n  3. export OC_NOTIFIER_URL=" + url + " when serve is not on 127.0.0.1:8787"
	default:
		return "Next steps:\n  1. Enable notifications.ingest and run op serve\n  2. Restart Copilot CLI so hooks reload\n  3. export OC_NOTIFIER_URL=" + url + " when serve is not on 127.0.0.1:8787"
	}
}

func (r *runner) runRex(ctx context.Context, args []string) error {
	usage := func() {
		fmt.Fprintln(r.options.Stdout, `Usage: op rex install-keys [--target DIR] [--op PATH] [--force]

Binds ctrl+b P (project menu) and ctrl+b R (pull requests) in Rex. The bindings
are written to op.lua beside Rex's init.lua, which is changed to load them.`)
	}
	if len(args) == 0 {
		return usageError("rex requires a subcommand; run 'op rex --help' for usage")
	}
	if args[0] == "--help" || args[0] == "-h" {
		usage()
		return errHelp
	}
	if args[0] != "install-keys" {
		return usageError("unknown rex subcommand %q", args[0])
	}
	var options rex.KeysOptions
	positionals, err := parseFlags("rex install-keys", args[1:], map[string]optionKind{"--target": valueOption, "--op": valueOption, "--force": boolOption}, usage, func(set *flag.FlagSet) {
		set.StringVar(&options.Directory, "target", "", "Rex configuration directory")
		set.StringVar(&options.Op, "op", "", "op executable the keys run")
		set.BoolVar(&options.Force, "force", false, "replace an op.lua that op did not write")
	})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usageError("rex install-keys accepts no arguments")
	}
	if options.Directory, err = workspace.LocalPath(ctx, options.Directory); err != nil {
		return err
	}
	result, err := rex.InstallKeys(ctx, rex.Client{}, options)
	if result.KeysPath == "" {
		return err
	}
	fmt.Fprintf(r.options.Stdout, "Installed Rex key bindings at %s\n", result.KeysPath)
	if result.Linked {
		fmt.Fprintf(r.options.Stdout, "Added require(\"op\") to %s\n", result.ConfigPath)
	}
	if err != nil {
		return err
	}
	if result.Reloaded {
		fmt.Fprintln(r.options.Stdout, "Reloaded Rex. Press ctrl+b P for the project menu or ctrl+b R for pull requests.")
	} else {
		fmt.Fprintln(r.options.Stdout, "Rex loads them when it starts, or when you run rex config reload.")
	}
	return nil
}

func (r *runner) apiToken() (string, error) {
	if token := strings.TrimSpace(r.options.LookupEnv("OP_API_TOKEN")); token != "" {
		return token, nil
	}
	if token := strings.TrimSpace(r.config.Server.Token); token != "" {
		return token, nil
	}
	if r.config.Server.TokenFile == "" {
		return "", nil
	}
	data, err := r.options.ReadFile(r.config.Server.TokenFile)
	if err != nil {
		return "", domain.ResourceError(domain.ErrorCodeConfig, "cli.token", r.config.Server.TokenFile, "read API token file", err)
	}
	return strings.TrimSpace(string(data)), nil
}

func (r *runner) runProjects(ctx context.Context, args []string) error {
	var jsonOutput, interactive, popup bool
	usage := func() { fmt.Fprintln(r.options.Stdout, "Usage: op projects [--json | --select [--popup]]") }
	positionals, err := parseFlags("projects", args, map[string]optionKind{"--json": boolOption, "--select": boolOption, "--popup": boolOption}, usage, func(set *flag.FlagSet) {
		set.BoolVar(&jsonOutput, "json", false, "write projects as JSON")
		set.BoolVar(&interactive, "select", false, "open a project interactively")
		set.BoolVar(&popup, "popup", false, "start at the menu of the project the popup is over")
	})
	if err != nil {
		return err
	}
	if len(positionals) != 0 {
		return usageError("projects accepts no arguments")
	}
	if interactive && jsonOutput {
		return usageError("projects --select and --json cannot be combined")
	}
	if popup && !interactive {
		return usageError("projects --popup requires --select")
	}
	service, err := r.getService(ctx, "git")
	if err != nil {
		return err
	}
	if interactive {
		// Prefix+P passes the focused pane and client through the popup in tmux,
		// and --popup in Rex, where the popup belongs to the tab it is over. A
		// direct `op projects --select` still requests the catalog explicitly.
		if !r.globals.noTarget && (popup || r.options.LookupEnv(tmux.PopupClientPIDEnv) != "") {
			if handled, err := r.currentProjectMenu(ctx, service, currentProjectPicker); handled || err != nil {
				return err
			}
		}
		return r.chooseProjectToOpen(ctx, service, true)
	}
	projects, err := service.ListProjects(ctx)
	if err != nil {
		return err
	}
	if jsonOutput {
		if projects == nil {
			projects = []domain.Project{}
		}
		return writeJSON(r.options.Stdout, projects)
	}
	writer := tabwriter.NewWriter(r.options.Stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(writer, "ID\tNAME\tKIND\tPATH")
	for _, project := range projects {
		fmt.Fprintf(writer, "%s\t%s\t%s\t%s\n", project.ID, project.Name, project.Kind, project.Path)
	}
	return writer.Flush()
}

func (r *runner) runOpen(ctx context.Context, args []string) error {
	var profile string
	var newInstance bool
	usage := func() {
		fmt.Fprintln(r.options.Stdout, "Usage: op open <project ID or exact name> [--profile NAME] [--new-instance]")
	}
	positionals, err := parseFlags("open", args, map[string]optionKind{"--profile": valueOption, "--new-instance": boolOption}, usage, func(set *flag.FlagSet) {
		set.StringVar(&profile, "profile", "", "project opener profile")
		set.BoolVar(&newInstance, "new-instance", false, "create another project window")
	})
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return usageError("open requires exactly one project ID or exact name")
	}
	if profile == "" {
		profile = r.defaultProfile()
	}
	dependencies := append([]string{"git"}, r.profileDependencies(profile)...)
	service, err := r.getService(ctx, dependencies...)
	if err != nil {
		return err
	}
	project, err := resolveProject(ctx, service, positionals[0])
	if err != nil {
		return err
	}
	result, err := service.OpenProject(ctx, domain.OpenProjectRequest{ProjectID: project.ID, Profile: profile, NewInstance: newInstance})
	if err != nil {
		return err
	}
	r.writeOpenWarnings(result)
	if result.Mode == domain.ProjectOpenModeGUI {
		fmt.Fprintf(r.options.Stdout, "Opened %s with %s\n", result.Project.Name, result.Profile)
		return nil
	}
	if place := result.Mode.WorkspaceLabel(); place != "" {
		verb := "Opened"
		if result.Reused {
			verb = "Selected"
		}
		fmt.Fprintf(r.options.Stdout, "%s %s in %s %s\n", verb, result.Project.Name, place, result.Window.Name)
		return nil
	}
	fmt.Fprintf(r.options.Stdout, "Opened %s in window %s", result.Project.Name, result.Window.Name)
	if result.Reused {
		fmt.Fprint(r.options.Stdout, " (existing)")
	}
	fmt.Fprintln(r.options.Stdout)
	return nil
}

func (r *runner) runClone(ctx context.Context, args []string) error {
	var directory, profile string
	var open bool
	usage := func() {
		fmt.Fprintln(r.options.Stdout, "Usage: op clone <url> [--directory NAME] [--open] [--profile NAME]")
	}
	positionals, err := parseFlags("clone", args, map[string]optionKind{"--directory": valueOption, "--open": boolOption, "--profile": valueOption}, usage, func(set *flag.FlagSet) {
		set.StringVar(&directory, "directory", "", "destination directory name")
		set.BoolVar(&open, "open", false, "open after cloning")
		set.StringVar(&profile, "profile", "", "project opener profile")
	})
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return usageError("clone requires exactly one repository URL")
	}
	if err := validateProfileOption(profile, open, "cli.clone"); err != nil {
		return err
	}
	dependencies := []string{"git"}
	if open {
		if profile == "" {
			profile = r.defaultProfile()
		}
		dependencies = append(dependencies, r.profileDependencies(profile)...)
	}
	service, err := r.getService(ctx, dependencies...)
	if err != nil {
		return err
	}
	result, err := service.CloneProject(ctx, domain.CloneRequest{URL: positionals[0], Directory: directory, OpenOnFinish: open, Profile: profile})
	if err != nil {
		return err
	}
	fmt.Fprintf(r.options.Stdout, "Cloned %s to %s.\n", result.Project.Name, result.Project.Path)
	return nil
}

func (r *runner) runNew(ctx context.Context, args []string) error {
	var profile string
	var open bool
	usage := func() { fmt.Fprintln(r.options.Stdout, "Usage: op new <name> [--open] [--profile NAME]") }
	positionals, err := parseFlags("new", args, map[string]optionKind{"--open": boolOption, "--profile": valueOption}, usage, func(set *flag.FlagSet) {
		set.BoolVar(&open, "open", false, "open after creating")
		set.StringVar(&profile, "profile", "", "project opener profile")
	})
	if err != nil {
		return err
	}
	if len(positionals) != 1 {
		return usageError("new requires exactly one project name")
	}
	if err := validateProfileOption(profile, open, "cli.new"); err != nil {
		return err
	}
	dependencies := []string{"git"}
	if open {
		if profile == "" {
			profile = r.defaultProfile()
		}
		dependencies = append(dependencies, r.profileDependencies(profile)...)
	}
	service, err := r.getService(ctx, dependencies...)
	if err != nil {
		return err
	}
	result, err := service.CreateProject(ctx, domain.CreateProjectRequest{Name: positionals[0], OpenOnFinish: open, Profile: profile})
	if err != nil {
		return err
	}
	fmt.Fprintf(r.options.Stdout, "Created %s at %s.\n", result.Project.Name, result.Project.Path)
	return nil
}

func (r *runner) runWorktree(ctx context.Context, args []string) error {
	var directory, profile string
	var open bool
	usage := func() {
		fmt.Fprintln(r.options.Stdout, "Usage: op worktree <project> <branch> [--directory NAME] [--open] [--profile NAME]")
	}
	positionals, err := parseFlags("worktree", args, map[string]optionKind{"--directory": valueOption, "--open": boolOption, "--profile": valueOption}, usage, func(set *flag.FlagSet) {
		set.StringVar(&directory, "directory", "", "worktree directory name")
		set.BoolVar(&open, "open", false, "open after creating")
		set.StringVar(&profile, "profile", "", "project opener profile")
	})
	if err != nil {
		return err
	}
	if len(positionals) != 2 {
		return usageError("worktree requires a project and branch")
	}
	if err := validateProfileOption(profile, open, "cli.worktree"); err != nil {
		return err
	}
	dependencies := []string{"git"}
	if open {
		if profile == "" {
			profile = r.defaultProfile()
		}
		dependencies = append(dependencies, r.profileDependencies(profile)...)
	}
	service, err := r.getService(ctx, dependencies...)
	if err != nil {
		return err
	}
	project, err := resolveProject(ctx, service, positionals[0])
	if err != nil {
		return err
	}
	result, err := service.CreateWorktree(ctx, domain.CreateWorktreeRequest{
		ProjectID: project.ID, Branch: positionals[1], Directory: directory, OpenOnFinish: open, Profile: profile,
	})
	if err != nil {
		return err
	}
	fmt.Fprintf(r.options.Stdout, "Created worktree %s at %s.\n", result.Project.Name, result.Project.Path)
	return nil
}

func validateProfileOption(profile string, open bool, op string) error {
	if profile != "" && !open {
		return domain.FieldError(domain.ErrorCodeInvalidArgument, op, "profile", "requires --open")
	}
	return nil
}

// profileDependencies lists executables an opener needs beyond git. Herdr is
// reached through its Windows executable even when op itself runs in WSL. Rex
// is not listed because its installer leaves it out of PATH, so opening a
// project looks for it instead.
func (r *runner) profileDependencies(profile string) []string {
	switch r.profileMode(profile) {
	case domain.ProjectOpenModeTmux:
		return []string{"tmux"}
	case domain.ProjectOpenModeHerdr:
		return []string{herdr.DefaultExecutable}
	default:
		return nil
	}
}

// multiplexer returns the one op runs in, or empty in a plain terminal. A tmux
// started from Herdr or Rex passes their variables on to its panes, so tmux is
// checked first. Rex's own REX_BLOCK does not reach a WSL shell started by hand,
// but TERM_PROGRAM does.
func (r *runner) multiplexer() domain.ProjectOpenMode {
	switch {
	case r.options.LookupEnv("TMUX") != "":
		return domain.ProjectOpenModeTmux
	case r.options.LookupEnv("HERDR_WORKSPACE_ID") != "":
		return domain.ProjectOpenModeHerdr
	case r.options.LookupEnv("REX_BLOCK") != "" || r.options.LookupEnv("TERM_PROGRAM") == "rex":
		return domain.ProjectOpenModeRex
	default:
		return ""
	}
}

// defaultProfile returns the opener to use when none is chosen. It follows the
// multiplexer op runs in: the configured default applies when it opens there, and
// the first opener that does applies otherwise. A GUI default belongs to no
// multiplexer, so it always applies.
func (r *runner) defaultProfile() string {
	configured := r.config.Tmux.DefaultProfile
	multiplexer := r.multiplexer()
	mode := r.profileMode(configured)
	if multiplexer == "" || mode == multiplexer || mode == domain.ProjectOpenModeGUI {
		return configured
	}
	for _, opener := range r.config.ProjectOpeners {
		if opener.Mode == multiplexer {
			return opener.ID
		}
	}
	return configured
}

func (r *runner) profileMode(profile string) domain.ProjectOpenMode {
	if profile == "" {
		profile = r.defaultProfile()
	}
	for _, opener := range r.config.ProjectOpeners {
		if opener.ID == profile {
			return opener.Mode
		}
	}
	return ""
}

func resolveProject(ctx context.Context, service domain.Service, value string) (domain.Project, error) {
	projects, err := service.ListProjects(ctx)
	if err != nil {
		return domain.Project{}, err
	}
	for _, project := range projects {
		if project.ID == value {
			return project, nil
		}
	}
	for _, project := range projects {
		if project.Name == value {
			return project, nil
		}
	}
	return domain.Project{}, domain.ResourceError(domain.ErrorCodeNotFound, "cli.resolve_project", value, "project ID or exact name was not found", nil)
}

func writeJSON(writer io.Writer, value any) error {
	encoder := json.NewEncoder(writer)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}
