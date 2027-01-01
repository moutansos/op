package tui

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/moutansos/op/internal/desktop"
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

// SessionPullRequests holds the URLs of the pull requests of the agent session
// the viewer was opened from, each list newest first.
type SessionPullRequests struct {
	Created   []string
	Mentioned []string
}

// SessionPullRequestsFunc looks up a session's pull requests. It runs while
// the viewer loads.
type SessionPullRequestsFunc func(context.Context) SessionPullRequests

// PullRequestRepository is the part of a pull request's URL that names its
// repository, in lower case.
func PullRequestRepository(link string) string {
	return strings.ToLower(link[:max(0, strings.LastIndex(link, "/"))])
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

// defaultChecksRefresh re-reads checks while any are still running. Each
// refresh that changes nothing doubles the wait, up to maxChecksBackoff, so
// a required check that never reports does not poll forever at full rate.
const (
	defaultChecksRefresh = 10 * time.Second
	maxChecksBackoff     = 2 * time.Minute
)

// liveLogRefresh re-reads an open running job, so its log streams in while
// it runs and appears as soon as a waiting job starts. Azure DevOps reads
// every job log of a build each time, so it starts slower. Each read that
// changes nothing doubles the wait, up to maxLiveLogBackoff; a growing log
// keeps the pace. After maxIdleLiveReads reads without a change, such as a
// run cancelled while queued that still looks queued, live reads pause.
// A job that finishes before its log is served is read maxLateLogReads more
// times.
const (
	liveLogRefresh      = 2 * time.Second
	azureLiveLogRefresh = 6 * time.Second
	maxLiveLogBackoff   = 15 * time.Second
	maxIdleLiveReads    = 40
	maxLateLogReads     = 5
)

func liveRefresh(forge pullrequest.Forge) time.Duration {
	if forge == pullrequest.ForgeAzureDevOps {
		return azureLiveLogRefresh
	}
	return liveLogRefresh
}

type liveChange int

const (
	liveSame liveChange = iota
	// liveGrew means only the log grew.
	liveGrew
	liveProgressed
)

// liveFollow paces the live reads of an open job or jobs list.
type liveFollow struct {
	wait time.Duration
	// idle counts the reads in a row that changed nothing.
	idle int
	// ran records that the job was seen running.
	ran bool
}

// record notes a read and returns the wait before the next one.
func (f *liveFollow) record(change liveChange, base time.Duration) time.Duration {
	switch change {
	case liveProgressed:
		f.wait, f.idle = base, 0
	case liveGrew:
		f.wait, f.idle = max(f.wait, base), 0
	default:
		f.wait, f.idle = min(max(2*f.wait, base), maxLiveLogBackoff), f.idle+1
	}
	return f.wait
}

// recordJob notes a read of a job and reports how it changed.
func (f *liveFollow) recordJob(shown, read pullrequest.Job, base time.Duration) liveChange {
	change := compareJobs(shown, read)
	f.ran = f.ran || read.State == pullrequest.CheckPending
	f.record(change, base)
	return change
}

// follows reports whether a job is still worth re-reading: it runs, or it
// finished while shown and its log is not served yet.
func (f liveFollow) follows(job pullrequest.Job) bool {
	if job.State == pullrequest.CheckPending {
		return f.idle < maxIdleLiveReads
	}
	return f.ran && job.Log == "" && job.LogError != "" && f.idle < maxLateLogReads
}

func compareJobs(shown, read pullrequest.Job) liveChange {
	switch {
	case shown.State != read.State || shown.LogError != read.LogError || !slices.EqualFunc(shown.Steps, read.Steps, sameStep):
		return liveProgressed
	case shown.Log != read.Log:
		return liveGrew
	}
	return liveSame
}

// sameStep and sameCheck compare times as instants: Gitea reports them in
// the server's zone, which can decode to a new location on every read.
func sameStep(a, b pullrequest.Step) bool {
	a.StartedAt, a.CompletedAt = a.StartedAt.UTC(), a.CompletedAt.UTC()
	b.StartedAt, b.CompletedAt = b.StartedAt.UTC(), b.CompletedAt.UTC()
	return a == b
}

func sameCheck(a, b pullrequest.Check) bool {
	a.StartedAt, a.CompletedAt = a.StartedAt.UTC(), a.CompletedAt.UTC()
	b.StartedAt, b.CompletedAt = b.StartedAt.UTC(), b.CompletedAt.UTC()
	return a == b
}

// prChecks and prDiff belong to the head commit they were loaded for; a
// push to the pull request makes them stale.
type prChecks struct {
	head        string
	checks      []pullrequest.Check
	err         error
	loading     bool
	loaded      bool
	backoff     time.Duration
	nextRefresh time.Time
}

type prDiff struct {
	head    string
	files   []pullrequest.DiffFile
	tree    diffTree
	rows    []diffRow
	starts  []int
	err     error
	loading bool
	loaded  bool
}

type prJob struct {
	job         pullrequest.Job
	lines       []logLine
	errors      []int
	groups      []int
	err         error
	loading     bool
	loaded      bool
	follow      liveFollow
	nextRefresh time.Time
}

type pullRequestsLoadedMsg struct {
	snapshot pullrequest.Snapshot
	session  SessionPullRequests
	err      error
}

type pullRequestMergedMsg struct {
	result pullrequest.MergeResult
	err    error
}

type prChecksLoadedMsg struct {
	number int
	head   string
	checks []pullrequest.Check
	err    error
}

type prDiffLoadedMsg struct {
	number int
	head   string
	files  []pullrequest.DiffFile
	err    error
}

type prJobLoadedMsg struct {
	id  string
	job pullrequest.Job
	err error
}

type prChecksTickMsg struct{}

// prLinkMsg reports opening or copying a pull request's link.
type prLinkMsg struct {
	notice string
	err    error
}

type pullRequestModel struct {
	ctx     context.Context
	cancel  context.CancelFunc
	service PullRequestService
	// session is called for the first load; nil without a session.
	session  SessionPullRequestsFunc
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
	jobs        map[string]*prJob
	pending     *pullRequestAction
	merging     bool
	result      *pullrequest.MergeResult
	notice      string
	err         error
	width       int
	height      int
	// refreshInterval paces re-reading running checks; 0 disables it and
	// the live refresh of a running job.
	refreshInterval time.Duration
	now             func() time.Time
	openURL         func(string) error
	copyText        func(string) (string, error)
}

func newPullRequestModel(ctx context.Context, service PullRequestService) pullRequestModel {
	ctx, cancel := context.WithCancel(ctx)
	return pullRequestModel{
		ctx: ctx, cancel: cancel, service: service, loading: true, width: 80, height: 24, refreshInterval: defaultChecksRefresh, now: time.Now,
		checks: make(map[int]*prChecks), diffs: make(map[int]*prDiff), jobs: make(map[string]*prJob),
		openURL: desktop.OpenURL, copyText: desktop.CopyText,
	}
}

func (m pullRequestModel) ref(number int) string {
	return m.snapshot.Workspace.Ref(number)
}

func (m pullRequestModel) openLinkCmd(pull pullrequest.PullRequest) tea.Cmd {
	open, ref, link := m.openURL, m.ref(pull.Number), pull.URL
	return func() tea.Msg {
		if err := open(link); err != nil {
			return prLinkMsg{err: err}
		}
		return prLinkMsg{notice: fmt.Sprintf("Opened %s in the browser.", ref)}
	}
}

func (m pullRequestModel) copyLinkCmd(pull pullrequest.PullRequest) tea.Cmd {
	copyText, link := m.copyText, pull.URL
	return func() tea.Msg {
		where, err := copyText(link)
		if err != nil {
			return prLinkMsg{err: err}
		}
		return prLinkMsg{notice: fmt.Sprintf("Copied %s to %s.", link, where)}
	}
}

// focused is the pull request the link keys act on: the open one, or the
// one selected in the list.
func (m pullRequestModel) focused() (pullrequest.PullRequest, bool) {
	if m.screen != prListScreen {
		return m.viewed()
	}
	if m.loaded && m.cursor < len(m.snapshot.PullRequests) {
		return m.snapshot.PullRequests[m.cursor], true
	}
	return pullrequest.PullRequest{}, false
}

// mergeBlocker explains why a pull request must not be merged from here, or
// returns "". Forges with required checks are refused until those checks
// are loaded for the shown head commit and all pass; the forge checks them
// again before it merges.
func (m pullRequestModel) mergeBlocker(pull pullrequest.PullRequest) string {
	ref := m.ref(pull.Number)
	if pull.Draft {
		return fmt.Sprintf("%s is a draft; mark it ready for review first", ref)
	}
	if !pull.RequiredChecks {
		return ""
	}
	state := m.checks[pull.Number]
	switch {
	case state == nil || state.head != pull.HeadCommit || !state.loaded:
		return fmt.Sprintf("The required checks of %s are still loading; try again once they are shown", ref)
	case state.err != nil:
		return fmt.Sprintf("Could not read the required checks of %s, so it can't be completed from here: %v", ref, state.err)
	}
	blocking := pullrequest.Blocking(state.checks)
	if len(blocking) == 0 {
		return ""
	}
	reasons := make([]string, 0, len(blocking))
	for _, check := range blocking {
		reasons = append(reasons, check.Blocker())
	}
	return fmt.Sprintf("%s can't be completed yet: %s", ref, strings.Join(reasons, "; "))
}

func (m pullRequestModel) Init() tea.Cmd {
	return tea.Batch(m.loadCmd(), m.checksTickCmd())
}

func (m pullRequestModel) loadCmd() tea.Cmd {
	ctx, service, session := m.ctx, m.service, m.session
	if m.loaded || session == nil {
		return func() tea.Msg {
			snapshot, err := service.Load(ctx)
			return pullRequestsLoadedMsg{snapshot: snapshot, err: err}
		}
	}
	return func() tea.Msg {
		found := make(chan SessionPullRequests, 1)
		go func() { found <- session(ctx) }()
		snapshot, err := service.Load(ctx)
		return pullRequestsLoadedMsg{snapshot: snapshot, session: <-found, err: err}
	}
}

func (m pullRequestModel) checksTickCmd() tea.Cmd {
	if m.refreshInterval <= 0 {
		return nil
	}
	// Ticks come often enough for a running job's log; checks keep their
	// own pace through nextRefresh.
	return tea.Tick(min(m.refreshInterval, liveLogRefresh), func(time.Time) tea.Msg { return prChecksTickMsg{} })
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
// are loading or loaded for its current head commit. A new head commit
// discards checks loaded for the old one.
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
	if state.head != pull.HeadCommit {
		*state = prChecks{}
	} else if state.loading || (state.loaded && !force) {
		return nil
	}
	state.head, state.loading = pull.HeadCommit, true
	ctx, service, workspace := m.ctx, m.service, m.snapshot.Workspace
	return func() tea.Msg {
		checks, err := service.Checks(ctx, workspace, pull)
		return prChecksLoadedMsg{number: pull.Number, head: pull.HeadCommit, checks: checks, err: err}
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
	if state.head != pull.HeadCommit {
		*state = prDiff{}
	} else if state.loading || (state.loaded && !force) {
		return nil
	}
	state.head, state.loading = pull.HeadCommit, true
	ctx, service, workspace := m.ctx, m.service, m.snapshot.Workspace
	return func() tea.Msg {
		files, err := service.Diff(ctx, workspace, pull)
		return prDiffLoadedMsg{number: pull.Number, head: pull.HeadCommit, files: files, err: err}
	}
}

func (m pullRequestModel) loadJobCmd(force bool) tea.Cmd {
	check := m.jobCheck
	state := m.jobs[check.JobKey()]
	if state == nil {
		state = &prJob{}
		m.jobs[check.JobKey()] = state
	}
	if state.loading || (state.loaded && !force) {
		return nil
	}
	state.loading = true
	ctx, service, workspace := m.ctx, m.service, m.snapshot.Workspace
	return func() tea.Msg {
		job, err := service.Job(ctx, workspace, check)
		return prJobLoadedMsg{id: check.JobKey(), job: job, err: err}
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
		if initial := initialPullRequest(m.snapshot, msg.session); first && initial >= 0 {
			m.cursor = initial
			m.openDetail(m.snapshot.PullRequests[initial].Number)
		} else {
			m.applySnapshot()
		}
		if m.screen != prListScreen {
			// Reloads only when the head commit moved since the last load.
			cmds := []tea.Cmd{m.loadChecksCmd(false)}
			if m.tab == prDiffTab {
				cmds = append(cmds, m.loadDiffCmd(false))
			}
			return m, tea.Batch(cmds...)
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
		if state == nil || state.head != msg.head {
			return m, nil // for a head commit that has since moved
		}
		// Keep the cursor on the same check when a refresh re-sorts them.
		var selected *pullrequest.Check
		if msg.number == m.detail && m.checkCursor < len(state.checks) {
			check := state.checks[m.checkCursor]
			selected = &check
		}
		unchanged := state.loaded && msg.err == nil && pullrequest.Summarize(msg.checks) == pullrequest.Summarize(state.checks)
		// A failed refresh keeps the checks that were already shown.
		state.loading, state.loaded, state.err = false, true, msg.err
		if msg.err == nil {
			state.checks = msg.checks
		}
		if unchanged {
			state.backoff = min(max(2*state.backoff, m.refreshInterval), maxChecksBackoff)
		} else {
			state.backoff = m.refreshInterval
		}
		state.nextRefresh = m.now().Add(state.backoff)
		if msg.number == m.detail {
			m.checkCursor = max(0, min(m.checkCursor, len(state.checks)-1))
			if selected != nil {
				for index, check := range state.checks {
					if check.Name == selected.Name && check.Workflow == selected.Workflow {
						m.checkCursor = index
						break
					}
				}
			}
		}
	case prDiffLoadedMsg:
		state := m.diffs[msg.number]
		if state == nil || state.head != msg.head {
			return m, nil
		}
		state.loading, state.loaded, state.err = false, true, msg.err
		if msg.err == nil {
			state.files = msg.files
			state.tree = buildDiffTree(msg.files)
			state.rows, state.starts = buildDiffRows(msg.files)
		}
		m.clampScroll()
	case prJobLoadedMsg:
		state := m.jobs[msg.id]
		if state == nil {
			return m, nil
		}
		refresh := state.loaded
		viewing := m.screen == prJobScreen && m.jobCheck.JobKey() == msg.id
		atEnd := viewing && m.scroll >= len(state.lines)-m.bodyHeight()
		wasRunning := state.job.State == pullrequest.CheckPending
		base := liveRefresh(m.snapshot.Workspace.Forge)
		if msg.err != nil {
			state.follow.record(liveSame, base)
		} else if change := state.follow.recordJob(state.job, msg.job, base); !refresh || change != liveSame {
			state.job = msg.job
			state.lines, state.errors, state.groups = parseLog(msg.job.Log)
		}
		state.nextRefresh = m.now().Add(state.follow.wait)
		state.loading, state.loaded, state.err = false, true, msg.err
		switch {
		case !viewing:
		case !refresh:
			m.scroll = initialLogScroll(state, m.bodyHeight())
		case wasRunning && state.job.State == pullrequest.CheckFail && len(state.errors) > 0:
			m.scroll = initialLogScroll(state, m.bodyHeight())
		case atEnd:
			// Follow a running job's log as it grows.
			m.scroll = len(state.lines)
		}
		m.clampScroll()
	case prChecksTickMsg:
		return m, tea.Batch(m.checksTickCmd(), m.refreshRunningCmd())
	case prLinkMsg:
		m.notice, m.err = msg.notice, msg.err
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
	if state := m.checks[m.detail]; state != nil && state.loaded && pullrequest.Summarize(state.checks).Pending > 0 && !m.now().Before(state.nextRefresh) {
		cmds = append(cmds, m.loadChecksCmd(true))
	}
	if m.screen == prJobScreen {
		if state := m.jobs[m.jobCheck.JobKey()]; state != nil && state.loaded && state.follow.follows(state.job) && !m.now().Before(state.nextRefresh) {
			cmds = append(cmds, m.loadJobCmd(true))
		}
	}
	return tea.Batch(cmds...)
}

// applySnapshot keeps the viewed pull request open across refreshes.
func (m *pullRequestModel) applySnapshot() {
	if m.screen != prListScreen {
		if index := m.indexOf(m.detail); index >= 0 {
			m.cursor = index
		} else {
			m.leaveDetail()
		}
	}
	m.cursor = max(0, min(m.cursor, len(m.snapshot.PullRequests)-1))
	m.clampScroll()
}

// initialPullRequest is the index of the pull request the viewer opens with,
// or -1 for the list: the newest open one the session created, then one it
// mentions, preferring the checked-out branch's, then the checked-out
// branch's. Once everything the session created here is closed, the
// checked-out branch may belong to another session, so the list is shown.
func initialPullRequest(snapshot pullrequest.Snapshot, session SessionPullRequests) int {
	find := func(links []string) int {
		for _, link := range links {
			for index, pull := range snapshot.PullRequests {
				if strings.EqualFold(pull.URL, link) {
					return index
				}
			}
		}
		return -1
	}
	if index := find(session.Created); index >= 0 {
		return index
	}
	if len(snapshot.PullRequests) > 0 {
		repository := PullRequestRepository(snapshot.PullRequests[0].URL)
		if slices.ContainsFunc(session.Created, func(created string) bool { return PullRequestRepository(created) == repository }) {
			return -1
		}
	}
	current := snapshot.Current
	if current >= 0 {
		link := snapshot.PullRequests[current].URL
		if slices.ContainsFunc(session.Mentioned, func(mentioned string) bool { return strings.EqualFold(mentioned, link) }) {
			return current
		}
	}
	if index := find(session.Mentioned); index >= 0 {
		return index
	}
	return current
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
	m.notice = ""
	if m.pending != nil {
		switch key {
		case "y", "Y":
			pull, ok := m.viewed()
			action := *m.pending
			m.pending = nil
			if !ok {
				return m, nil
			}
			// Checks may have refreshed while the prompt was open.
			if reason := m.mergeBlocker(pull); reason != "" {
				m.result, m.err = nil, errors.New(reason)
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
	if key == "w" || key == "y" {
		pull, ok := m.focused()
		if !ok || pull.URL == "" {
			return m, nil
		}
		m.result, m.err = nil, nil
		if key == "w" {
			return m, m.openLinkCmd(pull)
		}
		return m, m.copyLinkCmd(pull)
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
		pull, ok := m.viewed()
		if !ok {
			return m, nil
		}
		if reason := m.mergeBlocker(pull); reason != "" {
			m.result, m.err = nil, errors.New(reason)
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
		if !check.HasJob {
			kind := "an Actions job"
			if m.snapshot.Workspace.Forge == pullrequest.ForgeAzureDevOps {
				kind = "a pipeline build"
			}
			m.result = nil
			m.err = fmt.Errorf("%s is not %s, so its log cannot be shown here; see %s", check.Name, kind, check.Link)
			if check.Link == "" {
				m.err = fmt.Errorf("%s has no log to show", check.Name)
			}
			return m, nil
		}
		m.screen, m.jobCheck, m.scroll, m.err = prJobScreen, check, 0, nil
		if state := m.jobs[check.JobKey()]; state != nil && state.loaded {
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
		if state := m.jobs[m.jobCheck.JobKey()]; state != nil {
			// Resumes live reads that paused.
			state.follow.idle = 0
		}
		return m, m.loadJobCmd(true)
	case "e", "E":
		if state := m.jobs[m.jobCheck.JobKey()]; state != nil {
			m.scroll = nextMarkScroll(state.errors, m.scroll, 3, key == "e")
		}
	case "n", "p", "]", "[":
		if state := m.jobs[m.jobCheck.JobKey()]; state != nil {
			m.scroll = nextMarkScroll(state.groups, m.scroll, 0, key == "n" || key == "]")
		}
	default:
		m.scrollKey(key)
	}
	m.clampScroll()
	return m, nil
}

func (m *pullRequestModel) scrollKey(key string) {
	m.scroll = scrollPosition(key, m.scroll, m.bodyHeight())
}

// Callers clamp the result to their list or document bounds.
func scrollPosition(key string, position, height int) int {
	page := max(1, height/2)
	switch key {
	case "up", "k":
		return position - 1
	case "down", "j":
		return position + 1
	case "pgup", "ctrl+u":
		return position - page
	case "pgdown", "ctrl+d", " ":
		return position + page
	case "g", "home":
		return 0
	case "G", "end":
		return math.MaxInt
	}
	return position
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
		if state := m.jobs[m.jobCheck.JobKey()]; state != nil {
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

// RunPullRequests starts the pull request viewer used by the tmux popup. It
// prefers the pull requests of the agent session it was opened from; session
// is nil without one.
func RunPullRequests(ctx context.Context, service PullRequestService, session SessionPullRequestsFunc) error {
	if service == nil {
		return fmt.Errorf("tui: pull request service is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	model := newPullRequestModel(ctx, service)
	model.session = session
	defer model.cancel()
	_, err := tea.NewProgram(model, tea.WithContext(ctx), tea.WithAltScreen()).Run()
	return err
}
