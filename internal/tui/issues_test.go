package tui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/pullrequest"
)

type fakeIssues struct {
	issues           []pullrequest.Issue
	threads          map[int][]pullrequest.IssueComment
	reads, posts     int
	creates          int
	closed           []int
	closeErr         error
	readErr, postErr error
}

func (s *fakeIssues) LoadIssues(context.Context) (pullrequest.IssueSnapshot, error) {
	return pullrequest.IssueSnapshot{Workspace: pullrequest.Workspace{Repo: "org/repo"}, Issues: s.issues}, nil
}

func (s *fakeIssues) CreateIssue(_ context.Context, w pullrequest.Workspace, title, body string) (pullrequest.Issue, error) {
	s.creates++
	if w.Repo != "org/repo" {
		return pullrequest.Issue{}, errors.New("wrong repository")
	}
	return pullrequest.Issue{Number: 23, Title: title, Body: body, Author: "me"}, s.postErr
}

func (s *fakeIssues) IssueComments(_ context.Context, _ pullrequest.Workspace, number int) ([]pullrequest.IssueComment, error) {
	s.reads++
	return s.threads[number], s.readErr
}

func (s *fakeIssues) CloseIssue(_ context.Context, w pullrequest.Workspace, number int) error {
	if w.Repo != "org/repo" {
		return errors.New("wrong repository")
	}
	s.closed = append(s.closed, number)
	return s.closeErr
}

func (s *fakeIssues) AddIssueComment(_ context.Context, w pullrequest.Workspace, number int, body string) error {
	s.posts++
	if w.Repo != "org/repo" {
		return errors.New("wrong repository")
	}
	if s.postErr == nil {
		s.threads[number] = append(s.threads[number], pullrequest.IssueComment{Author: "me", Body: body})
	}
	return s.postErr
}

func loadedIssues(t *testing.T) (*issueModel, *fakeIssues) {
	t.Helper()
	service := &fakeIssues{
		issues:  []pullrequest.Issue{{Number: 22, Title: "First"}, {Number: 17, Title: "Issues view", Body: "Details", Author: "Alex"}},
		threads: map[int][]pullrequest.IssueComment{17: {{Author: "Lee", Body: "Existing comment"}}},
	}
	m := newIssueModel(t.Context(), service)
	drain(t, m, m.Init())
	return m, service
}

func TestCreateFirstIssueAndCommentOnIt(t *testing.T) {
	m, s := loadedIssues(t)
	s.issues = nil
	press(t, m, "r", "n", "discard", "tab", "discard body", "esc", "n")
	if !strings.Contains(plain(m), "New issue") || strings.Contains(plain(m), "discard") || s.creates != 0 {
		t.Fatalf("new issue form after cancel:\n%s", plain(m))
	}
	save := tea.KeyMsg{Type: tea.KeyCtrlS}
	press(t, m, "tab", "details", "enter", "second line")
	if _, cmd := m.Update(save); cmd != nil || !strings.Contains(plain(m), "Enter an issue title") {
		t.Fatalf("empty title accepted:\n%s", plain(m))
	}
	press(t, m, "New task", "tab")
	_, create := m.Update(save)
	if _, duplicate := m.Update(save); duplicate != nil || !strings.Contains(plain(m), "Creating issue") {
		t.Fatal("allowed duplicate create")
	}
	drain(t, m, create)
	if s.creates != 1 || !strings.Contains(plain(m), "#23 New task") || m.selected().Body != "details\nsecond line" {
		t.Fatalf("created issue:\n%s", plain(m))
	}
	press(t, m, "c", "reply")
	_, post := m.Update(save)
	drain(t, m, post)
	press(t, m, "esc")
	if len(s.threads[23]) != 1 || s.threads[23][0].Body != "reply" || !strings.Contains(plain(m), "New task") {
		t.Fatalf("created issue missing from list or wrong thread: %+v\n%s", s.threads, plain(m))
	}
}

func TestCreateIssueKeepsDraftOnFailureAndAllowsTitleOnly(t *testing.T) {
	m, s := loadedIssues(t)
	s.postErr = errors.New("access denied")
	press(t, m, "n", "first title", "enter", "description")
	save := tea.KeyMsg{Type: tea.KeyCtrlS}
	_, create := m.Update(save)
	drain(t, m, create)
	view := plain(m)
	if !strings.Contains(view, "access denied") || !strings.Contains(view, "first title") || !strings.Contains(view, "description") {
		t.Fatalf("lost draft or error:\n%s", view)
	}
	s.postErr = nil
	press(t, m, "esc", "n", "Title only")
	_, create = m.Update(save)
	drain(t, m, create)
	if !strings.Contains(plain(m), "#23 Title only") || !strings.Contains(plain(m), "No description provided") {
		t.Fatalf("title-only issue:\n%s", plain(m))
	}
}

func TestCloseIssueRequiresConfirmationAndRemovesOnlySelectedIssue(t *testing.T) {
	m, s := loadedIssues(t)
	press(t, m, "x", "X", "j", "enter", "x", "esc", "x", "enter", "x")
	if len(s.closed) != 0 || !strings.Contains(plain(m), "Close #17? [y/N]") {
		t.Fatalf("unexpected close before confirmation: %v\n%s", s.closed, plain(m))
	}
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	press(t, m, "y", "esc", "k")
	drain(t, m, cmd)
	if len(s.closed) != 1 || s.closed[0] != 17 || s.posts != 0 || m.detail || m.selected().Number != 22 || len(m.snapshot.Issues) != 1 {
		t.Fatalf("closed = %v, posts = %d\n%s", s.closed, s.posts, plain(m))
	}
	if !strings.Contains(plain(m), "Closed #17.") {
		t.Fatalf("missing close notice:\n%s", plain(m))
	}
	press(t, m, "enter", "x", "y")
	if !strings.Contains(plain(m), "No open issues.") || !strings.Contains(plain(m), "Closed #22.") {
		t.Fatalf("missing empty state after final close:\n%s", plain(m))
	}
}

func TestCloseWithCommentPostsBeforeClosingAndKeepsFailedDraft(t *testing.T) {
	m, s := loadedIssues(t)
	press(t, m, "enter", "X", "discard", "esc", "X")
	save := tea.KeyMsg{Type: tea.KeyCtrlS}
	if _, cmd := m.Update(save); cmd != nil || len(s.closed) != 0 || s.posts != 0 || !strings.Contains(plain(m), "Write a comment") {
		t.Fatalf("canceled or empty closing comment submitted:\n%s", plain(m))
	}
	s.postErr = errors.New("comment denied")
	press(t, m, "Done", "enter", "Verified")
	_, cmd := m.Update(save)
	drain(t, m, cmd)
	view := plain(m)
	if len(s.closed) != 0 || !strings.Contains(view, "comment denied") || !strings.Contains(view, "Verified") || !strings.Contains(view, "post and close") {
		t.Fatalf("unexpected close or lost draft: %v\n%s", s.closed, view)
	}
	s.postErr = nil
	_, cmd = m.Update(save)
	if _, duplicate := m.Update(save); duplicate != nil {
		t.Fatal("duplicate closing comment allowed")
	}
	drain(t, m, cmd)
	if len(s.closed) != 1 || s.closed[0] != 22 || len(s.threads[22]) != 1 || s.threads[22][0].Body != "Done\nVerified" || !strings.Contains(plain(m), "Closed #22.") {
		t.Fatalf("closed = %v, thread = %+v\n%s", s.closed, s.threads[22], plain(m))
	}
}

func TestFailedCloseAfterCommentCanRetryWithoutReposting(t *testing.T) {
	m, s := loadedIssues(t)
	s.closeErr = errors.New("permission denied")
	press(t, m, "j", "enter", "X", "Closing note")
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	drain(t, m, cmd)
	view := plain(m)
	if !strings.Contains(view, "Comment posted. Close failed: permission denied") || !strings.Contains(view, "Closing note") || m.composing() || !m.detail {
		t.Fatalf("partial success lost:\n%s", view)
	}
	s.closeErr = errors.New("offline")
	press(t, m, "x", "y")
	if !strings.Contains(plain(m), "Close failed: offline") || !m.detail || m.selected().Number != 17 {
		t.Fatalf("failed retry lost the issue or showed the old error:\n%s", plain(m))
	}
	s.closeErr = nil
	press(t, m, "x", "y")
	if s.posts != 1 || len(s.closed) != 3 || s.closed[2] != 17 || !strings.Contains(plain(m), "Closed #17.") {
		t.Fatalf("posts = %d, closes = %v\n%s", s.posts, s.closed, plain(m))
	}
}

func TestIssuesReadAndReplyOnlyToSelectedIssue(t *testing.T) {
	m, s := loadedIssues(t)
	press(t, m, "c", "j")
	if s.reads != 0 || !strings.Contains(plain(m), "Issues view") || m.editor.Focused() {
		t.Fatalf("unexpected list state:\n%s", plain(m))
	}
	press(t, m, "enter")
	for _, want := range []string{"#17 Issues view", "Alex", "Details", "Lee", "Existing comment"} {
		if !strings.Contains(plain(m), want) {
			t.Fatalf("missing %q:\n%s", want, plain(m))
		}
	}
	press(t, m, "c", "discard me", "esc", "c")
	save := tea.KeyMsg{Type: tea.KeyCtrlS}
	if _, cmd := m.Update(save); cmd != nil || s.posts != 0 || !strings.Contains(plain(m), "Write a comment") {
		t.Fatal("empty or canceled comment submitted")
	}
	press(t, m, "q", "enter", "second line")
	_, post := m.Update(save)
	if _, duplicate := m.Update(save); duplicate != nil || !strings.Contains(plain(m), "Posting") {
		t.Fatal("allowed concurrent posts")
	}
	drain(t, m, post)
	if s.posts != 1 || s.reads != 2 || len(s.threads[17]) != 2 || s.threads[17][1].Body != "q\nsecond line" || !strings.Contains(plain(m), "second line") {
		t.Fatalf("thread = %+v, view:\n%s", s.threads, plain(m))
	}
}

func TestIssueCommentFailureKeepsDraftAndRefreshFailureDoesNotRepost(t *testing.T) {
	m, s := loadedIssues(t)
	press(t, m, "enter", "c", "a draft")
	s.postErr = errors.New("forbidden")
	save := tea.KeyMsg{Type: tea.KeyCtrlS}
	_, cmd := m.Update(save)
	drain(t, m, cmd)
	if !strings.Contains(plain(m), "forbidden") || !strings.Contains(plain(m), "a draft") {
		t.Fatalf("lost failure or draft:\n%s", plain(m))
	}
	s.postErr, s.readErr = nil, errors.New("offline")
	_, cmd = m.Update(save)
	drain(t, m, cmd)
	if !strings.Contains(plain(m), "Comment posted. offline") || m.editor.Focused() {
		t.Fatalf("post must be distinguished from failed refresh:\n%s", plain(m))
	}
	s.readErr = nil
	press(t, m, "r")
	if s.posts != 2 || !strings.Contains(plain(m), "a draft") {
		t.Fatalf("posts = %d, view:\n%s", s.posts, plain(m))
	}
}

func TestIssueCancelDraftRestoresCommentReadFailure(t *testing.T) {
	m, s := loadedIssues(t)
	s.readErr = errors.New("cannot load comments")
	press(t, m, "enter", "c", "draft", "esc")
	if view := plain(m); !strings.Contains(view, "cannot load comments") || strings.Contains(view, "Comments: 0") {
		t.Fatalf("failed thread shown as empty:\n%s", view)
	}
	s.readErr = nil
	press(t, m, "r")
	if !strings.Contains(plain(m), "Comments: 0") {
		t.Fatalf("missing empty state after retry:\n%s", plain(m))
	}
}

func TestIssueReferencesAndHeadingsWrap(t *testing.T) {
	m, s := loadedIssues(t)
	s.threads[17][0].Body = "#17 is related to a different issue\n## This is a long heading with more words"
	m.Update(tea.WindowSizeMsg{Width: 24, Height: 20})
	press(t, m, "j", "enter")
	view := strings.Join(strings.Fields(plain(m)), " ")
	if !strings.Contains(view, "#17 is related to a different issue This is a long heading with more words") {
		t.Fatalf("lost comment text:\n%s", plain(m))
	}
}

func TestIssueListShowsRelativeNumbersAndJumpsByCount(t *testing.T) {
	service := &fakeIssues{threads: map[int][]pullrequest.IssueComment{}}
	for number := 30; number > 0; number-- {
		service.issues = append(service.issues, pullrequest.Issue{Number: number, Title: fmt.Sprintf("Task %d", number)})
	}
	m := newIssueModel(t.Context(), service)
	drain(t, m, m.Init())
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 12})
	rows := func() []string { return strings.Split(plain(m), "\n")[2:10] }
	if got := rows(); !strings.HasPrefix(got[0], "1  #30") || !strings.HasPrefix(got[3], " 3 #27") {
		t.Fatalf("missing relative numbers:\n%s", plain(m))
	}

	press(t, m, "0", "5")
	if m.cursor != 0 || !strings.HasSuffix(strings.Split(plain(m), "\n")[10], "5") {
		t.Fatalf("pending count not shown:\n%s", plain(m))
	}
	press(t, m, "j")
	if m.selected().Number != 25 || m.count != 0 || !strings.HasPrefix(rows()[0], " 5 #30") {
		t.Fatalf("5j selected #%d:\n%s", m.selected().Number, plain(m))
	}
	press(t, m, "1", "2", "G")
	if m.selected().Number != 19 || !strings.HasPrefix(rows()[7], "12 #19") {
		t.Fatalf("12G selected #%d:\n%s", m.selected().Number, plain(m))
	}
	// Moving up keeps the viewport, so rows below the cursor stay numbered.
	press(t, m, "3", "k")
	if m.selected().Number != 22 || !strings.HasPrefix(rows()[7], " 3 #19") {
		t.Fatalf("3k selected #%d:\n%s", m.selected().Number, plain(m))
	}
	press(t, m, "4", "esc", "j", "9", "9", "j")
	if m.detail || m.selected().Number != 1 {
		t.Fatalf("esc must cancel a count and large counts clamp, got #%d:\n%s", m.selected().Number, plain(m))
	}
	press(t, m, "1", "g", "enter")
	if !m.detail || m.selected().Number != 30 {
		t.Fatalf("1g then enter opened #%d", m.selected().Number)
	}

	// A resize moves the viewport; the next motion must not scroll it again.
	press(t, m, "esc")
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 40})
	press(t, m, "2", "0", "G")
	m.Update(tea.WindowSizeMsg{Width: 60, Height: 12})
	press(t, m, "k")
	if start := m.listStart(); start != 12 || m.selected().Number != 12 {
		t.Fatalf("viewport moved to %d after resize, selected #%d:\n%s", start, m.selected().Number, plain(m))
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes})
}

func TestIssueThreadScrollsByCount(t *testing.T) {
	m, s := loadedIssues(t)
	s.threads[17][0].Body = strings.Repeat("content\n", 40) + "last line"
	m.Update(tea.WindowSizeMsg{Width: 40, Height: 12})
	press(t, m, "j", "enter", "1", "0", "j")
	if m.scroll != 10 {
		t.Fatalf("10j scrolled to %d", m.scroll)
	}
	press(t, m, "3", "k", "2", "0", "G")
	if m.scroll != 19 {
		t.Fatalf("20G scrolled to %d", m.scroll)
	}
}

func TestIssuesIgnoreLateThreadAndClampScrollOnResize(t *testing.T) {
	m, s := loadedIssues(t)
	s.threads[22] = []pullrequest.IssueComment{{Body: "stale"}}
	_, read := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	late := read()
	s.threads[17][0].Body = strings.Repeat("content\n", 40) + "last line"
	press(t, m, "esc", "j", "enter", "G")
	m.Update(late)
	m.Update(tea.WindowSizeMsg{Width: 31, Height: 12})
	if !strings.Contains(plain(m), "last line") || strings.Contains(plain(m), "stale") {
		t.Fatalf("wrong thread or scroll:\n%s", plain(m))
	}
	for _, line := range strings.Split(m.View(), "\n") {
		if ansi.StringWidth(line) > 31 {
			t.Fatalf("overflow: %q", line)
		}
	}
	s.issues = nil
	press(t, m, "esc", "r", "enter", "c")
	if !strings.Contains(plain(m), "No open issues") || m.editor.Focused() {
		t.Fatalf("empty state:\n%s", plain(m))
	}
}
