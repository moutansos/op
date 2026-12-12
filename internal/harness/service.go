package harness

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/moutansos/op/internal/agents"
	"github.com/moutansos/op/internal/domain"
)

type Options struct {
	// Enabled lets POST /v1/runs start runs. Listing harnesses works either way.
	Enabled bool
	// MaxActive caps runs that have not been stopped.
	MaxActive int
	// StatePath is the JSON file runs are kept in across restarts.
	StatePath string
	// RunRoot holds each run's state and scratch directory.
	RunRoot string
	// TmuxSocket and TmuxSession are op's tmux server and managed session.
	// Visible runs open a window in that session.
	TmuxSocket  string
	TmuxSession string
	Projects    func(context.Context) ([]domain.Project, error)
	// NewAgentDetector makes the detector that classifies what a
	// tmux-hosted agent is doing. Each run gets its own, since a detector
	// compares a pane with its previous sample. Without one, a live run is
	// reported as running.
	NewAgentDetector func() (*agents.Detector, error)
	Foreground       func(int32) agents.Foreground
	Runner           Runner
	Inventory        *Detector
	Logger           *slog.Logger
	Now              func() time.Time
	NewID            func() string
}

const (
	defaultMaxActive = 8
	retainedRuns     = 200
	launchTimeout    = 10 * time.Minute
	// checkTimeout keeps a check inside the server's 30 second write timeout,
	// so a slow harness gets an error answer rather than a dropped connection.
	checkTimeout   = 20 * time.Second
	sampleInterval = 3 * time.Second
	// OpenCode runs are checked through three CLI calls, so less often.
	openCodeSampleEvery = 4
)

const needsStopDetail = "; stop the run to clean up"

type Service struct {
	opts       Options
	workspaces workspaces
	ctx        context.Context
	cancel     context.CancelFunc
	wg         sync.WaitGroup

	detectMu  sync.Mutex
	detectors map[string]*runDetector

	mu   sync.Mutex
	runs map[string]*Run
	// corrupt is set when the runs file could not be read. It is moved
	// aside on the first save rather than at load, so op serve --check
	// leaves it alone.
	corrupt bool
}

type runDetector struct {
	mu       sync.Mutex
	detector *agents.Detector
}

func New(opts Options) (*Service, error) {
	if opts.Runner == nil {
		opts.Runner = ExecRunner{}
	}
	if opts.Inventory == nil {
		opts.Inventory = NewDetector(opts.Runner)
	}
	if opts.MaxActive <= 0 {
		opts.MaxActive = defaultMaxActive
	}
	if opts.RunRoot == "" {
		opts.RunRoot = defaultRunRoot()
	}
	if opts.Foreground == nil {
		opts.Foreground = agents.ResolveForeground
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.NewID == nil {
		opts.NewID = newRunID
	}
	git, _ := exec.LookPath("git")
	if git == "" {
		if found := candidates(searchDirectories(os.Getenv("PATH"), ""), "git"); len(found) > 0 {
			git = found[0]
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		opts:       opts,
		workspaces: workspaces{root: opts.RunRoot, runner: opts.Runner, git: git, path: SearchPath()},
		ctx:        ctx,
		cancel:     cancel,
		runs:       map[string]*Run{},
		detectors:  map[string]*runDetector{},
	}
	if err := s.load(); err != nil {
		cancel()
		return nil, err
	}
	return s, nil
}

func (s *Service) logInfo(msg string, args ...any) {
	if s.opts.Logger != nil {
		s.opts.Logger.Info(msg, args...)
	}
}

func (s *Service) logWarn(msg string, args ...any) {
	if s.opts.Logger != nil {
		s.opts.Logger.Warn(msg, args...)
	}
}

// Harnesses lists what is installed here and whether runs are accepted.
func (s *Service) Harnesses(ctx context.Context, refresh bool) Inventory {
	inventory := s.opts.Inventory.Inventory(ctx, refresh)
	inventory.Runs = RunsInfo{Enabled: s.opts.Enabled, MaxActive: s.opts.MaxActive}
	s.mu.Lock()
	inventory.Runs.Active = s.activeLocked()
	s.mu.Unlock()
	return inventory
}

func (s *Service) activeLocked() int {
	active := 0
	for _, run := range s.runs {
		if run.Status.Active() {
			active++
		}
	}
	return active
}

func (s *Service) tmux(inventory Inventory) tmux {
	return tmux{runner: s.opts.Runner, bin: inventory.Tmux.Path, socket: s.opts.TmuxSocket}
}

func (s *Service) tmuxForRun() tmux {
	path := ""
	if found := candidates(s.opts.Inventory.dirs(), "tmux"); len(found) > 0 {
		path = found[0]
	}
	return tmux{runner: s.opts.Runner, bin: path, socket: s.opts.TmuxSocket}
}

func (s *Service) openCode(bin string) openCode {
	return openCode{runner: s.opts.Runner, bin: bin, path: s.workspaces.path}
}

func fingerprint(request StartRequest) string {
	data, _ := json.Marshal(request)
	sum := sha256.Sum256(data)
	return fmt.Sprintf("%x", sum)
}

// Start checks a request and starts the run in the background. The run is
// returned as starting; poll Get for the outcome. A repeated idempotency key
// with the same request returns the first run.
func (s *Service) Start(ctx context.Context, in StartRequest, idempotencyKey string) (Run, bool, error) {
	const op = "harness.start"
	if !s.opts.Enabled {
		return Run{}, false, domain.NewError(domain.ErrorCodeForbidden, op, "runs are off on this machine; set runs.enabled in op's config to allow them", nil)
	}
	print := fingerprint(in)
	req, err := normalize(in)
	if err != nil {
		return Run{}, false, err
	}
	s.mu.Lock()
	if idempotencyKey != "" {
		if existing, found := s.byKeyLocked(idempotencyKey); found {
			s.mu.Unlock()
			if existing.Fingerprint != print {
				return Run{}, false, domain.FieldError(domain.ErrorCodeConflict, op, "Idempotency-Key", "was already used for a different run")
			}
			return existing.public(), true, nil
		}
	}
	active := s.activeLocked()
	s.mu.Unlock()
	if active >= s.opts.MaxActive {
		return Run{}, false, domain.NewError(domain.ErrorCodeConflict, op, fmt.Sprintf("%d runs are active, the most this machine allows; stop one first", active), nil)
	}
	inventory := s.opts.Inventory.Inventory(ctx, false)
	tool, _ := inventory.Find(req.Harness)
	if !tool.Installed {
		// The cache may predate an install.
		inventory = s.opts.Inventory.Inventory(ctx, true)
		tool, _ = inventory.Find(req.Harness)
	}
	if !tool.Installed {
		return Run{}, false, domain.ResourceError(domain.ErrorCodeDependency, op, "harness", req.Harness+" is not installed on this machine", nil)
	}
	if !tool.Launchable {
		return Run{}, false, domain.ResourceError(domain.ErrorCodeDependency, op, "harness", tool.Detail, nil)
	}
	needsTmux := req.Harness != OpenCode || req.Visibility == Visible
	if needsTmux && !inventory.Tmux.Installed {
		return Run{}, false, domain.ResourceError(domain.ErrorCodeDependency, op, "tmux", "this run needs tmux, which is not installed", nil)
	}
	if req.Visibility == Visible && (s.opts.TmuxSession == "" || !s.tmux(inventory).hasSession(ctx, s.opts.TmuxSession)) {
		return Run{}, false, domain.ResourceError(domain.ErrorCodeDependency, op, "tmux", fmt.Sprintf("op's tmux session %q is not running, so a visible run has nowhere to go", s.opts.TmuxSession), nil)
	}
	project, err := s.resolveProject(ctx, *req.Project)
	if err != nil {
		return Run{}, false, err
	}
	id := s.opts.NewID()
	if !ValidID(id) {
		return Run{}, false, domain.NewError(domain.ErrorCodeInternal, op, "generated run id is not valid", nil)
	}
	run := Run{
		ID: id, Status: StatusStarting, Harness: req.Harness, HarnessPath: tool.Path, Model: req.Model,
		Visibility: req.Visibility, Project: project, CreatedAt: s.opts.Now().UTC(),
		IdempotencyKey: idempotencyKey, Fingerprint: print,
	}
	if req.Harness == Claude {
		run.Target.SessionID = req.SessionID
	}
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		return Run{}, false, domain.NewError(domain.ErrorCodeDependency, op, "op is shutting down", nil)
	}
	// The checks above ran without the lock, so check again: a concurrent
	// request may have taken the key or the last slot meanwhile.
	if idempotencyKey != "" {
		if existing, found := s.byKeyLocked(idempotencyKey); found {
			s.mu.Unlock()
			if existing.Fingerprint != print {
				return Run{}, false, domain.FieldError(domain.ErrorCodeConflict, op, "Idempotency-Key", "was already used for a different run")
			}
			return existing.public(), true, nil
		}
	}
	if active := s.activeLocked(); active >= s.opts.MaxActive {
		s.mu.Unlock()
		return Run{}, false, domain.NewError(domain.ErrorCodeConflict, op, fmt.Sprintf("%d runs are active, the most this machine allows; stop one first", active), nil)
	}
	// The map gets its own copy: launch updates the stored run while this
	// function still reads its local one.
	stored := run.clone()
	s.runs[id] = &stored
	s.saveLocked()
	s.wg.Add(1)
	s.mu.Unlock()
	s.logInfo("run starting", "run", id, "harness", req.Harness, "visibility", req.Visibility)
	go s.launch(run, req, inventory)
	return run.public(), false, nil
}

// byKeyLocked copies the run started with an idempotency key, so it can be
// read after the lock is released.
func (s *Service) byKeyLocked(key string) (Run, bool) {
	for _, run := range s.runs {
		if run.IdempotencyKey == key {
			return run.clone(), true
		}
	}
	return Run{}, false
}

func (s *Service) resolveProject(ctx context.Context, request ProjectRequest) (Project, error) {
	const op = "harness.start"
	path := request.Path
	if request.ID != "" {
		if s.opts.Projects == nil {
			return Project{}, domain.ResourceError(domain.ErrorCodeDependency, op, "project", "the project catalog is not available", nil)
		}
		projects, err := s.opts.Projects(ctx)
		if err != nil {
			return Project{}, domain.ResourceError(domain.ErrorCodeDependency, op, "project", "read the project catalog", err)
		}
		found := false
		for _, project := range projects {
			if project.ID == request.ID {
				path, found = project.Path, true
				break
			}
		}
		if !found {
			return Project{}, domain.ResourceError(domain.ErrorCodeNotFound, op, "project", fmt.Sprintf("project %q is not in op's catalog", request.ID), nil)
		}
	}
	if path != "" {
		if info, err := os.Stat(path); err != nil || !info.IsDir() {
			return Project{}, domain.FieldError(domain.ErrorCodeNotFound, op, "project.path", fmt.Sprintf("%s is not a directory", path))
		}
	}
	if !request.Ephemeral {
		return Project{Kind: ProjectExisting, ID: request.ID, Path: path}, nil
	}
	return Project{Kind: ProjectEphemeral, ID: request.ID, Source: path, Repo: request.Repo, Ref: request.Ref, Keep: request.Keep}, nil
}

func (s *Service) update(id string, change func(*Run)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if run, ok := s.runs[id]; ok {
		change(run)
		s.saveLocked()
	}
}

func (s *Service) launch(run Run, req StartRequest, inventory Inventory) {
	defer s.wg.Done()
	ctx, cancel := context.WithTimeout(s.ctx, launchTimeout)
	defer cancel()
	err := s.launchSteps(ctx, &run, req, inventory)
	if err == nil {
		now := s.opts.Now().UTC()
		s.update(run.ID, func(stored *Run) {
			stored.Status, stored.Detail = StatusRunning, ""
			stored.Project, stored.Target = run.Project, run.Target
			stored.StartedAt, stored.CheckedAt = &now, &now
		})
		s.logInfo("run started", "run", run.ID, "harness", run.Harness, "dir", run.Project.Path)
		return
	}
	err = errors.New(domain.RedactURLUserInfo(err.Error()))
	s.logWarn("run failed to start", "run", run.ID, "err", err)
	cleanupCtx, cleanupCancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cleanupCancel()
	cleanupErr := s.abort(cleanupCtx, run)
	now := s.opts.Now().UTC()
	s.update(run.ID, func(stored *Run) {
		stored.Project, stored.Target = run.Project, run.Target
		stored.Status, stored.Detail, stored.StoppedAt = StatusFailed, err.Error(), &now
		if cleanupErr != nil {
			stored.Status = StatusUnknown
			stored.Detail = err.Error() + "; its cleanup did not finish (" + cleanupErr.Error() + ")" + needsStopDetail
			stored.StoppedAt = nil
		} else {
			stored.Project.Removed = stored.Project.Kind == ProjectEphemeral
		}
	})
}

func (s *Service) launchSteps(ctx context.Context, run *Run, req StartRequest, inventory Inventory) error {
	dir, err := s.workspaces.prepare(ctx, run.ID, run.Project)
	if err != nil {
		return err
	}
	run.Project.Path = dir
	s.update(run.ID, func(stored *Run) { stored.Project.Path = dir })
	session := ""
	if run.Visibility == Visible {
		session = s.opts.TmuxSession
	}
	if run.Harness == OpenCode {
		oc := s.openCode(run.HarnessPath)
		title := req.Title
		if title == "" {
			title = "op " + run.ID
		}
		metadata := map[string]string{"opRun": run.ID}
		for key, value := range req.Metadata {
			metadata[key] = value
		}
		sessionID, err := oc.createSession(ctx, title, metadata, dir, run.Model)
		if err != nil {
			return err
		}
		run.Target = Target{Kind: TargetOpenCode, SessionID: sessionID}
		s.update(run.ID, func(stored *Run) { stored.Target = run.Target })
		if run.Visibility == Hidden {
			if err := oc.hide(ctx, sessionID); err != nil {
				return err
			}
		} else {
			path, err := s.workspaces.writeLauncher(run.ID, launcher(dir, s.workspaces.path, []string{run.HarnessPath, "--session", sessionID, dir}))
			if err != nil {
				return err
			}
			target, err := s.tmux(inventory).open(ctx, run.ID, session, dir, path)
			if err != nil {
				return err
			}
			run.Target.TmuxSession, run.Target.WindowID, run.Target.PaneID = target.Session, target.Window, target.Pane
		}
		return oc.prompt(ctx, sessionID, req.Prompt)
	}
	argv := harnessArgv(run.Harness, run.HarnessPath, run.Model, run.Target.SessionID, req.Prompt, req.AddDirs)
	path, err := s.workspaces.writeLauncher(run.ID, launcher(dir, s.workspaces.path, argv))
	if err != nil {
		return err
	}
	target, err := s.tmux(inventory).open(ctx, run.ID, session, dir, path)
	if err != nil {
		return err
	}
	kind := TargetTmuxSession
	if run.Visibility == Visible {
		kind = TargetTmuxWindow
	}
	run.Target = Target{Kind: kind, SessionID: run.Target.SessionID, TmuxSession: target.Session, WindowID: target.Window, PaneID: target.Pane}
	return nil
}

// abort undoes a start that failed part way.
func (s *Service) abort(ctx context.Context, run Run) error {
	var errs []error
	if run.Target.PaneID != "" || run.Harness != OpenCode {
		if t := s.tmuxForRun(); t.bin != "" {
			if err := t.close(ctx, run.ID); err != nil {
				errs = append(errs, err)
			}
		}
	}
	if run.Harness == OpenCode && run.Target.SessionID != "" {
		_ = s.openCode(run.HarnessPath).delete(ctx, run.Target.SessionID)
	}
	if err := s.workspaces.cleanup(ctx, run.ID, run.Project, true); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// List returns every run newest first, as last checked.
func (s *Service) List() []Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	list := make([]Run, 0, len(s.runs))
	for _, run := range s.runs {
		list = append(list, run.public())
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.After(list[j].CreatedAt) })
	return list
}

func (s *Service) lookup(id string) (Run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	run, ok := s.runs[id]
	if !ok {
		return Run{}, domain.ResourceError(domain.ErrorCodeNotFound, "harness.get", "run", "run not found", nil)
	}
	return run.clone(), nil
}

// Get checks a run now and returns it.
func (s *Service) Get(ctx context.Context, id string) (Run, error) {
	run, err := s.lookup(id)
	if err != nil {
		return Run{}, err
	}
	if checkable(run) {
		ctx, cancel := context.WithTimeout(ctx, checkTimeout)
		defer cancel()
		s.check(ctx, run)
		run, err = s.lookup(id)
	}
	return run.public(), err
}

func checkable(run Run) bool {
	switch run.Status {
	case StatusRunning, StatusIdle, StatusBlocked:
		return true
	case StatusUnknown:
		return !strings.HasSuffix(run.Detail, needsStopDetail)
	}
	return false
}

// check reads a run's state and records it.
func (s *Service) check(ctx context.Context, run Run) {
	status, detail, exitCode := s.observe(ctx, run)
	if status == StatusExited || status == StatusUnknown {
		s.forgetDetector(run.ID)
	}
	detail = domain.RedactURLUserInfo(detail)
	now := s.opts.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	stored, ok := s.runs[run.ID]
	if !ok || !checkable(*stored) {
		return
	}
	changed := stored.Status != status || stored.Detail != detail || (exitCode != nil && (stored.ExitCode == nil || *stored.ExitCode != *exitCode))
	stored.Status, stored.Detail, stored.CheckedAt = status, detail, &now
	if exitCode != nil {
		stored.ExitCode = exitCode
	}
	// CheckedAt alone is not worth rewriting the file every few seconds.
	if changed {
		s.saveLocked()
	}
}

func (s *Service) observe(ctx context.Context, run Run) (Status, string, *int) {
	if run.Target.Kind == TargetOpenCode {
		state, err := s.openCode(run.HarnessPath).state(ctx, run.Target.SessionID)
		switch {
		case err != nil:
			return StatusUnknown, "could not read the OpenCode session: " + err.Error(), nil
		case state.Permission != "":
			return StatusBlocked, "permission: " + state.Permission, nil
		case state.Question != "":
			return StatusBlocked, "question: " + state.Question, nil
		case state.Running:
			return StatusRunning, "", nil
		}
		return StatusIdle, "", nil
	}
	t := s.tmuxForRun()
	if t.bin == "" {
		return StatusUnknown, "tmux is not installed", nil
	}
	pane, err := t.pane(ctx, run.Target.PaneID, run.ID)
	if errors.Is(err, errPaneGone) {
		return StatusUnknown, errPaneGone.Error(), nil
	}
	if err != nil {
		return StatusUnknown, "could not read the run's pane: " + err.Error(), nil
	}
	if pane.Dead {
		if pane.Signal > 0 {
			// tmux leaves the status empty for a signal; report it the way a
			// shell would.
			code := 128 + pane.Signal
			return StatusExited, fmt.Sprintf("killed by signal %d", pane.Signal), &code
		}
		code := pane.ExitCode
		return StatusExited, fmt.Sprintf("exit status %d", code), &code
	}
	return s.classify(ctx, t, run, pane)
}

type paneCapturer struct{ tmux tmux }

func (c paneCapturer) CapturePane(ctx context.Context, paneID string) (string, error) {
	return c.tmux.visible(ctx, paneID)
}

// startupPrompts are questions Claude and Codex ask before they read a
// directory they have not seen. No notification reports them and op's agent
// detector does not know them, and every scratch directory is new.
var startupPrompts = []struct{ text, detail string }{
	{"Is this a project you created or one you trust", "trust prompt: claude is asking whether to trust the run directory"},
	{"Do you trust the contents of this directory", "trust prompt: codex is asking whether to trust the run directory"},
}

// classify asks op's agent detector what the agent in a live pane is doing.
// The detector compares successive samples, so a run reads as running until
// it has been sampled twice.
func (s *Service) classify(ctx context.Context, t tmux, run Run, pane paneState) (Status, string, *int) {
	if screen, err := t.visible(ctx, run.Target.PaneID); err == nil {
		for _, prompt := range startupPrompts {
			if strings.Contains(screen, prompt.text) {
				return StatusBlocked, prompt.detail, nil
			}
		}
	}
	entry := s.detectorFor(run.ID)
	if entry == nil {
		return StatusRunning, "", nil
	}
	entry.mu.Lock()
	defer entry.mu.Unlock()
	panes := []agents.Pane{{
		PaneID: run.Target.PaneID, WindowName: pane.WindowName, RootPID: pane.PID, Command: pane.Command,
		Foreground: s.opts.Foreground(pane.PID),
	}}
	for _, state := range entry.detector.Classify(ctx, s.opts.Now(), panes, paneCapturer{t}) {
		switch state.Activity {
		case domain.AgentActivityAwaitingInput, domain.AgentActivityIdle:
			return StatusIdle, "", nil
		case domain.AgentActivityPermissionRequired:
			return StatusBlocked, "permission: " + state.Detail, nil
		case domain.AgentActivityAwaitingApproval:
			return StatusBlocked, "approval: " + state.Detail, nil
		}
	}
	return StatusRunning, "", nil
}

// detectorFor returns the run's own detector, making it on first use. Each
// has its own lock, so a slow capture for one run does not hold up others.
func (s *Service) detectorFor(id string) *runDetector {
	if s.opts.NewAgentDetector == nil {
		return nil
	}
	s.detectMu.Lock()
	defer s.detectMu.Unlock()
	if entry, ok := s.detectors[id]; ok {
		return entry
	}
	detector, err := s.opts.NewAgentDetector()
	if err != nil || detector == nil {
		return nil
	}
	entry := &runDetector{detector: detector}
	s.detectors[id] = entry
	return entry
}

func (s *Service) forgetDetector(id string) {
	s.detectMu.Lock()
	defer s.detectMu.Unlock()
	delete(s.detectors, id)
}

// Output is what a run has produced.
type Output struct {
	ID       string          `json:"id"`
	Kind     string          `json:"kind"`
	Text     string          `json:"text,omitempty"`
	Messages json.RawMessage `json:"messages,omitempty"`
}

const (
	defaultPaneLines    = 200
	maxPaneLines        = 5000
	defaultMessageCount = 20
	maxMessageCount     = 200
)

// Output reads a tmux run's pane, or an OpenCode run's latest messages.
func (s *Service) Output(ctx context.Context, id string, limit int) (Output, error) {
	run, err := s.lookup(id)
	if err != nil {
		return Output{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	if run.Target.Kind == TargetOpenCode {
		if limit <= 0 {
			limit = defaultMessageCount
		}
		messages, err := s.openCode(run.HarnessPath).messages(ctx, run.Target.SessionID, min(limit, maxMessageCount))
		if err != nil {
			return Output{}, err
		}
		return Output{ID: id, Kind: "opencode-messages", Messages: messages}, nil
	}
	if run.Target.PaneID == "" {
		return Output{}, domain.ResourceError(domain.ErrorCodeConflict, "harness.output", "run", "the run has no pane yet", nil)
	}
	if limit <= 0 {
		limit = defaultPaneLines
	}
	t := s.tmuxForRun()
	if _, err := t.pane(ctx, run.Target.PaneID, run.ID); err != nil {
		return Output{}, domain.ResourceError(domain.ErrorCodeNotFound, "harness.output", "run", err.Error(), nil)
	}
	text, err := t.capture(ctx, run.Target.PaneID, min(limit, maxPaneLines))
	if err != nil {
		return Output{}, domain.NewError(domain.ErrorCodeDependency, "harness.output", "capture the run's pane", err)
	}
	return Output{ID: id, Kind: "pane", Text: text}, nil
}

// Stop ends a run: its tmux windows close, an OpenCode session is
// interrupted, and an ephemeral directory is removed unless keep says
// otherwise. Stopping a stopped run with keep=false removes a directory an
// earlier stop kept.
func (s *Service) Stop(ctx context.Context, id string, keep *bool) (Run, error) {
	const op = "harness.stop"
	run, err := s.lookup(id)
	if err != nil {
		return Run{}, err
	}
	if run.Status == StatusStarting {
		return Run{}, domain.ResourceError(domain.ErrorCodeConflict, op, "run", "the run is still starting; stop it once it has started or failed", nil)
	}
	removeWork := run.Project.Kind == ProjectEphemeral && !run.Project.Keep
	if keep != nil {
		removeWork = run.Project.Kind == ProjectEphemeral && !*keep
	}
	if !run.Status.Active() {
		if removeWork && !run.Project.Removed {
			if err := s.workspaces.cleanup(ctx, run.ID, run.Project, true); err != nil {
				return Run{}, domain.NewError(domain.ErrorCodeInternal, op, err.Error(), err)
			}
			s.update(id, func(stored *Run) { stored.Project.Removed = true })
		}
		return s.lookup(id)
	}
	if run.Harness == OpenCode && run.Target.SessionID != "" {
		if err := s.openCode(run.HarnessPath).interrupt(ctx, run.Target.SessionID); err != nil {
			s.logWarn("could not interrupt the OpenCode session", "run", id, "err", err)
		}
	}
	if t := s.tmuxForRun(); t.bin != "" && (run.Harness != OpenCode || run.Target.PaneID != "") {
		if err := t.close(ctx, run.ID); err != nil {
			return Run{}, domain.NewError(domain.ErrorCodeDependency, op, "close the run's tmux window: "+err.Error(), err)
		}
	}
	if err := s.workspaces.cleanup(ctx, run.ID, run.Project, removeWork); err != nil {
		return Run{}, domain.NewError(domain.ErrorCodeInternal, op, err.Error(), err)
	}
	now := s.opts.Now().UTC()
	s.update(id, func(stored *Run) {
		stored.Status, stored.Detail, stored.StoppedAt = StatusStopped, "", &now
		stored.Project.Removed = removeWork
		if keep != nil {
			stored.Project.Keep = *keep
		}
	})
	s.forgetDetector(id)
	s.logInfo("run stopped", "run", id)
	return s.lookup(id)
}

// Run samples active runs until ctx ends, then waits for starts in flight.
func (s *Service) Run(ctx context.Context) {
	defer s.Close()
	ticker := time.NewTicker(sampleInterval)
	defer ticker.Stop()
	for tick := 0; ; tick++ {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		s.sample(ctx, tick)
	}
}

func (s *Service) sample(ctx context.Context, tick int) {
	s.mu.Lock()
	var due []Run
	for _, run := range s.runs {
		if !checkable(*run) {
			continue
		}
		if run.Target.Kind == TargetOpenCode && tick%openCodeSampleEvery != 0 {
			continue
		}
		due = append(due, run.clone())
	}
	s.mu.Unlock()
	for _, run := range due {
		checkCtx, cancel := context.WithTimeout(ctx, checkTimeout)
		s.check(checkCtx, run)
		cancel()
	}
}

// Close cancels starts in flight and waits for their cleanup.
func (s *Service) Close() {
	// Under the lock, so a Start that is about to add to wg either sees the
	// cancel or finishes adding first.
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
}

type runFile struct {
	Runs []Run `json:"runs"`
}

func (s *Service) load() error {
	if s.opts.StatePath == "" {
		return nil
	}
	data, err := os.ReadFile(s.opts.StatePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read runs: %w", err)
	}
	var file runFile
	if err := json.Unmarshal(data, &file); err != nil {
		s.corrupt = true
		s.logWarn("runs file is unreadable; it will be moved aside when a run is saved", "path", s.opts.StatePath, "err", err)
		return nil
	}
	for _, run := range file.Runs {
		if !ValidID(run.ID) {
			continue
		}
		stored := run.clone()
		if stored.Status == StatusStarting {
			stored.Status, stored.Detail = StatusUnknown, "op restarted while the run was starting"+needsStopDetail
		}
		s.runs[run.ID] = &stored
	}
	return nil
}

func (s *Service) saveLocked() {
	s.pruneLocked()
	if s.opts.StatePath == "" {
		return
	}
	if s.corrupt {
		aside := s.opts.StatePath + ".bad"
		if err := os.Rename(s.opts.StatePath, aside); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.logWarn("could not move the unreadable runs file aside; not saving over it", "path", s.opts.StatePath, "err", err)
			return
		}
		s.corrupt = false
		s.logWarn("unreadable runs file moved aside", "path", aside)
	}
	file := runFile{Runs: make([]Run, 0, len(s.runs))}
	for _, run := range s.runs {
		file.Runs = append(file.Runs, run.clone())
	}
	sort.Slice(file.Runs, func(i, j int) bool { return file.Runs[i].CreatedAt.Before(file.Runs[j].CreatedAt) })
	data, err := json.MarshalIndent(file, "", "  ")
	if err == nil {
		err = writeAtomic(s.opts.StatePath, append(data, '\n'))
	}
	if err != nil {
		s.logWarn("could not save runs", "path", s.opts.StatePath, "err", err)
	}
}

// pruneLocked forgets the oldest finished runs beyond the limit. A run that
// may still have a pane or a directory is kept until it is stopped.
func (s *Service) pruneLocked() {
	if len(s.runs) <= retainedRuns {
		return
	}
	var finished []*Run
	for _, run := range s.runs {
		if !run.Status.Active() {
			finished = append(finished, run)
		}
	}
	sort.Slice(finished, func(i, j int) bool { return finished[i].CreatedAt.Before(finished[j].CreatedAt) })
	for _, run := range finished {
		if len(s.runs) <= retainedRuns {
			break
		}
		delete(s.runs, run.ID)
	}
}

func writeAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
