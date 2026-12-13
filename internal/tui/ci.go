package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/pullrequest"
)

type CIService interface {
	LoadCI(context.Context) (pullrequest.CISnapshot, error)
	RunJobs(context.Context, pullrequest.Workspace, pullrequest.CIRun) ([]pullrequest.Check, error)
	Job(context.Context, pullrequest.Workspace, pullrequest.Check) (pullrequest.Job, error)
	Workflows(context.Context, pullrequest.Workspace) ([]pullrequest.Workflow, error)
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
	ref                textinput.Model
	inputs             textarea.Model
	cancelRead         context.CancelFunc
	posting            bool
	err                error
	notice             string
	width, height      int
}

func newCIModel(ctx context.Context, service CIService) *ciModel {
	ref := textinput.New()
	ref.Prompt = "Ref: "
	ref.Cursor.SetMode(cursor.CursorStatic)
	inputs := textarea.New()
	inputs.ShowLineNumbers = false
	inputs.Prompt = "│ "
	inputs.MaxHeight = 0
	inputs.Cursor.SetMode(cursor.CursorStatic)
	return &ciModel{ctx: ctx, service: service, width: 80, height: 24, ref: ref, inputs: inputs}
}

type ciLoaded struct {
	ctx       context.Context
	snapshot  pullrequest.CISnapshot
	workflows []pullrequest.Workflow
	jobs      []pullrequest.Check
	job       pullrequest.Job
	err       error
}

type ciDispatched struct{ err error }

func (m *ciModel) Init() tea.Cmd { return m.load() }

func (m *ciModel) load() tea.Cmd {
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancelRead, m.err = cancel, nil
	screen, service, snapshot := m.screen, m.service, m.snapshot
	run, jobs, job := m.run, m.jobs, m.job
	return func() tea.Msg {
		msg := ciLoaded{ctx: ctx}
		switch screen {
		case ciRuns:
			msg.snapshot, msg.err = service.LoadCI(ctx)
		case ciJobs:
			msg.jobs, msg.err = service.RunJobs(ctx, snapshot.Workspace, snapshot.Runs[run])
		case ciLog:
			msg.job, msg.err = service.Job(ctx, snapshot.Workspace, jobs[job])
		case ciWorkflows:
			msg.workflows, msg.err = service.Workflows(ctx, snapshot.Workspace)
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
	case ciLog:
		m.log = prJob{job: msg.job, loaded: true}
		m.log.lines, m.log.errors, m.log.groups = parseLog(msg.job.Log)
		m.scroll = initialLogScroll(&m.log, m.logHeight())
		m.clampScroll()
	case ciWorkflows:
		m.workflows, m.workflow = msg.workflows, 0
	}
	return nil
}

func (m *ciModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = max(1, msg.Width), max(1, msg.Height)
		m.sizeForm()
		m.clampScroll()
	case ciLoaded:
		return m, m.loaded(msg)
	case ciDispatched:
		m.posting, m.err = false, msg.err
		if msg.err == nil {
			m.notice = "Run requested. Refresh if it hasn't appeared yet."
			m.screen = ciRuns
			m.inputs.Reset()
			return m, m.load()
		}
	case tea.KeyMsg:
		if msg.Type == tea.KeyCtrlC {
			return m, tea.Quit
		}
		if m.posting {
			return m, nil
		}
		if msg.Type == tea.KeyEsc {
			return m, m.back()
		}
		if m.screen != ciForm {
			return m, m.key(msg.String())
		}
		m.err = nil
		switch msg.Type {
		case tea.KeyCtrlS:
			return m, m.submit()
		case tea.KeyTab, tea.KeyShiftTab, tea.KeyEnter:
			if m.ref.Focused() {
				m.ref.Blur()
				return m, m.inputs.Focus()
			}
			if msg.Type != tea.KeyEnter {
				m.inputs.Blur()
				return m, m.ref.Focus()
			}
		}
	}
	var cmd tea.Cmd
	if m.screen == ciForm && !m.posting {
		if m.ref.Focused() {
			m.ref, cmd = m.ref.Update(msg)
		} else {
			m.inputs, cmd = m.inputs.Update(msg)
		}
	}
	return m, cmd
}

func (m *ciModel) back() tea.Cmd {
	if m.cancelRead != nil {
		m.cancelRead()
		m.cancelRead = nil
	}
	m.err, m.notice = nil, ""
	switch m.screen {
	case ciRuns:
		return tea.Quit
	case ciForm:
		m.screen = ciWorkflows
	case ciLog:
		m.log, m.scroll = prJob{}, 0
		m.screen = ciJobs
		if len(m.jobs) == 1 {
			m.screen = ciRuns
		}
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
		if key == "n" && m.snapshot.Workspace.Repo != "" {
			m.screen, m.workflows, m.workflow = ciWorkflows, nil, 0
			return m.load()
		}
		if key == "enter" && len(m.snapshot.Runs) > 0 {
			m.screen, m.jobs, m.job = ciJobs, nil, 0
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
			m.screen, m.err = ciForm, nil
			w := m.snapshot.Workspace
			ref := w.UpstreamBranch
			if ref == "" {
				ref = w.Branch
			}
			m.ref.SetValue(ref)
			m.ref.CursorEnd()
			m.inputs.Reset()
			m.inputs.Blur()
			m.sizeForm()
			return m.ref.Focus()
		}
		m.workflow = move(m.workflow, len(m.workflows))
	}
	return nil
}

func (m *ciModel) sizeForm() {
	m.ref.Width = max(1, m.width-len(m.ref.Prompt)-1)
	m.ref.SetCursor(m.ref.Position())
	m.inputs.SetWidth(m.width)
	m.inputs.SetHeight(max(1, m.bodyHeight()-2))
}

func (m *ciModel) submit() tea.Cmd {
	d := pullrequest.Dispatch{Ref: strings.TrimSpace(m.ref.Value()), Inputs: make(map[string]string)}
	if d.Ref == "" {
		m.err = errors.New("Enter a branch or tag.")
		return nil
	}
	for i, line := range strings.Split(m.inputs.Value(), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		name, value, ok := strings.Cut(line, "=")
		name = strings.TrimSpace(name)
		if !ok || name == "" {
			m.err = fmt.Errorf("line %d: expected name=value", i+1)
			return nil
		}
		if _, exists := d.Inputs[name]; exists {
			m.err = fmt.Errorf("line %d: duplicate parameter", i+1)
			return nil
		}
		d.Inputs[name] = value
	}
	m.posting = true
	ctx, service, w, id := m.ctx, m.service, m.snapshot.Workspace, m.workflows[m.workflow].ID
	return func() tea.Msg { return ciDispatched{service.Dispatch(ctx, w, id, d)} }
}

func (m *ciModel) bodyHeight() int { return max(1, m.height-4) }

func (m *ciModel) logHeight() int {
	return max(1, m.bodyHeight()-len(jobSteps(m.log.job, m.width)))
}

func (m *ciModel) clampScroll() {
	m.scroll = max(0, min(m.scroll, len(m.log.lines)-m.logHeight()))
}

func (m *ciModel) list(count, selected int, row func(int) string) []string {
	var lines []string
	start := max(0, selected-m.bodyHeight()+1)
	for i := start; i < min(count, start+m.bodyHeight()); i++ {
		line := row(i)
		if i == selected {
			line = selectorSelectedStyle.Render(pad(ansi.Strip(line), m.width))
		}
		lines = append(lines, line)
	}
	return lines
}

func (m *ciModel) View() string {
	header := prAppBadge.Render("CI runs") + "  " + prBoldStyle.Render(ansi.Strip(m.snapshot.Workspace.Repo))
	var body []string
	var subtitle, help string
	status := m.notice
	switch m.screen {
	case ciRuns:
		runs := m.snapshot.Runs
		subtitle = fmt.Sprintf("Recent runs: %d", len(runs))
		help = keyHints(m.width, "n", "new run", "enter", "jobs", "r", "refresh", "↑↓", "move", "q", "quit")
		if len(runs) > 0 && status == "" {
			r := runs[m.run]
			status = strings.TrimSpace(fmt.Sprintf("%s  %.8s  %s  %s  %s", r.State, r.Commit, r.Actor, r.Event, r.Title))
		}
		body = m.list(len(runs), m.run, func(i int) string {
			r := runs[i]
			line := fmt.Sprintf("%s #%s  %s  %s", checkIcon(r.State), r.Number, r.Workflow, r.Branch)
			if r.Title != "" {
				line += dimStyle.Render("  " + r.Title)
			}
			if m.width >= 50 && !r.CreatedAt.IsZero() {
				line = joinSides(line, dimStyle.Render(relativeTime(r.CreatedAt, time.Now())), m.width)
			}
			return line
		})
	case ciJobs:
		r := m.snapshot.Runs[m.run]
		subtitle = fmt.Sprintf("#%s  %s  %s · %d jobs", r.Number, r.Workflow, r.Branch, len(m.jobs))
		help = keyHints(m.width, "enter", "log", "esc", "back", "r", "refresh", "↑↓", "move")
		body = m.list(len(m.jobs), m.job, func(i int) string {
			j := m.jobs[i]
			return joinSides(checkIcon(j.State)+"  "+j.Name, shortDuration(j.Duration()), m.width)
		})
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
		body = []string{m.ref.View(), dimStyle.Render("Parameters (optional, one name=value per line)")}
		body = append(body, strings.Split(m.inputs.View(), "\n")...)
		help = keyHints(m.width, "ctrl+s", "run", "tab", "switch field", "esc", "cancel")
	}
	if m.posting {
		status, help = "Requesting run…", ""
	} else if m.err != nil {
		status = errorStyle.Render(strings.TrimSpace(m.notice + " " + issueErrorDetail(m.err)))
	} else if m.cancelRead != nil {
		status = strings.TrimSpace(m.notice + " Loading…")
	}
	return viewerFrame(m.width, m.height, header, subtitle, body, status, help)
}
