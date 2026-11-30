package tui

import (
	"context"
	"fmt"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/moutansos/op/internal/pullrequest"
)

// PullRequestService is the forge boundary behind the pull request viewer.
type PullRequestService interface {
	Load(context.Context) (pullrequest.Snapshot, error)
	Merge(context.Context, pullrequest.Workspace, pullrequest.MergeRequest) (pullrequest.MergeResult, error)
	Checks(context.Context, pullrequest.Workspace, pullrequest.PullRequest) ([]pullrequest.Check, error)
	Diff(context.Context, pullrequest.Workspace, pullrequest.PullRequest) ([]pullrequest.DiffFile, error)
	Job(context.Context, pullrequest.Workspace, pullrequest.Check) (pullrequest.Job, error)
}

type pullRequestAction struct {
	key          string
	label        string
	method       pullrequest.MergeMethod
	deleteBranch bool
}

var pullRequestActions = []pullRequestAction{
	{key: "m", label: "Merge", method: pullrequest.MergeMethodMerge},
	{key: "s", label: "Squash-merge", method: pullrequest.MergeMethodSquash},
	{key: "M", label: "Merge", method: pullrequest.MergeMethodMerge, deleteBranch: true},
	{key: "S", label: "Squash-merge", method: pullrequest.MergeMethodSquash, deleteBranch: true},
}

type prScreen int

const (
	prListScreen prScreen = iota
	prDetailScreen
	prJobScreen
)

type prTab int

const (
	prOverviewTab prTab = iota
	prChecksTab
	prDiffTab
)

var prTabNames = []string{"Overview", "Checks", "Diff"}

// defaultChecksRefresh re-reads checks while any are still running.
const defaultChecksRefresh = 10 * time.Second

type prChecks struct {
	checks  []pullrequest.Check
	err     error
	loading bool
	loaded  bool
}

type prDiff struct {
	files   []pullrequest.DiffFile
	rows    []diffRow
	starts  []int
	err     error
	loading bool
	loaded  bool
}

type prJob struct {
	job     pullrequest.Job
	lines   []logLine
	errors  []int
	groups  []int
	err     error
	loading bool
	loaded  bool
}

type pullRequestsLoadedMsg struct {
	snapshot pullrequest.Snapshot
	err      error
}

type pullRequestMergedMsg struct {
	result pullrequest.MergeResult
	err    error
}

type prChecksLoadedMsg struct {
	number int
	checks []pullrequest.Check
	err    error
}

type prDiffLoadedMsg struct {
	number int
	files  []pullrequest.DiffFile
	err    error
}

type prJobLoadedMsg struct {
	id  int64
	job pullrequest.Job
	err error
}

type prChecksTickMsg struct{}

type pullRequestModel struct {
	ctx      context.Context
	cancel   context.CancelFunc
	service  PullRequestService
	snapshot pullrequest.Snapshot
	loaded   bool
	loading  bool
	screen   prScreen
	tab      prTab
	// detail is the number of the pull request being viewed.
	detail      int
	cursor      int
	checkCursor int
	scroll      int
	jobCheck    pullrequest.Check
	checks      map[int]*prChecks
	diffs       map[int]*prDiff
	jobs        map[int64]*prJob
	pending     *pullRequestAction
	merging     bool
	result      *pullrequest.MergeResult
	err         error
	width       int
	height      int
	// refreshInterval paces re-reading running checks; 0 disables it.
	refreshInterval time.Duration
}

func newPullRequestModel(ctx context.Context, service PullRequestService) pullRequestModel {
	ctx, cancel := context.WithCancel(ctx)
	return pullRequestModel{
		ctx: ctx, cancel: cancel, service: service, loading: true, width: 80, height: 24, refreshInterval: defaultChecksRefresh,
		checks: make(map[int]*prChecks), diffs: make(map[int]*prDiff), jobs: make(map[int64]*prJob),
	}
}

func (m pullRequestModel) Init() tea.Cmd {
	return tea.Batch(m.loadCmd(), m.checksTickCmd())
}

func (m pullRequestModel) loadCmd() tea.Cmd {
	ctx, service := m.ctx, m.service
	return func() tea.Msg {
		snapshot, err := service.Load(ctx)
		return pullRequestsLoadedMsg{snapshot: snapshot, err: err}
	}
}

func (m pullRequestModel) checksTickCmd() tea.Cmd {
	if m.refreshInterval <= 0 {
		return nil
	}
	return tea.Tick(m.refreshInterval, func(time.Time) tea.Msg { return prChecksTickMsg{} })
}

func (m pullRequestModel) mergeCmd(pull pullrequest.PullRequest, action pullRequestAction) tea.Cmd {
	ctx, service, workspace := m.ctx, m.service, m.snapshot.Workspace
	request := pullrequest.MergeRequest{
		Number:          pull.Number,
		HeadBranch:      pull.HeadBranch,
		BaseBranch:      pull.BaseBranch,
		Method:          action.method,
		DeleteBranch:    action.deleteBranch,
		HeadCommit:      pull.HeadCommit,
		CrossRepository: pull.CrossRepository,
	}
	return func() tea.Msg {
		result, err := service.Merge(ctx, workspace, request)
		return pullRequestMergedMsg{result: result, err: err}
	}
}

// loadChecksCmd starts loading the viewed pull request's checks unless they
// are already loading.
func (m pullRequestModel) loadChecksCmd(force bool) tea.Cmd {
	pull, ok := m.viewed()
	if !ok {
		return nil
	}
	state := m.checks[pull.Number]
	if state == nil {
		state = &prChecks{}
		m.checks[pull.Number] = state
	}
	if state.loading || (state.loaded && !force) {
		return nil
	}
	state.loading = true
	ctx, service, workspace := m.ctx, m.service, m.snapshot.Workspace
	return func() tea.Msg {
		checks, err := service.Checks(ctx, workspace, pull)
		return prChecksLoadedMsg{number: pull.Number, checks: checks, err: err}
	}
}

func (m pullRequestModel) loadDiffCmd(force bool) tea.Cmd {
	pull, ok := m.viewed()
	if !ok {
		return nil
	}
	state := m.diffs[pull.Number]
	if state == nil {
		state = &prDiff{}
		m.diffs[pull.Number] = state
	}
	if state.loading || (state.loaded && !force) {
		return nil
	}
	state.loading = true
	ctx, service, workspace := m.ctx, m.service, m.snapshot.Workspace
	return func() tea.Msg {
		files, err := service.Diff(ctx, workspace, pull)
		return prDiffLoadedMsg{number: pull.Number, files: files, err: err}
	}
}

func (m pullRequestModel) loadJobCmd(force bool) tea.Cmd {
	check := m.jobCheck
	state := m.jobs[check.JobID]
	if state == nil {
		state = &prJob{}
		m.jobs[check.JobID] = state
	}
	if state.loading || (state.loaded && !force) {
		return nil
	}
	state.loading = true
	ctx, service, workspace := m.ctx, m.service, m.snapshot.Workspace
	return func() tea.Msg {
		job, err := service.Job(ctx, workspace, check)
		return prJobLoadedMsg{id: check.JobID, job: job, err: err}
	}
}

func (m pullRequestModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = max(1, msg.Width), max(1, msg.Height)
		m.clampScroll()
	case pullRequestsLoadedMsg:
		m.loading = false
		if msg.err != nil {
			m.err = msg.err
			return m, nil
		}
		first := !m.loaded
		m.snapshot, m.loaded = msg.snapshot, true
		m.applySnapshot(first)
		if m.screen != prListScreen {
			return m, m.loadChecksCmd(false)
		}
	case pullRequestMergedMsg:
		m.merging = false
		if msg.err != nil {
			m.err = msg.err
			return m, nil
		}
		m.result = &msg.result
		m.leaveDetail()
		m.loading = true
		return m, m.loadCmd()
	case prChecksLoadedMsg:
		state := m.checks[msg.number]
		if state == nil {
			return m, nil
		}
		// A failed refresh keeps the checks that were already shown.
		state.loading, state.loaded, state.err = false, true, msg.err
		if msg.err == nil {
			state.checks = msg.checks
		}
		m.checkCursor = max(0, min(m.checkCursor, len(state.checks)-1))
	case prDiffLoadedMsg:
		state := m.diffs[msg.number]
		if state == nil {
			return m, nil
		}
		state.loading, state.loaded, state.err = false, true, msg.err
		if msg.err == nil {
			state.files = msg.files
			state.rows, state.starts = buildDiffRows(msg.files)
		}
		m.clampScroll()
	case prJobLoadedMsg:
		state := m.jobs[msg.id]
		if state == nil {
			return m, nil
		}
		refresh := state.loaded
		state.loading, state.loaded, state.err = false, true, msg.err
		if msg.err == nil {
			state.job = msg.job
			state.lines, state.errors, state.groups = parseLog(msg.job.Log)
		}
		if m.screen == prJobScreen && m.jobCheck.JobID == msg.id && !refresh {
			m.scroll = initialLogScroll(state, m.bodyHeight())
		}
		m.clampScroll()
	case prChecksTickMsg:
		return m, tea.Batch(m.checksTickCmd(), m.refreshRunningCmd())
	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

// refreshRunningCmd re-reads checks and the open job while they still run.
func (m pullRequestModel) refreshRunningCmd() tea.Cmd {
	if m.screen == prListScreen {
		return nil
	}
	var cmds []tea.Cmd
	if state := m.checks[m.detail]; state != nil && state.loaded && pullrequest.Summarize(state.checks).Pending > 0 {
		cmds = append(cmds, m.loadChecksCmd(true))
	}
	if m.screen == prJobScreen {
		if state := m.jobs[m.jobCheck.JobID]; state != nil && state.loaded && state.job.State == pullrequest.CheckPending {
			cmds = append(cmds, m.loadJobCmd(true))
		}
	}
	return tea.Batch(cmds...)
}

// applySnapshot keeps the viewed pull request open across refreshes. The
// first load opens the pull request for the checked-out branch directly.
func (m *pullRequestModel) applySnapshot(first bool) {
	pulls := m.snapshot.PullRequests
	if first && m.snapshot.Current >= 0 {
		m.cursor = m.snapshot.Current
		m.openDetail(pulls[m.cursor].Number)
		return
	}
	if m.screen != prListScreen {
		if index := m.indexOf(m.detail); index >= 0 {
			m.cursor = index
		} else {
			m.leaveDetail()
		}
	}
	m.cursor = max(0, min(m.cursor, len(pulls)-1))
	m.clampScroll()
}

func (m *pullRequestModel) openDetail(number int) {
	m.screen, m.tab, m.detail = prDetailScreen, prOverviewTab, number
	m.scroll, m.checkCursor = 0, 0
}

func (m *pullRequestModel) leaveDetail() {
	m.screen, m.detail, m.scroll, m.pending = prListScreen, 0, 0, nil
}

func (m pullRequestModel) indexOf(number int) int {
	for index, pull := range m.snapshot.PullRequests {
		if pull.Number == number {
			return index
		}
	}
	return -1
}

func (m pullRequestModel) viewed() (pullrequest.PullRequest, bool) {
	if index := m.indexOf(m.detail); m.detail != 0 && index >= 0 {
		return m.snapshot.PullRequests[index], true
	}
	return pullrequest.PullRequest{}, false
}

func (m pullRequestModel) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	key := msg.String()
	if key == "ctrl+c" {
		m.cancel()
		return m, tea.Quit
	}
	if m.merging {
		return m, nil
	}
	if m.pending != nil {
		switch key {
		case "y", "Y":
			pull, ok := m.viewed()
			action := *m.pending
			m.pending = nil
			if !ok {
				return m, nil
			}
			m.merging, m.err, m.result = true, nil, nil
			return m, m.mergeCmd(pull, action)
		case "n", "N", "esc", "q":
			m.pending = nil
		}
		return m, nil
	}
	if key == "q" {
		m.cancel()
		return m, tea.Quit
	}
	switch m.screen {
	case prListScreen:
		return m.handleListKey(key)
	case prJobScreen:
		return m.handleJobKey(key)
	default:
		return m.handleDetailKey(key)
	}
}

func (m pullRequestModel) handleListKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "esc":
		m.cancel()
		return m, tea.Quit
	case "r":
		return m.refresh()
	case "up", "k":
		m.cursor = max(0, m.cursor-1)
	case "down", "j":
		m.cursor = max(0, min(len(m.snapshot.PullRequests)-1, m.cursor+1))
	case "home", "g":
		m.cursor = 0
	case "end", "G":
		m.cursor = max(0, len(m.snapshot.PullRequests)-1)
	case "enter", "l", "right":
		if m.cursor < len(m.snapshot.PullRequests) {
			m.openDetail(m.snapshot.PullRequests[m.cursor].Number)
			m.result = nil
			return m, m.loadChecksCmd(false)
		}
	}
	return m, nil
}

func (m pullRequestModel) refresh() (tea.Model, tea.Cmd) {
	if m.loading {
		return m, nil
	}
	m.loading, m.err = true, nil
	cmds := []tea.Cmd{m.loadCmd()}
	if m.screen != prListScreen {
		cmds = append(cmds, m.loadChecksCmd(true))
		if m.tab == prDiffTab {
			cmds = append(cmds, m.loadDiffCmd(true))
		}
	}
	return m, tea.Batch(cmds...)
}

func (m pullRequestModel) switchTab(tab prTab) (tea.Model, tea.Cmd) {
	if m.tab == tab {
		return m, nil
	}
	m.tab, m.scroll = tab, 0
	switch tab {
	case prDiffTab:
		return m, m.loadDiffCmd(false)
	case prChecksTab:
		return m, m.loadChecksCmd(false)
	}
	return m, nil
}

func (m pullRequestModel) handleDetailKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "esc", "backspace", "h", "left":
		m.leaveDetail()
		return m, nil
	case "r":
		return m.refresh()
	case "1", "o":
		return m.switchTab(prOverviewTab)
	case "2", "c":
		return m.switchTab(prChecksTab)
	case "3", "d":
		return m.switchTab(prDiffTab)
	case "tab":
		return m.switchTab((m.tab + 1) % 3)
	case "shift+tab":
		return m.switchTab((m.tab + 2) % 3)
	}
	for index := range pullRequestActions {
		if pullRequestActions[index].key != key {
			continue
		}
		if pull, ok := m.viewed(); ok && pull.Draft {
			m.result, m.err = nil, fmt.Errorf("#%d is a draft; mark it ready for review first", pull.Number)
			return m, nil
		}
		action := pullRequestActions[index]
		m.pending, m.result, m.err = &action, nil, nil
		return m, nil
	}
	if m.tab == prChecksTab {
		return m.handleChecksKey(key)
	}
	m.scrollKey(key)
	if m.tab == prDiffTab {
		m.diffFileKey(key)
	}
	m.clampScroll()
	return m, nil
}

func (m pullRequestModel) handleChecksKey(key string) (tea.Model, tea.Cmd) {
	state := m.checks[m.detail]
	if state == nil {
		return m, nil
	}
	switch key {
	case "up", "k":
		m.checkCursor = max(0, m.checkCursor-1)
	case "down", "j":
		m.checkCursor = max(0, min(len(state.checks)-1, m.checkCursor+1))
	case "home", "g":
		m.checkCursor = 0
	case "end", "G":
		m.checkCursor = max(0, len(state.checks)-1)
	case "enter", "l", "right":
		if m.checkCursor >= len(state.checks) {
			return m, nil
		}
		check := state.checks[m.checkCursor]
		if check.JobID == 0 {
			m.result = nil
			m.err = fmt.Errorf("%s is not an Actions job, so its log cannot be shown here; see %s", check.Name, check.Link)
			return m, nil
		}
		m.screen, m.jobCheck, m.scroll, m.err = prJobScreen, check, 0, nil
		if state := m.jobs[check.JobID]; state != nil && state.loaded {
			m.scroll = initialLogScroll(state, m.bodyHeight())
		}
		return m, m.loadJobCmd(false)
	}
	return m, nil
}

func (m pullRequestModel) handleJobKey(key string) (tea.Model, tea.Cmd) {
	switch key {
	case "esc", "backspace", "h", "left":
		m.screen, m.scroll = prDetailScreen, 0
		return m, nil
	case "r":
		return m, m.loadJobCmd(true)
	case "e", "E":
		if state := m.jobs[m.jobCheck.JobID]; state != nil {
			m.scroll = nextMarkScroll(state.errors, m.scroll, 3, key == "e")
		}
	case "n", "p", "]", "[":
		if state := m.jobs[m.jobCheck.JobID]; state != nil {
			m.scroll = nextMarkScroll(state.groups, m.scroll, 0, key == "n" || key == "]")
		}
	default:
		m.scrollKey(key)
	}
	m.clampScroll()
	return m, nil
}

func (m *pullRequestModel) scrollKey(key string) {
	page := max(1, m.bodyHeight()/2)
	switch key {
	case "up", "k":
		m.scroll--
	case "down", "j":
		m.scroll++
	case "pgup", "ctrl+u":
		m.scroll -= page
	case "pgdown", "ctrl+d", " ":
		m.scroll += page
	case "g", "home":
		m.scroll = 0
	case "G", "end":
		m.scroll = m.contentLength()
	}
}

func (m *pullRequestModel) diffFileKey(key string) {
	state := m.diffs[m.detail]
	if state == nil || len(state.starts) == 0 {
		return
	}
	current := currentDiffFile(state.starts, m.scroll)
	switch key {
	case "n", "]":
		if current+1 < len(state.starts) {
			m.scroll = state.starts[current+1]
		}
	case "p", "[":
		if m.scroll > state.starts[current] {
			m.scroll = state.starts[current]
		} else if current > 0 {
			m.scroll = state.starts[current-1]
		}
	}
}

// contentLength is the number of scrollable lines on the current screen.
func (m pullRequestModel) contentLength() int {
	switch {
	case m.screen == prJobScreen:
		if state := m.jobs[m.jobCheck.JobID]; state != nil {
			return len(state.lines)
		}
	case m.screen == prDetailScreen && m.tab == prDiffTab:
		if state := m.diffs[m.detail]; state != nil {
			return len(state.rows)
		}
	case m.screen == prDetailScreen && m.tab == prOverviewTab:
		return len(m.overviewLines(m.width))
	}
	return 0
}

func (m *pullRequestModel) clampScroll() {
	if m.screen == prListScreen || (m.screen == prDetailScreen && m.tab == prChecksTab) {
		m.scroll = 0
		return
	}
	limit := m.contentLength() - m.bodyHeight()
	if m.screen == prDetailScreen && m.tab == prDiffTab {
		// n can always bring the last file's header to the top, even when
		// the whole diff fits on screen.
		if state := m.diffs[m.detail]; state != nil && len(state.starts) > 0 {
			limit = max(limit, state.starts[len(state.starts)-1])
		}
	}
	m.scroll = max(0, min(m.scroll, limit))
}

// RunPullRequests starts the pull request viewer used by the tmux popup.
func RunPullRequests(ctx context.Context, service PullRequestService) error {
	if service == nil {
		return fmt.Errorf("tui: pull request service is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	model := newPullRequestModel(ctx, service)
	defer model.cancel()
	_, err := tea.NewProgram(model, tea.WithContext(ctx), tea.WithAltScreen()).Run()
	return err
}
