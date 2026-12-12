package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charmbracelet/bubbles/cursor"
	"github.com/charmbracelet/bubbles/textarea"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/pullrequest"
)

type IssueService interface {
	LoadIssues(context.Context) (pullrequest.IssueSnapshot, error)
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

type issuePostedMsg struct{ err error }

type issueModel struct {
	ctx           context.Context
	service       IssueService
	snapshot      pullrequest.IssueSnapshot
	cursor        int
	detail        bool
	comments      []pullrequest.IssueComment
	lines         []string
	scroll        int
	loading       bool
	cancelRead    context.CancelFunc
	editor        textarea.Model
	posting       bool
	readErr       error
	composeErr    error
	notice        string
	width, height int
}

func newIssueModel(ctx context.Context, service IssueService) *issueModel {
	editor := textarea.New()
	editor.ShowLineNumbers = false
	editor.Prompt = "│ "
	editor.MaxHeight = 0
	editor.Cursor.SetMode(cursor.CursorStatic)
	return &issueModel{ctx: ctx, service: service, editor: editor, loading: true, width: 80, height: 24}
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
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		atBottom := m.scroll > 0 && m.scroll+m.bodyHeight() == len(m.lines)
		m.width, m.height = max(1, msg.Width), max(1, msg.Height)
		m.editor.SetWidth(m.width)
		m.editor.SetHeight(m.bodyHeight())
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
	case issuePostedMsg:
		m.posting, m.composeErr = false, msg.err
		if msg.err == nil {
			m.editor.Blur()
			m.editor.Reset()
			m.notice = "Comment posted."
			return m, m.loadComments(true)
		}
	case tea.KeyMsg:
		if msg.Type == tea.KeyCtrlC {
			return m, tea.Quit
		}
		if m.posting {
			return m, nil
		}
		if !m.editor.Focused() {
			return m, m.key(msg.String())
		}
		switch msg.Type {
		case tea.KeyEsc:
			m.editor.Blur()
			m.editor.Reset()
			m.composeErr = nil
			return m, nil
		case tea.KeyCtrlS:
			body := m.editor.Value()
			if strings.TrimSpace(body) == "" {
				m.composeErr = errors.New("Write a comment before posting.")
				return m, nil
			}
			m.posting, m.composeErr = true, nil
			ctx, service, w, number := m.ctx, m.service, m.snapshot.Workspace, m.selected().Number
			return m, func() tea.Msg {
				return issuePostedMsg{service.AddIssueComment(ctx, w, number, body)}
			}
		}
		m.composeErr = nil
	}
	if m.editor.Focused() && !m.posting {
		var cmd tea.Cmd
		m.editor, cmd = m.editor.Update(msg)
		return m, cmd
	}
	return m, nil
}

func (m *issueModel) key(key string) tea.Cmd {
	switch key {
	case "q":
		return tea.Quit
	case "esc":
		if !m.detail {
			return tea.Quit
		}
		m.cancelRead()
		m.detail, m.loading, m.comments, m.lines = false, false, nil, nil
		m.readErr, m.notice, m.scroll = nil, "", 0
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
			m.detail = true
			m.renderThread()
			return m.loadComments(false)
		}
	case "c":
		if m.detail && !m.loading {
			m.editor.SetWidth(m.width)
			m.editor.SetHeight(m.bodyHeight())
			return m.editor.Focus()
		}
	default:
		if m.detail {
			m.scroll = max(0, min(scrollPosition(key, m.scroll, m.bodyHeight()), len(m.lines)-m.bodyHeight()))
		} else {
			m.cursor = max(0, min(scrollPosition(key, m.cursor, m.bodyHeight()), len(m.snapshot.Issues)-1))
		}
	}
	return nil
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
	start := max(0, m.cursor-m.bodyHeight()+1)
	for i := start; i < min(len(m.snapshot.Issues), start+m.bodyHeight()); i++ {
		issue := m.snapshot.Issues[i]
		row := prHeadingStyle.Render(fmt.Sprintf("#%-6d", issue.Number)) + " " + issue.Title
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

func (m *issueModel) View() string {
	header := prAppBadge.Render("Issues") + "  " + prBoldStyle.Render(ansi.Strip(m.snapshot.Workspace.Repo))
	subtitle := dimStyle.Render(fmt.Sprintf("Open issues: %d", len(m.snapshot.Issues)))
	help := keyHints(m.width, "↑↓", "move", "enter", "open", "r", "refresh", "q", "quit")
	var body []string
	notice, err := m.notice, m.readErr
	status := notice
	if m.detail {
		issue := m.selected()
		subtitle = prHeadingStyle.Render(fmt.Sprintf("#%d ", issue.Number)) + prBoldStyle.Render(issue.Title)
		help = keyHints(m.width, "c", "comment", "esc", "back", "↑↓", "scroll", "r", "refresh", "g/G", "top/bottom", "q", "quit")
		body = m.lines[m.scroll:min(len(m.lines), m.scroll+m.bodyHeight())]
		if m.editor.Focused() {
			notice, err = "", m.composeErr
			body = strings.Split(m.editor.View(), "\n")
			help = keyHints(m.width, "ctrl+s", "post", "esc", "cancel", "enter", "newline")
			status = "New comment"
		} else if m.loading {
			status += " Loading comments…"
		} else if status == "" && err == nil {
			status = fmt.Sprintf("Comments: %d", len(m.comments))
		}
	} else if m.loading {
		subtitle = "Loading issues…"
	} else if len(m.snapshot.Issues) == 0 && err == nil {
		subtitle = "No open issues."
	} else {
		body = m.listLines()
	}
	if m.posting {
		status, help = "Posting comment…", ""
	} else if err != nil {
		detail := err.Error()
		var typed *domain.Error
		if errors.As(err, &typed) && typed.Message != "" {
			detail = typed.Message
		}
		detail = domain.RedactURLUserInfo(ansi.Strip(detail))
		status = errorStyle.Render(strings.TrimSpace(notice + " " + strings.Join(strings.Fields(detail), " ")))
	}
	lines := []string{header, subtitle}
	lines = append(lines, body[:min(len(body), m.bodyHeight())]...)
	for len(lines) < m.height-2 {
		lines = append(lines, "")
	}
	lines = append(lines, status, help)
	for i, line := range lines {
		lines[i] = ansi.Truncate(line, m.width, "…")
	}
	return strings.Join(lines[max(0, len(lines)-m.height):], "\n")
}
