package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/pullrequest"
)

// PullRequestService is the forge boundary behind the pull request viewer.
type PullRequestService interface {
	Load(context.Context) (pullrequest.Snapshot, error)
	Merge(context.Context, pullrequest.Workspace, pullrequest.MergeRequest) (pullrequest.MergeResult, error)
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

type pullRequestsLoadedMsg struct {
	snapshot pullrequest.Snapshot
	err      error
}

type pullRequestMergedMsg struct {
	result pullrequest.MergeResult
	err    error
}

type pullRequestModel struct {
	ctx      context.Context
	cancel   context.CancelFunc
	service  PullRequestService
	snapshot pullrequest.Snapshot
	loaded   bool
	loading  bool
	// detail is the number of the pull request being viewed, or 0 for the list.
	detail  int
	cursor  int
	scroll  int
	pending *pullRequestAction
	merging bool
	result  *pullrequest.MergeResult
	err     error
	width   int
	height  int
}

func newPullRequestModel(ctx context.Context, service PullRequestService) pullRequestModel {
	ctx, cancel := context.WithCancel(ctx)
	return pullRequestModel{ctx: ctx, cancel: cancel, service: service, loading: true, width: 80, height: 24}
}

func (m pullRequestModel) Init() tea.Cmd { return m.loadCmd() }

func (m pullRequestModel) loadCmd() tea.Cmd {
	ctx, service := m.ctx, m.service
	return func() tea.Msg {
		snapshot, err := service.Load(ctx)
		return pullRequestsLoadedMsg{snapshot: snapshot, err: err}
	}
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
	case pullRequestMergedMsg:
		m.merging = false
		if msg.err != nil {
			m.err = msg.err
			return m, nil
		}
		m.result = &msg.result
		m.detail, m.scroll = 0, 0
		m.loading = true
		return m, m.loadCmd()
	case tea.KeyMsg:
		return m.handleKey(msg)
	}
	return m, nil
}

// applySnapshot keeps the viewed pull request open across refreshes. The
// first load opens the pull request for the checked-out branch directly.
func (m *pullRequestModel) applySnapshot(first bool) {
	pulls := m.snapshot.PullRequests
	if first && m.snapshot.Current >= 0 {
		m.cursor = m.snapshot.Current
		m.detail = pulls[m.cursor].Number
		return
	}
	if m.detail != 0 {
		if index := m.indexOf(m.detail); index >= 0 {
			m.cursor = index
		} else {
			m.detail, m.scroll, m.pending = 0, 0, nil
		}
	}
	m.cursor = max(0, min(m.cursor, len(pulls)-1))
	m.clampScroll()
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

	switch key {
	case "q":
		m.cancel()
		return m, tea.Quit
	case "esc":
		if m.detail == 0 {
			m.cancel()
			return m, tea.Quit
		}
		m.detail, m.scroll = 0, 0
		return m, nil
	case "r":
		if !m.loading {
			m.loading, m.err = true, nil
			return m, m.loadCmd()
		}
		return m, nil
	}

	if m.detail == 0 {
		switch key {
		case "up", "k":
			m.cursor = max(0, m.cursor-1)
		case "down", "j":
			m.cursor = max(0, min(len(m.snapshot.PullRequests)-1, m.cursor+1))
		case "enter", "l", "right":
			if m.cursor < len(m.snapshot.PullRequests) {
				m.detail, m.scroll = m.snapshot.PullRequests[m.cursor].Number, 0
				m.result = nil
			}
		}
		return m, nil
	}

	switch key {
	case "up", "k":
		m.scroll--
	case "down", "j":
		m.scroll++
	case "pgup", "ctrl+u":
		m.scroll -= max(1, m.bodyHeight()/2)
	case "pgdown", "ctrl+d", " ":
		m.scroll += max(1, m.bodyHeight()/2)
	case "g", "home":
		m.scroll = 0
	case "G", "end":
		m.scroll = len(m.detailLines())
	case "backspace", "h", "left":
		m.detail, m.scroll = 0, 0
		return m, nil
	default:
		for index := range pullRequestActions {
			if pullRequestActions[index].key == key {
				if pull, ok := m.viewed(); ok && pull.Draft {
					m.result, m.err = nil, fmt.Errorf("#%d is a draft; mark it ready for review first", pull.Number)
					return m, nil
				}
				action := pullRequestActions[index]
				m.pending, m.result, m.err = &action, nil, nil
				return m, nil
			}
		}
	}
	m.clampScroll()
	return m, nil
}

func (m *pullRequestModel) clampScroll() {
	if m.detail == 0 {
		m.scroll = 0
		return
	}
	m.scroll = max(0, min(m.scroll, len(m.detailLines())-m.bodyHeight()))
}

func (m pullRequestModel) View() string {
	width, height := max(1, m.width), max(1, m.height)
	notice := m.noticeLines(width)
	bodyHeight := max(1, height-2-len(notice))
	var body []string
	switch {
	case !m.loaded && m.loading:
		body = []string{dimStyle.Render("Loading pull requests...")}
	case !m.loaded:
		body = []string{}
	case m.detail != 0:
		lines := m.detailLines()
		start := max(0, min(m.scroll, len(lines)))
		body = lines[start:min(len(lines), start+bodyHeight)]
	default:
		body = m.listLines(width, bodyHeight)
	}
	lines := []string{m.header(width)}
	lines = append(lines, body...)
	for len(lines) < height-1-len(notice) {
		lines = append(lines, "")
	}
	lines = append(lines, notice...)
	lines = append(lines, dimStyle.Render(truncate(m.help(), width)))
	if len(lines) > height {
		lines = lines[len(lines)-height:]
	}
	return strings.Join(lines, "\n")
}

func (m pullRequestModel) header(width int) string {
	title := titleStyle.Render("Pull Requests")
	workspace := m.snapshot.Workspace
	var details []string
	if workspace.Repo != "" {
		details = append(details, workspace.Repo)
	}
	if workspace.Branch != "" {
		details = append(details, "on "+workspace.Branch)
	}
	if m.loading && m.loaded {
		details = append(details, "refreshing...")
	}
	if len(details) == 0 {
		return title
	}
	rest := ansi.Truncate(strings.Join(details, "  "), max(1, width-lipgloss.Width(title)-2), "…")
	return title + "  " + dimStyle.Render(rest)
}

func (m pullRequestModel) bodyHeight() int {
	return max(1, m.height-2-len(m.noticeLines(max(1, m.width))))
}

func (m pullRequestModel) listLines(width, height int) []string {
	pulls := m.snapshot.PullRequests
	if len(pulls) == 0 {
		return []string{dimStyle.Render("No open pull requests.")}
	}
	var lines []string
	if branch := m.snapshot.Workspace.Branch; branch != "" && m.snapshot.Current < 0 {
		lines = append(lines, dimStyle.Render(truncate("No open pull request for "+branch+".", width)), "")
	}
	visible := max(1, height-len(lines))
	offset := max(0, min(m.cursor-visible+1, len(pulls)-visible))
	for index := offset; index < min(len(pulls), offset+visible); index++ {
		pull := pulls[index]
		marker := "  "
		if index == m.snapshot.Current {
			marker = "* "
		}
		row := fmt.Sprintf("%s#%-4d %s", marker, pull.Number, pull.Title)
		meta := pull.HeadBranch + " → " + pull.BaseBranch
		if pull.Draft {
			meta += "  draft"
		}
		if checks := checksSummary(pull.Checks); checks != "" {
			meta += "  " + checks
		}
		row = ansi.Truncate(row, max(1, width-2), "…")
		if available := width - lipgloss.Width(row) - 4; available > 8 {
			row += "  " + ansi.Truncate(meta, available, "…")
		}
		if index == m.cursor {
			lines = append(lines, selectorSelectedStyle.Copy().Width(width).Render(row))
			continue
		}
		lines = append(lines, row)
	}
	return lines
}

func (m pullRequestModel) detailLines() []string {
	pull, ok := m.viewed()
	if !ok {
		return nil
	}
	width := max(1, m.width)
	wrap := lipgloss.NewStyle().Width(width)
	var lines []string
	add := func(text string, style lipgloss.Style) {
		for _, line := range strings.Split(wrap.Render(text), "\n") {
			lines = append(lines, style.Render(line))
		}
	}
	add(fmt.Sprintf("#%d %s", pull.Number, pull.Title), titleStyle)

	state := pull.State
	if pull.Draft {
		state += " (draft)"
	}
	meta := []string{state}
	if pull.Author != "" {
		meta = append(meta, "by "+pull.Author)
	}
	if !pull.UpdatedAt.IsZero() {
		meta = append(meta, "updated "+relativeTime(pull.UpdatedAt, time.Now()))
	}
	add(strings.Join(meta, " · "), dimStyle)

	branches := pull.HeadBranch + " → " + pull.BaseBranch
	if pull.ChangedFiles > 0 || pull.Additions > 0 || pull.Deletions > 0 {
		branches += fmt.Sprintf("   +%d −%d in %d files", pull.Additions, pull.Deletions, pull.ChangedFiles)
	}
	add(branches, branchStyle)

	var status []string
	if checks := checksSummary(pull.Checks); checks != "" {
		status = append(status, "checks "+checks)
	}
	if pull.ReviewDecision != "" {
		status = append(status, "review "+pull.ReviewDecision)
	}
	if pull.Mergeable != "" {
		status = append(status, "merge "+pull.Mergeable)
	}
	if len(status) > 0 {
		style := lipgloss.NewStyle()
		if pull.Checks.Failed > 0 || pull.Mergeable == "conflicts" || pull.Mergeable == "not mergeable" {
			style = errorStyle
		}
		add(strings.Join(status, " · "), style)
	}
	if pull.URL != "" {
		add(pull.URL, dimStyle)
	}
	lines = append(lines, "")
	body := strings.TrimSpace(strings.ReplaceAll(pull.Body, "\r\n", "\n"))
	if body == "" {
		add("No description provided.", dimStyle)
	} else {
		add(body, lipgloss.NewStyle())
	}
	return lines
}

func (m pullRequestModel) noticeLines(width int) []string {
	wrap := func(text string, style lipgloss.Style) []string {
		var lines []string
		for _, line := range strings.Split(lipgloss.NewStyle().Width(width).Render(text), "\n") {
			lines = append(lines, style.Render(line))
		}
		return lines
	}
	switch {
	case m.pending != nil:
		return wrap(m.confirmPrompt(), waitingStyle)
	case m.merging:
		return wrap("Merging...", waitingStyle)
	}
	// A refresh that fails after a merge must not hide what the merge did.
	var lines []string
	if m.result != nil {
		lines = wrap(strings.Join(m.result.Steps, " "), workingStyle)
		for _, warning := range m.result.Warnings {
			lines = append(lines, wrap(warning, waitingStyle)...)
		}
	}
	if m.err != nil {
		lines = append(lines, wrap(m.err.Error(), errorStyle)...)
	}
	return lines
}

func (m pullRequestModel) confirmPrompt() string {
	pull, _ := m.viewed()
	prompt := fmt.Sprintf("%s #%d into %s", m.pending.label, pull.Number, pull.BaseBranch)
	if m.pending.deleteBranch {
		prompt += " and delete " + pull.HeadBranch
	}
	prompt += "?"
	workspace := m.snapshot.Workspace
	onHead, onBase := workspace.IsHead(pull), workspace.Branch == pull.BaseBranch
	switch {
	case m.pending.deleteBranch && pull.CrossRepository:
		prompt += " The branch is in a fork and will be kept."
	case (onHead || onBase) && workspace.Dirty:
		prompt += fmt.Sprintf(" %s has uncommitted changes and stays checked out.", workspace.Branch)
	case onHead:
		prompt += fmt.Sprintf(" Then switch to %s and pull.", pull.BaseBranch)
	case onBase:
		prompt += fmt.Sprintf(" Then pull %s.", pull.BaseBranch)
	}
	return prompt + " [y/N]"
}

func (m pullRequestModel) help() string {
	switch {
	case m.pending != nil:
		return "y confirm  n cancel"
	case m.merging:
		return "ctrl+c quit (the merge may still complete)"
	case m.detail != 0:
		return "j/k scroll  m merge  s squash  M/S and delete branch  esc back  r refresh  q close"
	default:
		return "j/k move  enter view  r refresh  q close"
	}
}

func checksSummary(checks pullrequest.Checks) string {
	if checks.Total() == 0 {
		return ""
	}
	var parts []string
	if checks.Failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed", checks.Failed))
	}
	if checks.Pending > 0 {
		parts = append(parts, fmt.Sprintf("%d pending", checks.Pending))
	}
	if checks.Passed > 0 {
		parts = append(parts, fmt.Sprintf("%d passed", checks.Passed))
	}
	return strings.Join(parts, ", ")
}

func relativeTime(then, now time.Time) string {
	elapsed := now.Sub(then)
	switch {
	case elapsed < time.Minute:
		return "just now"
	case elapsed < time.Hour:
		return fmt.Sprintf("%dm ago", int(elapsed/time.Minute))
	case elapsed < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(elapsed/time.Hour))
	default:
		return fmt.Sprintf("%dd ago", int(elapsed/(24*time.Hour)))
	}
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
