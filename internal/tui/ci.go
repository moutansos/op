package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/pullrequest"
)

type CIService interface {
	LoadCI(context.Context) (pullrequest.CISnapshot, error)
	WorkflowRuns(context.Context, pullrequest.Workspace, string) ([]pullrequest.CIRun, error)
	RunJobs(context.Context, pullrequest.Workspace, pullrequest.CIRun) ([]pullrequest.Check, error)
	Job(context.Context, pullrequest.Workspace, pullrequest.Check) (pullrequest.Job, error)
	Workflows(context.Context, pullrequest.Workspace) ([]pullrequest.Workflow, error)
	Parameters(context.Context, pullrequest.Workspace, pullrequest.Workflow, string) ([]pullrequest.CIParameter, error)
	Dispatch(context.Context, pullrequest.Workspace, string, pullrequest.Dispatch) error
}

func RunCI(ctx context.Context, service CIService) error {
	if service == nil {
		return errors.New("tui: CI service is required")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err := tea.NewProgram(newCIModel(ctx, service), tea.WithContext(ctx), tea.WithAltScreen()).Run()
	return err
}

type ciScreen int

const (
	ciRuns ciScreen = iota
	ciJobs
	ciLog
	ciWorkflows
	ciForm
)

type ciModel struct {
	ctx                context.Context
	service            CIService
	screen             ciScreen
	snapshot           pullrequest.CISnapshot
	jobs               []pullrequest.Check
	workflows          []pullrequest.Workflow
	run, job, workflow int
	log                prJob
	scroll             int
	sidebar            bool
	filter, sideCursor int // 0 is All runs, the rest index workflows starting at 1.
	form               ciRunForm
	fromPicker         bool
	cancelRead         context.CancelFunc
	posting            bool
	err                error
	notice             string
	width, height      int
	// live numbers the chain of reads that follows a running run's jobs or
	// job; leaving the screen or reloading it starts a new number.
	live       int
	jobsFollow liveFollow
	cancelLive context.CancelFunc
	tick       func(time.Duration, func(time.Time) tea.Msg) tea.Cmd
	// openedLive records that the only job of a run that had none opened
	// on its own.
	openedLive bool
}

func newCIModel(ctx context.Context, service CIService) *ciModel {
	return &ciModel{ctx: ctx, service: service, width: 80, height: 24, tick: tea.Tick}
}

type ciLoaded struct {
	ctx         context.Context
	snapshot    pullrequest.CISnapshot
	workflows   []pullrequest.Workflow
	workflowErr error
	parameters  []pullrequest.CIParameter
	jobs        []pullrequest.Check
	job         pullrequest.Job
	err         error
}

type ciDispatched struct{ err error }

type ciLiveTick struct{ live int }

type ciLiveRead struct {
	live int
	jobs []pullrequest.Check
	job  pullrequest.Job
	err  error
}

func (m *ciModel) Init() tea.Cmd { return m.load() }

func (m *ciModel) load() tea.Cmd {
	m.stopLive()
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancelRead, m.err = cancel, nil
	screen, service, snapshot := m.screen, m.service, m.snapshot
	run, jobs, job := m.run, m.jobs, m.job
	var workflow pullrequest.Workflow
	var ref string
	if screen == ciForm {
		workflow, ref = m.workflows[m.workflow], m.form.ref()
	} else if screen == ciRuns && m.filter > 0 {
		workflow = m.workflows[m.filter-1]
	}
	return func() tea.Msg {
		msg := ciLoaded{ctx: ctx}
		switch screen {
		case ciRuns:
			if workflow.ID != "" {
				msg.snapshot.Workspace = snapshot.Workspace
				msg.snapshot.Runs, msg.err = service.WorkflowRuns(ctx, snapshot.Workspace, workflow.ID)
			} else {
				msg.snapshot, msg.err = service.LoadCI(ctx)
				if msg.err == nil {
					msg.workflows, msg.workflowErr = service.Workflows(ctx, msg.snapshot.Workspace)
				}
			}
		case ciJobs:
			msg.jobs, msg.err = service.RunJobs(ctx, snapshot.Workspace, snapshot.Runs[run])
		case ciLog:
			msg.job, msg.err = service.Job(ctx, snapshot.Workspace, jobs[job])
		case ciWorkflows:
			msg.workflows, msg.err = service.Workflows(ctx, snapshot.Workspace)
		case ciForm:
			msg.parameters, msg.err = service.Parameters(ctx, snapshot.Workspace, workflow, ref)
		}
		return msg
	}
}

func (m *ciModel) loaded(msg ciLoaded) tea.Cmd {
	if msg.ctx.Err() != nil { // The user left this screen before the read finished.
		return nil
	}
	m.cancelRead()
	m.cancelRead, m.err = nil, msg.err
	if msg.err != nil {
		return nil
	}
	switch m.screen {
	case ciRuns:
		if m.filter == 0 {
			m.workflows, m.sideCursor, m.err = msg.workflows, 0, msg.workflowErr
		}
		selected := 0
		if len(m.snapshot.Runs) > 0 && m.notice == "" && m.snapshot.Workspace.Repo == msg.snapshot.Workspace.Repo {
			for i, run := range msg.snapshot.Runs {
				if run.ID == m.snapshot.Runs[m.run].ID {
					selected = i
					break
				}
			}
		}
		m.snapshot, m.run = msg.snapshot, selected
	case ciJobs:
		m.jobs, m.job = msg.jobs, 0
		if len(m.jobs) == 1 {
			return m.openLog()
		}
		return m.followJobs(liveProgressed)
	case ciLog:
		m.showJob(msg.job)
		return m.followLive()
	case ciWorkflows:
		if m.filter > 0 {
			id := m.workflows[m.filter-1].ID
			m.filter = 0
			for i, workflow := range msg.workflows {
				if workflow.ID == id {
					m.filter = i + 1
				}
			}
			if m.filter == 0 {
				m.screen, m.snapshot.Runs, m.run = ciRuns, nil, 0
				return m.load()
			}
		}
		m.workflows, m.workflow = msg.workflows, 0
	case ciForm:
		m.form.setParameters(msg.parameters, m.width)
	}
	return nil
}

// showJob shows a read of the open job. A re-read keeps a log scrolled to
// its end following it as it grows, and jumps to the first error of a job
// that has just failed.
func (m *ciModel) showJob(job pullrequest.Job) {
	refresh := m.log.loaded
	follow := m.log.follow
	if change := follow.recordJob(m.log.job, job, m.liveBase()); refresh && change == liveSame {
		m.log.follow = follow
		return
	}
	atEnd := m.scroll >= len(m.log.lines)-m.logHeight()
	wasRunning := m.log.job.State == pullrequest.CheckPending
	m.log = prJob{job: job, loaded: true, follow: follow}
	m.log.lines, m.log.errors, m.log.groups = parseLog(job.Log)
	switch {
	case !refresh, wasRunning && job.State == pullrequest.CheckFail && len(m.log.errors) > 0:
		m.scroll = initialLogScroll(&m.log, m.logHeight())
	case atEnd:
		m.scroll = len(m.log.lines)
	}
	m.clampScroll()
	m.jobs[m.job].State = job.State
}

func (m *ciModel) liveBase() time.Duration { return liveRefresh(m.snapshot.Workspace.Forge) }

// running reports whether the open run's jobs or the open job still run.
func (m *ciModel) running() bool {
	switch m.screen {
	case ciJobs:
		if len(m.jobs) == 0 {
			return m.snapshot.Runs[m.run].State == pullrequest.CheckPending
		}
		for _, job := range m.jobs {
			if job.State == pullrequest.CheckPending {
				return true
			}
		}
	case ciLog:
		return m.log.loaded && m.log.job.State == pullrequest.CheckPending
	}
	return false
}

// following reports whether live reads follow the open run's jobs or job.
func (m *ciModel) following() bool {
	switch m.screen {
	case ciJobs:
		return m.running() && m.jobsFollow.idle < maxIdleLiveReads
	case ciLog:
		return m.log.loaded && m.log.follow.follows(m.log.job)
	}
	return false
}

// followJobs records a read of the jobs list and schedules the next one.
func (m *ciModel) followJobs(change liveChange) tea.Cmd {
	m.jobsFollow.record(change, m.liveBase())
	return m.followLive()
}

// followLive schedules the next live read while the screen is followed.
func (m *ciModel) followLive() tea.Cmd {
	if !m.following() {
		return nil
	}
	wait := m.jobsFollow.wait
	if m.screen == ciLog {
		wait = m.log.follow.wait
	}
	live := m.live
	return m.tick(wait, func(time.Time) tea.Msg { return ciLiveTick{live: live} })
}

// stopLive ends the current chain of live reads. The next chain starts at
// full pace, which also resumes live reads that paused.
func (m *ciModel) stopLive() {
	m.live++
	m.jobsFollow = liveFollow{}
	m.log.follow.wait, m.log.follow.idle = 0, 0
	if m.cancelLive != nil {
		m.cancelLive()
		m.cancelLive = nil
	}
}

func (m *ciModel) readLive(live int) tea.Cmd {
	if live != m.live {
		return nil
	}
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancelLive = cancel
	screen, service, workspace, run := m.screen, m.service, m.snapshot.Workspace, m.snapshot.Runs[m.run]
	var check pullrequest.Check
	if screen == ciLog {
		check = m.jobs[m.job]
	}
	return func() tea.Msg {
		msg := ciLiveRead{live: live}
		if screen == ciJobs {
			msg.jobs, msg.err = service.RunJobs(ctx, workspace, run)
		} else {
			msg.job, msg.err = service.Job(ctx, workspace, check)
		}
		return msg
	}
}

func (m *ciModel) liveRead(msg ciLiveRead) tea.Cmd {
	if msg.live != m.live {
		return nil
	}
	m.cancelLive()
	m.cancelLive = nil
	if msg.err != nil {
		// Keep what is shown and try again later.
		m.err = msg.err
		if m.screen == ciJobs {
			return m.followJobs(liveSame)
		}
		m.log.follow.record(liveSame, m.liveBase())
		return m.followLive()
	}
	m.err = nil
	switch m.screen {
	case ciJobs:
		change := liveSame
		if !slices.EqualFunc(m.jobs, msg.jobs, sameCheck) {
			change = liveProgressed
		}
		first := len(m.jobs) == 0
		var selected int64
		if m.job < len(m.jobs) {
			selected = m.jobs[m.job].JobID
		}
		m.jobs, m.job = msg.jobs, 0
		for i, job := range m.jobs {
			if job.JobID == selected {
				m.job = i
				break
			}
		}
		if first && len(m.jobs) == 1 {
			// More jobs may follow, so esc returns to the jobs list.
			m.openedLive = true
			return m.openLog()
		}
		return m.followJobs(change)
	case ciLog:
		m.showJob(msg.job)
		return m.followLive()
	}
	return nil
}

func (m *ciModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = max(1, msg.Width), max(1, msg.Height)
		if m.screen == ciForm {
			m.form.resize(m.width)
		}
		m.clampScroll()
	case ciLoaded:
		return m, m.loaded(msg)
	case ciLiveTick:
		return m, m.readLive(msg.live)
	case ciLiveRead:
		return m, m.liveRead(msg)
	case ciDispatched:
		m.posting, m.err = false, msg.err
		if msg.err == nil {
			m.notice = "Run requested. Refresh if it hasn't appeared yet."
			if m.sidebar || (m.fromPicker && m.filter > 0) {
				// A run started from a highlighted sidebar entry may belong
				// to a different workflow than the currently displayed runs.
				m.filter, m.run, m.snapshot.Runs = m.workflow+1, 0, nil
			}
			m.screen = ciRuns
			m.form = ciRunForm{}
			m.sidebar = false
			return m, m.load()
		}
	case tea.KeyMsg:
		if msg.Type == tea.KeyCtrlC {
			return m, tea.Quit
		}
		if m.posting {
			return m, nil
		}
		if msg.Type == tea.KeyEsc && !m.form.choosing {
			return m, m.back()
		}
		if m.screen != ciForm {
			return m, m.key(msg.String())
		}
	}
	if m.screen == ciForm && !m.posting {
		return m, m.updateForm(msg)
	}
	return m, nil
}

func (m *ciModel) back() tea.Cmd {
	if m.screen == ciRuns && m.sidebar {
		m.sidebar, m.sideCursor = false, m.filter
		return nil
	}
	if m.cancelRead != nil {
		m.cancelRead()
		m.cancelRead = nil
	}
	m.stopLive()
	m.err, m.notice = nil, ""
	openedLive := m.openedLive
	m.openedLive = false
	switch m.screen {
	case ciRuns:
		return tea.Quit
	case ciForm:
		m.form = ciRunForm{}
		m.screen = ciRuns
		if m.fromPicker {
			m.screen = ciWorkflows
		}
	case ciLog:
		m.log, m.scroll = prJob{}, 0
		m.screen = ciJobs
		if openedLive {
			return m.load()
		}
		if len(m.jobs) == 1 {
			m.screen = ciRuns
			return nil
		}
		return m.followJobs(liveProgressed)
	default:
		m.screen = ciRuns
	}
	return nil
}

func (m *ciModel) openLog() tea.Cmd {
	m.screen = ciLog
	return m.load()
}

func (m *ciModel) key(key string) tea.Cmd {
	if key == "q" {
		return tea.Quit
	}
	if m.cancelRead != nil {
		return nil
	}
	m.notice = ""
	if key == "r" {
		return m.load()
	}
	move := func(i, count int) int {
		return max(0, min(count-1, scrollPosition(key, i, m.bodyHeight())))
	}
	switch m.screen {
	case ciRuns:
		if !m.sidebar && (key == "tab" || key == "shift+tab" || key == "left" || key == "h") {
			m.sidebar = true
			m.sideCursor = m.filter
			return nil
		}
		if key == "n" && m.snapshot.Workspace.Repo != "" {
			index := m.filter
			if m.sidebar {
				index = m.sideCursor
			}
			if index > 0 {
				return m.startForm(index - 1)
			}
			m.screen, m.workflow, m.sidebar = ciWorkflows, 0, false
			if len(m.workflows) == 0 {
				return m.load()
			}
			return nil
		}
		if m.sidebar {
			if key == "enter" || key == "right" || key == "l" || key == "tab" || key == "shift+tab" {
				m.sidebar = false
				if m.filter != m.sideCursor {
					m.filter, m.run, m.snapshot.Runs = m.sideCursor, 0, nil
					return m.load()
				}
			} else {
				m.sideCursor = move(m.sideCursor, len(m.workflows)+1)
			}
			return nil
		}
		if key == "enter" && len(m.snapshot.Runs) > 0 {
			m.screen, m.jobs, m.job, m.openedLive = ciJobs, nil, 0, false
			return m.load()
		}
		m.run = move(m.run, len(m.snapshot.Runs))
	case ciJobs:
		if key == "enter" && len(m.jobs) > 0 {
			return m.openLog()
		}
		m.job = move(m.job, len(m.jobs))
	case ciLog:
		switch key {
		case "e", "E":
			m.scroll = nextMarkScroll(m.log.errors, m.scroll, 3, key == "e")
		case "n", "p":
			m.scroll = nextMarkScroll(m.log.groups, m.scroll, 0, key == "n")
		default:
			m.scroll = scrollPosition(key, m.scroll, m.logHeight())
		}
		m.clampScroll()
	case ciWorkflows:
		if key == "enter" && len(m.workflows) > 0 {
			return m.startForm(m.workflow)
		}
		m.workflow = move(m.workflow, len(m.workflows))
	}
	return nil
}

func (m *ciModel) bodyHeight() int { return max(1, m.height-4) }

func (m *ciModel) logHeight() int {
	return max(1, m.bodyHeight()-len(jobSteps(m.log.job, m.width)))
}

func (m *ciModel) clampScroll() {
	m.scroll = max(0, min(m.scroll, len(m.log.lines)-m.logHeight()))
}

func (m *ciModel) list(count, selected int, row func(int) string) []string {
	return ciRows(count, selected, m.width, m.bodyHeight(), true, row)
}

func ciRows(count, selected, width, height int, focused bool, row func(int) string) []string {
	var lines []string
	start := max(0, min(selected-height/2, count-height))
	for i := start; i < min(count, start+height); i++ {
		line := row(i)
		if focused && i == selected {
			line = selectorSelectedStyle.Render(pad(ansi.Strip(line), width))
		}
		lines = append(lines, line)
	}
	return lines
}

func (m *ciModel) runColumns() (string, []string) {
	flowName := func(i int) string {
		if i == 0 {
			return "All runs"
		}
		w := m.workflows[i-1]
		if w.Name == "" {
			return w.ID
		}
		return w.Name
	}
	title := "Workflows"
	if m.snapshot.Workspace.Forge == pullrequest.ForgeAzureDevOps {
		title = "Pipelines"
	}
	wide := m.width >= 52
	left, right := m.width, m.width
	if wide {
		left = min(32, max(15, m.width/4))
		right = m.width - left - 3
	}
	cursor := m.filter
	if m.sidebar {
		cursor = m.sideCursor
	}
	flows := ciRows(len(m.workflows)+1, cursor, left, m.bodyHeight(), m.sidebar, func(i int) string {
		if i == m.filter {
			return prHeadingStyle.Render("● " + flowName(i))
		}
		return "  " + flowName(i)
	})
	if !wide && m.sidebar {
		return title, flows
	}
	runs := m.snapshot.Runs
	subtitle := fmt.Sprintf("%s · %d", flowName(m.filter), len(runs))
	rows := ciRows(len(runs), m.run, right, m.bodyHeight(), !m.sidebar, func(i int) string {
		r := runs[i]
		line := fmt.Sprintf("%s #%s", checkIcon(r.State), r.Number)
		if m.filter == 0 {
			line += "  " + r.Workflow
		}
		line += "  " + r.Branch
		if r.Title != "" {
			line += dimStyle.Render("  " + r.Title)
		}
		if right >= 50 && !r.CreatedAt.IsZero() {
			line = joinSides(line, dimStyle.Render(relativeTime(r.CreatedAt, time.Now())), right)
		}
		return line
	})
	if len(rows) == 0 && m.cancelRead == nil && m.err == nil {
		rows = []string{dimStyle.Render("No recent runs.")}
	}
	if !wide {
		return subtitle, rows
	}
	divider := dimStyle.Render(" │ ")
	body := make([]string, m.bodyHeight())
	for i := range body {
		var l, r string
		if i < len(flows) {
			l = flows[i]
		}
		if i < len(rows) {
			r = rows[i]
		}
		body[i] = pad(l, left) + divider + r
	}
	return pad(prBoldStyle.Render(title), left) + divider + prBoldStyle.Render(subtitle), body
}

func (m *ciModel) View() string {
	header := prAppBadge.Render("CI runs") + "  " + prBoldStyle.Render(ansi.Strip(m.snapshot.Workspace.Repo))
	var body []string
	var subtitle, help string
	status := m.notice
	switch m.screen {
	case ciRuns:
		runs := m.snapshot.Runs
		subtitle, body = m.runColumns()
		help = keyHints(m.width, "tab", "workflows", "n", "new run", "enter", "jobs", "r", "refresh", "↑↓", "move", "q", "quit")
		if m.sidebar {
			help = keyHints(m.width, "enter", "filter", "n", "new run", "esc", "back", "↑↓", "move")
			if m.sideCursor > 0 {
				w := m.workflows[m.sideCursor-1]
				status = w.Name + "  " + w.ID
			}
		} else if len(runs) > 0 && status == "" {
			r := runs[m.run]
			status = strings.TrimSpace(fmt.Sprintf("%s  %.8s  %s  %s  %s", r.State, r.Commit, r.Actor, r.Event, r.Title))
		}
	case ciJobs:
		r := m.snapshot.Runs[m.run]
		subtitle = fmt.Sprintf("#%s  %s  %s · %d jobs", r.Number, r.Workflow, r.Branch, len(m.jobs))
		help = keyHints(m.width, "enter", "log", "esc", "back", "r", "refresh", "↑↓", "move")
		body = m.list(len(m.jobs), m.job, func(i int) string {
			j := m.jobs[i]
			return joinSides(checkIcon(j.State)+"  "+j.Name, shortDuration(j.Duration()), m.width)
		})
		if len(m.jobs) == 0 && m.cancelRead == nil && m.err == nil {
			body = []string{dimStyle.Render("No jobs.")}
			if m.running() {
				body = []string{dimStyle.Render("No jobs yet.")}
			}
		}
	case ciLog:
		subtitle = "#" + m.snapshot.Runs[m.run].Number + "  " + m.jobs[m.job].Name
		help = keyHints(m.width, "esc", "back", "r", "refresh", "↑↓", "scroll", "e/E", "error", "n/p", "step")
		if m.log.loaded {
			subtitle = checkIcon(m.log.job.State) + " " + subtitle
			body = jobSteps(m.log.job, m.width)
			body = append(body, renderJobLines(&m.log, m.scroll, m.width, m.logHeight())...)
		}
	case ciWorkflows:
		subtitle = "Select a workflow or pipeline"
		if len(m.workflows) == 0 && m.cancelRead == nil && m.err == nil {
			subtitle = "No active workflows or pipelines."
		}
		help = keyHints(m.width, "enter", "configure", "esc", "back", "r", "refresh", "↑↓", "move")
		body = m.list(len(m.workflows), m.workflow, func(i int) string {
			w := m.workflows[i]
			return w.Name + "  " + dimStyle.Render(w.ID)
		})
	case ciForm:
		w := m.workflows[m.workflow]
		subtitle = "Run " + w.Name + "  " + w.ID
		body, status, help = m.form.view(m.width, m.bodyHeight())
	}
	if m.posting {
		status, help = "Requesting run…", ""
	} else if m.err != nil {
		status = errorStyle.Render(strings.TrimSpace(m.notice + " " + issueErrorDetail(m.err)))
	} else if m.cancelRead != nil {
		status = strings.TrimSpace(m.notice + " Loading…")
	} else if status == "" && m.following() {
		status = "Live: refreshing automatically."
	} else if status == "" && m.running() {
		status = "Live updates paused after a long time without changes; press r to resume."
	}
	return viewerFrame(m.width, m.height, header, subtitle, body, status, help)
}
