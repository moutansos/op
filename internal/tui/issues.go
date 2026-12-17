package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/textinput"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/pullrequest"
)

type IssueService interface {
	LoadIssues(context.Context) (pullrequest.IssueSnapshot, error)
	CreateIssue(context.Context, pullrequest.Workspace, string, string) (pullrequest.Issue, error)
	CloseIssue(context.Context, pullrequest.Workspace, int) error
	IssueComments(context.Context, pullrequest.Workspace, int) ([]pullrequest.IssueComment, error)
	AddIssueComment(context.Context, pullrequest.Workspace, int, string) error
}

func RunIssues(ctx context.Context, service IssueService) error {
	if service == nil {
		return errors.New("tui: issue service is required")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	_, err := tea.NewProgram(newIssueModel(ctx, service), tea.WithContext(ctx), tea.WithAltScreen()).Run()
	return err
}

type issuesLoadedMsg struct {
	snapshot pullrequest.IssueSnapshot
	err      error
}

type issueCommentsMsg struct {
	ctx      context.Context
	comments []pullrequest.IssueComment
	posted   bool
	err      error
}

type issueCreatedMsg struct {
	issue pullrequest.Issue
	err   error
}

type issuePostedMsg struct{ err error }
type issueClosedMsg struct{ err error }

type issueCloseMode int

const (
	issueNoClose issueCloseMode = iota
	issueConfirmClose
	issueCloseWithComment
)

type issueModel struct {
	ctx           context.Context
	service       IssueService
	snapshot      pullrequest.IssueSnapshot
	cursor        int
	top           int
	count         int
	detail        bool
	comments      []pullrequest.IssueComment
	lines         []string
	scroll        int
	loading       bool
	cancelRead    context.CancelFunc
	title         textinput.Model
	editor        textarea.Model
	posting       bool
	closeMode     issueCloseMode
	readErr       error
	composeErr    error
	notice        string
	width, height int
}

func newIssueModel(ctx context.Context, service IssueService) *issueModel {
	title := textinput.New()
	title.Prompt = "Title: "
	title.Cursor.SetMode(cursor.CursorStatic)
	editor := textarea.New()
	editor.ShowLineNumbers = false
	editor.Prompt = "│ "
	editor.MaxHeight = 0
	editor.Cursor.SetMode(cursor.CursorStatic)
	return &issueModel{ctx: ctx, service: service, title: title, editor: editor, loading: true, width: 80, height: 24}
}

func (m *issueModel) Init() tea.Cmd {
	ctx, service := m.ctx, m.service
	return func() tea.Msg {
		snapshot, err := service.LoadIssues(ctx)
		return issuesLoadedMsg{snapshot, err}
	}
}

func (m *issueModel) selected() pullrequest.Issue {
	return m.snapshot.Issues[m.cursor]
}

func (m *issueModel) openIssue() tea.Cmd {
	m.detail = true
	m.renderThread()
	return m.loadComments(false)
}

func (m *issueModel) leaveThread() {
	m.cancelRead()
	m.detail, m.loading, m.comments, m.lines = false, false, nil, nil
	m.readErr, m.notice, m.scroll = nil, "", 0
}

func (m *issueModel) loadComments(posted bool) tea.Cmd {
	m.loading, m.readErr = true, nil
	ctx, cancel := context.WithCancel(m.ctx)
	m.cancelRead = cancel
	service, w, number := m.service, m.snapshot.Workspace, m.selected().Number
	return func() tea.Msg {
		comments, err := service.IssueComments(ctx, w, number)
		return issueCommentsMsg{ctx, comments, posted, err}
	}
}

func (m *issueModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	model, cmd := m.update(msg)
	// Resizes, refreshes, and closes can move the cursor; keep the stored
	// viewport in sync so the next motion does not scroll unexpectedly.
	m.top = m.listStart()
	return model, cmd
}

func (m *issueModel) update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		atBottom := m.scroll > 0 && m.scroll+m.bodyHeight() == len(m.lines)
		m.width, m.height = max(1, msg.Width), max(1, msg.Height)
		m.sizeEditor()
		if m.detail {
			m.renderThread()
			if atBottom {
				m.scroll = max(0, len(m.lines)-m.bodyHeight())
			}
		}
	case issuesLoadedMsg:
		m.loading, m.readErr = false, msg.err
		if msg.err == nil {
			// Keep the selected number when new issues arrive on refresh.
			if len(m.snapshot.Issues) > 0 {
				for i, issue := range msg.snapshot.Issues {
					if issue.Number == m.selected().Number {
						m.cursor = i
						break
					}
				}
			}
			m.snapshot = msg.snapshot
			m.cursor = max(0, min(m.cursor, len(m.snapshot.Issues)-1))
		}
	case issueCommentsMsg:
		// Esc may have closed this thread, even if the same issue is open again.
		if msg.ctx.Err() != nil {
			return m, nil
		}
		m.cancelRead()
		m.loading, m.readErr = false, msg.err
		if msg.err == nil {
			m.comments = msg.comments
			m.renderThread()
			if msg.posted {
				m.scroll = max(0, len(m.lines)-m.bodyHeight())
			}
		}
	case issueCreatedMsg:
		m.posting, m.composeErr = false, msg.err
		if msg.err == nil {
			m.resetEditor()
			// The POST response is authoritative even if the list endpoint is stale.
			issues := m.snapshot.Issues
			m.snapshot.Issues = slices.Insert(issues[:min(len(issues), pullrequest.IssueListLimit-1)], 0, msg.issue)
			m.cursor = 0
			m.notice = fmt.Sprintf("Created #%d.", msg.issue.Number)
			return m, m.openIssue()
		}
	case issuePostedMsg:
		m.posting, m.composeErr = false, msg.err
		if msg.err == nil {
			m.resetEditor()
			m.notice = "Comment posted."
			return m, m.loadComments(true)
		}
	case issueClosedMsg:
		commentPosted := m.closeMode == issueCloseWithComment
		m.posting = false
		m.resetEditor()
		if msg.err != nil {
			if commentPosted {
				// The comment already exists. Return to the thread so retrying
				// the close never resubmits the successful part of the request.
				m.notice = "Comment posted. Close failed: " + issueErrorDetail(msg.err)
				return m, m.loadComments(true)
			}
			m.notice, m.readErr = "Close failed:", msg.err
			return m, nil
		}
		number := m.selected().Number
		m.leaveThread()
		m.snapshot.Issues = slices.Delete(m.snapshot.Issues, m.cursor, m.cursor+1)
		m.cursor = max(0, min(m.cursor, len(m.snapshot.Issues)-1))
		m.notice = fmt.Sprintf("Closed #%d.", number)
	case tea.KeyMsg:
		if msg.Type == tea.KeyCtrlC {
			return m, tea.Quit
		}
		if m.posting {
			return m, nil
		}
		if m.closeMode == issueConfirmClose {
			switch msg.String() {
			case "y", "Y":
				return m, m.closeCmd("")
			case "n", "N", "esc", "enter":
				m.closeMode = issueNoClose
			}
			return m, nil
		}
		if !m.composing() {
			return m, m.key(msg.String())
		}
		m.composeErr = nil
		switch msg.Type {
		case tea.KeyEsc:
			m.resetEditor()
			return m, nil
		case tea.KeyCtrlS:
			return m, m.submit()
		case tea.KeyTab, tea.KeyShiftTab, tea.KeyEnter:
			if m.title.Focused() {
				m.title.Blur()
				return m, m.editor.Focus()
			}
			if !m.detail && msg.Type != tea.KeyEnter {
				m.editor.Blur()
				return m, m.title.Focus()
			}
		}
	}
	if m.composing() && !m.posting {
		var cmd tea.Cmd
		if m.title.Focused() {
			m.title, cmd = m.title.Update(msg)
		} else {
			m.editor, cmd = m.editor.Update(msg)
		}
		return m, cmd
	}
	return m, nil
}

func (m *issueModel) composing() bool { return m.title.Focused() || m.editor.Focused() }

func (m *issueModel) sizeEditor() {
	height := m.bodyHeight()
	if !m.detail {
		m.title.Width = max(1, m.width-len(m.title.Prompt)-1)
		m.title.SetCursor(m.title.Position())
		height -= 2 // title and description label
	}
	m.editor.SetWidth(m.width)
	m.editor.SetHeight(max(1, height))
}

func (m *issueModel) resetEditor() {
	m.title.Blur()
	m.title.Reset()
	m.editor.Blur()
	m.editor.Reset()
	m.composeErr = nil
	m.closeMode = issueNoClose
}

func (m *issueModel) closeCmd(comment string) tea.Cmd {
	m.posting = true
	ctx, service, w, number := m.ctx, m.service, m.snapshot.Workspace, m.selected().Number
	return func() tea.Msg {
		if comment != "" {
			if err := service.AddIssueComment(ctx, w, number, comment); err != nil {
				return issuePostedMsg{err}
			}
		}
		return issueClosedMsg{service.CloseIssue(ctx, w, number)}
	}
}

func (m *issueModel) submit() tea.Cmd {
	ctx, service, w, body := m.ctx, m.service, m.snapshot.Workspace, m.editor.Value()
	if !m.detail {
		title := strings.TrimSpace(m.title.Value())
		if title == "" {
			m.composeErr = errors.New("Enter an issue title.")
			m.editor.Blur()
			return m.title.Focus()
		}
		m.posting = true
		return func() tea.Msg {
			issue, err := service.CreateIssue(ctx, w, title, body)
			return issueCreatedMsg{issue, err}
		}
	}
	if strings.TrimSpace(body) == "" {
		m.composeErr = errors.New("Write a comment before posting.")
		return nil
	}
	if m.closeMode == issueCloseWithComment {
		return m.closeCmd(body)
	}
	m.posting = true
	number := m.selected().Number
	return func() tea.Msg {
		return issuePostedMsg{service.AddIssueComment(ctx, w, number, body)}
	}
}

func (m *issueModel) key(key string) tea.Cmd {
	// Digits build a vim-style count for the next motion. A leading 0 is not a count.
	if key != "" && strings.Trim(key, "0123456789") == "" && (m.count > 0 || key[0] != '0') {
		for _, digit := range key {
			m.count = min(m.count*10+int(digit-'0'), maxMotionCount)
		}
		return nil
	}
	count := m.count
	m.count = 0
	if count > 0 && key == "esc" {
		return nil
	}
	switch key {
	case "q":
		return tea.Quit
	case "esc":
		if !m.detail {
			return tea.Quit
		}
		m.leaveThread()
	case "r":
		if !m.loading {
			m.notice, m.readErr = "", nil
			if m.detail {
				return m.loadComments(false)
			}
			m.loading = true
			return m.Init()
		}
	case "enter":
		if !m.detail && !m.loading && len(m.snapshot.Issues) > 0 {
			m.notice = ""
			return m.openIssue()
		}
	case "n":
		if !m.detail && !m.loading && m.readErr == nil {
			m.notice = ""
			m.sizeEditor()
			return m.title.Focus()
		}
	case "x":
		if m.detail && !m.loading {
			m.closeMode = issueConfirmClose
		}
	case "c", "X":
		if m.detail && !m.loading {
			if key == "X" {
				m.closeMode = issueCloseWithComment
			}
			m.sizeEditor()
			return m.editor.Focus()
		}
	default:
		if m.detail {
			m.scroll = max(0, min(countedPosition(key, m.scroll, m.bodyHeight(), count), len(m.lines)-m.bodyHeight()))
		} else {
			m.cursor = max(0, min(countedPosition(key, m.cursor, m.bodyHeight(), count), len(m.snapshot.Issues)-1))
		}
	}
	return nil
}

const maxMotionCount = 9999

// countedPosition applies a vim count: 5j moves five lines and 5G or 5g jumps
// to line five. Paging keys ignore the count, and without one it behaves like
// scrollPosition.
func countedPosition(key string, position, height, count int) int {
	if count > 0 {
		switch key {
		case "up", "k":
			return position - count
		case "down", "j":
			return position + count
		case "g", "G":
			return count - 1
		}
	}
	return scrollPosition(key, position, height)
}

// listStart keeps the viewport still while the cursor stays on screen, so
// relative numbers point at rows both above and below it.
func (m *issueModel) listStart() int {
	height := m.bodyHeight()
	top := max(min(m.top, m.cursor), m.cursor-height+1)
	return max(0, min(top, len(m.snapshot.Issues)-height))
}

// Reserve two header rows, a status line, and key hints.
func (m *issueModel) bodyHeight() int { return max(1, m.height-4) }

// Wrap once per read or resize rather than on every scroll or keystroke.
func (m *issueModel) renderThread() {
	issue := m.selected()
	width := max(1, m.width-4)
	lines := []string{prHeadingStyle.Render(issue.Author)}
	if strings.TrimSpace(issue.Body) == "" {
		lines = append(lines, dimStyle.Render("  No description provided."))
	} else {
		lines = append(lines, markdownLines(issue.Body, width)...)
	}
	for _, comment := range m.comments {
		header := prHeadingStyle.Render(comment.Author)
		if !comment.CreatedAt.IsZero() {
			header += dimStyle.Render(" · " + relativeTime(comment.CreatedAt, time.Now()))
		}
		lines = append(lines, "", header)
		lines = append(lines, markdownLines(comment.Body, width)...)
	}
	m.lines = lines
	m.scroll = max(0, min(m.scroll, len(lines)-m.bodyHeight()))
}

func (m *issueModel) listLines() []string {
	var lines []string
	start := m.listStart()
	// Like vim's number and relativenumber: the cursor row shows its position
	// for counted G jumps and other rows show their distance for j and k.
	gutter := len(strconv.Itoa(len(m.snapshot.Issues)))
	for i := start; i < min(len(m.snapshot.Issues), start+m.bodyHeight()); i++ {
		issue := m.snapshot.Issues[i]
		number := dimStyle.Render(fmt.Sprintf("%*d", gutter, max(i-m.cursor, m.cursor-i)))
		if i == m.cursor {
			number = fmt.Sprintf("%-*d", gutter, i+1)
		}
		row := number + " " + prHeadingStyle.Render(fmt.Sprintf("#%-6d", issue.Number)) + " " + issue.Title
		if m.width >= 60 {
			row = joinSides(row, dimStyle.Render(truncate(issue.Author, 24)), m.width)
		}
		if i == m.cursor {
			row = selectorSelectedStyle.Render(pad(ansi.Strip(row), m.width))
		}
		lines = append(lines, row)
	}
	return lines
}

func issueErrorDetail(err error) string {
	detail := err.Error()
	var typed *domain.Error
	if errors.As(err, &typed) && typed.Message != "" {
		detail = typed.Message
	}
	detail = domain.RedactURLUserInfo(ansi.Strip(detail))
	return strings.Join(strings.Fields(detail), " ")
}

func (m *issueModel) View() string {
	header := prAppBadge.Render("Issues") + "  " + prBoldStyle.Render(ansi.Strip(m.snapshot.Workspace.Repo))
	subtitle := dimStyle.Render(fmt.Sprintf("Open issues: %d", len(m.snapshot.Issues)))
	help := keyHints(m.width, "n", "new issue", "enter", "open", "↑↓", "move", "r", "refresh", "q", "quit", "5j/5G", "jump")
	var body []string
	notice, err := m.notice, m.readErr
	status := notice
	if !m.detail && m.composing() {
		subtitle = prHeadingStyle.Render("New issue")
		body = []string{m.title.View(), dimStyle.Render("Description (optional)")}
		body = append(body, strings.Split(m.editor.View(), "\n")...)
		help = keyHints(m.width, "ctrl+s", "create", "tab", "switch field", "esc", "cancel")
		err = m.composeErr
	} else if m.detail {
		issue := m.selected()
		subtitle = prHeadingStyle.Render(fmt.Sprintf("#%d ", issue.Number)) + prBoldStyle.Render(issue.Title)
		help = keyHints(m.width, "c", "comment", "x", "close", "X", "close with comment", "esc", "back", "↑↓", "scroll", "r", "refresh", "g/G", "top/bottom", "q", "quit")
		body = m.lines[m.scroll:min(len(m.lines), m.scroll+m.bodyHeight())]
		if m.closeMode == issueConfirmClose {
			status, err = fmt.Sprintf("Close #%d? [y/N]", issue.Number), nil
			help = keyHints(m.width, "y", "close", "esc", "cancel")
		} else if m.editor.Focused() {
			notice, err = "", m.composeErr
			body = strings.Split(m.editor.View(), "\n")
			help = keyHints(m.width, "ctrl+s", "post", "esc", "cancel", "enter", "newline")
			status = "New comment"
			if m.closeMode == issueCloseWithComment {
				status = fmt.Sprintf("Close #%d with comment", issue.Number)
				help = keyHints(m.width, "ctrl+s", "post and close", "esc", "cancel", "enter", "newline")
			}
		} else if m.loading {
			status += " Loading comments…"
		} else if status == "" && err == nil {
			status = fmt.Sprintf("Comments: %d", len(m.comments))
		}
	} else if m.loading {
		subtitle = "Loading issues…"
		help = keyHints(m.width, "q", "quit")
	} else if err != nil {
		help = keyHints(m.width, "r", "retry", "q", "quit")
		body = m.listLines()
	} else if len(m.snapshot.Issues) == 0 && err == nil {
		subtitle = "No open issues."
	} else {
		body = m.listLines()
	}
	if m.posting {
		status, help = "Posting comment…", ""
		if !m.detail {
			status = "Creating issue…"
		} else if m.closeMode != issueNoClose {
			status = fmt.Sprintf("Closing #%d…", m.selected().Number)
		}
	} else if err != nil {
		status = errorStyle.Render(strings.TrimSpace(notice + " " + issueErrorDetail(err)))
	}
	if m.count > 0 && !m.posting {
		status = joinSides(status, prKeyStyle.Render(strconv.Itoa(m.count)), m.width)
	}
	return viewerFrame(m.width, m.height, header, subtitle, body, status, help)
}

func viewerFrame(width, height int, header, subtitle string, body []string, status, help string) string {
	lines := []string{header, subtitle}
	lines = append(lines, body[:min(len(body), max(1, height-4))]...)
	for len(lines) < height-2 {
		lines = append(lines, "")
	}
	lines = append(lines, status, help)
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, width, "…")
	}
	return strings.Join(lines[max(0, len(lines)-height):], "\n")
}
