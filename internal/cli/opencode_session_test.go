package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/moutansos/op/internal/agents"
)

// openCodeFixture fakes tmux, git, and the OpenCode API for a checkout popup
// opened over an OpenCode pane.
type openCodeFixture struct {
	t          *testing.T
	paneTitle  string
	paneArgs   []string
	repos      map[string]string // checkout -> git common directory
	sessions   []openCodeSession
	messages   map[string][][]map[string]any // session ID -> pages, newest first
	failPage   int                           // message page that fails, from 1
	apiCalls   []string
	unexpected []string
}

func newOpenCodeFixture(t *testing.T, title string) *openCodeFixture {
	return &openCodeFixture{
		t:         t,
		paneTitle: title,
		repos: map[string]string{
			"/repos/op":           "/repos/op/.git",
			"/worktrees/op-fix":   "/repos/op/.git",
			"/repos/other":        "/repos/other/.git",
			"/worktrees/other-wt": "/repos/other/.git",
		},
	}
}

func session(id, title, directory string, updated float64) openCodeSession {
	var s openCodeSession
	s.ID, s.Title, s.Location.Directory, s.Time.Updated = id, title, directory, updated
	return s
}

func (f *openCodeFixture) run(_ context.Context, name string, args []string, stdout, _ io.Writer) error {
	switch name {
	case "tmux":
		if len(args) < 4 || args[0] != "display-message" || args[3] != "%35" {
			f.unexpected = append(f.unexpected, name+" "+strings.Join(args, " "))
			return errors.New("unexpected tmux call")
		}
		fmt.Fprintf(stdout, "opencode2\t4242\t/repos/op\t%s\n", f.paneTitle)
		return nil
	case "git":
		directory := args[1]
		common, ok := f.repos[directory]
		if !ok {
			return errors.New("not a git repository")
		}
		if args[len(args)-1] == "--git-common-dir" {
			fmt.Fprintln(stdout, common)
		} else {
			fmt.Fprintln(stdout, "true")
		}
		return nil
	case "opencode2":
		path := args[2]
		f.apiCalls = append(f.apiCalls, path)
		if id, query, found := strings.Cut(strings.TrimPrefix(path, "/api/session/"), "/message?"); found {
			return f.writeMessages(id, query, stdout)
		}
		if id, found := strings.CutPrefix(path, "/api/session/"); found {
			for _, s := range f.sessions {
				if s.ID == id {
					return json.NewEncoder(stdout).Encode(map[string]any{"data": s})
				}
			}
			return errors.New("session not found")
		}
		parsed, err := url.Parse(path)
		if err != nil || parsed.Path != "/api/session" {
			f.unexpected = append(f.unexpected, path)
			return errors.New("unexpected api call")
		}
		search := strings.ToLower(parsed.Query().Get("search"))
		matches := []openCodeSession{}
		for _, s := range f.sessions {
			if strings.Contains(strings.ToLower(s.Title), search) {
				matches = append(matches, s)
			}
		}
		return json.NewEncoder(stdout).Encode(map[string]any{"data": matches})
	}
	f.unexpected = append(f.unexpected, name)
	return errors.New("unexpected command")
}

// writeMessages serves a page of messages. Like OpenCode, it rejects an order
// next to a cursor and returns a next cursor for every page with messages.
func (f *openCodeFixture) writeMessages(id, query string, stdout io.Writer) error {
	values, err := url.ParseQuery(query)
	if err != nil {
		return err
	}
	page := 0
	if cursor := values.Get("cursor"); cursor != "" {
		if values.Has("order") {
			return errors.New("order next to a cursor")
		}
		if page, err = strconv.Atoi(cursor); err != nil {
			return err
		}
	} else if values.Get("order") != "desc" {
		return errors.New("messages must be read newest first")
	}
	if page+1 == f.failPage {
		return errors.New("messages unavailable")
	}
	if page >= len(f.messages[id]) {
		return json.NewEncoder(stdout).Encode(map[string]any{"data": []any{}, "cursor": map[string]any{"next": nil}})
	}
	return json.NewEncoder(stdout).Encode(map[string]any{
		"data": f.messages[id][page], "cursor": map[string]any{"next": strconv.Itoa(page + 1)},
	})
}

func (f *openCodeFixture) open(t *testing.T, command string) *testRuntime {
	t.Helper()
	runtime := newTestRuntime()
	runtime.lookup["TMUX_PANE"] = "%35"
	runtime.lookup["OP_PANE_PATH"] = "/repos/op"
	runtime.lookup["OP_PROJECT_PATH"] = "/repos/op"
	options := runtime.options()
	options.RunCommand = f.run
	options.ForegroundProcess = func(pid int32) agents.Foreground {
		if pid != 4242 {
			t.Fatalf("foreground pid = %d", pid)
		}
		return agents.Foreground{PID: 4300, Command: "opencode2", Args: append([]string{"opencode2"}, f.paneArgs...), Valid: true}
	}
	if code := Run(context.Background(), []string{command}, options); code != 0 {
		t.Fatalf("exit code = %d, stderr = %q", code, runtime.stderr.String())
	}
	if len(f.unexpected) > 0 {
		t.Fatalf("unexpected calls: %q", f.unexpected)
	}
	return runtime
}

func TestPullRequestsUseMovedOpenCodeSessionDirectory(t *testing.T) {
	fixture := newOpenCodeFixture(t, "OC | Fix the merge flow")
	fixture.sessions = []openCodeSession{
		session("ses_old", "Fix the merge flow", "/repos/op", 10),
		session("ses_moved", "Fix the merge flow", "/worktrees/op-fix", 20),
		session("ses_elsewhere", "Fix the merge flow", "/repos/other", 30),
	}
	runtime := fixture.open(t, "pr")
	if runtime.prDirectory != "/worktrees/op-fix" {
		t.Fatalf("directory = %q, want the moved session's worktree", runtime.prDirectory)
	}
}

func TestPullRequestsMatchTruncatedOpenCodeTitle(t *testing.T) {
	long := "OpenCode session working directory PR support"
	fixture := newOpenCodeFixture(t, "OC | OpenCode session working directory PR…")
	fixture.sessions = []openCodeSession{
		session("ses_long", long, "/worktrees/op-fix", 5),
		// A truncated title cannot tell sessions sharing its first 37 runes
		// apart, so the most recently updated one wins.
		session("ses_other", "OpenCode session working directory PR viewer polish", "/repos/op", 9),
	}
	runtime := fixture.open(t, "pr")
	if runtime.prDirectory != "/repos/op" {
		t.Fatalf("directory = %q, want the most recent matching session", runtime.prDirectory)
	}
	fixture.sessions = fixture.sessions[:1]
	if runtime := fixture.open(t, "pr"); runtime.prDirectory != "/worktrees/op-fix" {
		t.Fatalf("directory = %q", runtime.prDirectory)
	}
}

func TestPullRequestsPreferOpenCodeSessionFlag(t *testing.T) {
	fixture := newOpenCodeFixture(t, "OC | Shared title")
	fixture.paneArgs = []string{"--session", "ses_flagged", "/repos/op"}
	fixture.sessions = []openCodeSession{
		session("ses_flagged", "Shared title", "/worktrees/op-fix", 1),
		session("ses_newer", "Shared title", "/repos/op", 99),
	}
	runtime := fixture.open(t, "pr")
	if runtime.prDirectory != "/worktrees/op-fix" {
		t.Fatalf("directory = %q, want the --session session", runtime.prDirectory)
	}
	if len(fixture.apiCalls) != 2 || fixture.apiCalls[0] != "/api/session/ses_flagged" || !strings.HasPrefix(fixture.apiCalls[1], "/api/session/ses_flagged/message?") {
		t.Fatalf("api calls = %q, want only the session and its messages", fixture.apiCalls)
	}
}

func TestPullRequestsIgnoreStaleOpenCodeSessionFlag(t *testing.T) {
	// The TUI switched sessions after it was started with --session.
	fixture := newOpenCodeFixture(t, "OC | Current work")
	fixture.paneArgs = []string{"-s", "ses_started"}
	fixture.sessions = []openCodeSession{
		session("ses_started", "First task", "/repos/op", 1),
		session("ses_current", "Current work", "/worktrees/op-fix", 2),
	}
	if runtime := fixture.open(t, "pr"); runtime.prDirectory != "/worktrees/op-fix" {
		t.Fatalf("directory = %q", runtime.prDirectory)
	}
}

func TestPullRequestsFallBackToPaneWithoutOpenCodeSession(t *testing.T) {
	for name, tc := range map[string]struct {
		title    string
		sessions []openCodeSession
	}{
		"no session open":          {title: "OpenCode"},
		"no matching session":      {title: "OC | Unknown", sessions: []openCodeSession{session("ses_a", "Other", "/worktrees/op-fix", 1)}},
		"session in another repo":  {title: "OC | Task", sessions: []openCodeSession{session("ses_a", "Task", "/worktrees/other-wt", 1)}},
		"session checkout is gone": {title: "OC | Task", sessions: []openCodeSession{session("ses_a", "Task", "/worktrees/removed", 1)}},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newOpenCodeFixture(t, tc.title)
			fixture.sessions = tc.sessions
			if runtime := fixture.open(t, "pr"); runtime.prDirectory != "/repos/op" {
				t.Fatalf("directory = %q, want the pane checkout", runtime.prDirectory)
			}
		})
	}
}

func TestIssuesUseOpenCodeSessionDirectory(t *testing.T) {
	fixture := newOpenCodeFixture(t, "OC | Task")
	fixture.sessions = []openCodeSession{session("ses_a", "Task", "/worktrees/op-fix", 1)}
	if runtime := fixture.open(t, issuesID); runtime.issueDirectory != "/worktrees/op-fix" {
		t.Fatalf("issues directory = %q", runtime.issueDirectory)
	}
}

func TestOpenCodeTitleMatches(t *testing.T) {
	long := strings.Repeat("é", 41)
	for _, tc := range []struct {
		pane, session string
		want          bool
	}{
		{"OC | Short", "Short", true},
		{"OC | Short", "Shorter", false},
		{"OC | " + strings.Repeat("é", 37) + "…", long, true},
		{"OC | " + strings.Repeat("é", 37) + "…", strings.Repeat("é", 40), false},
		{"OC | " + strings.Repeat("é", 40), strings.Repeat("é", 40), true},
		{"OpenCode", "Anything", true},
	} {
		if got := openCodeTitleMatches(tc.pane, tc.session); got != tc.want {
			t.Errorf("openCodeTitleMatches(%q, %q) = %v, want %v", tc.pane, tc.session, got, tc.want)
		}
	}
}

func TestOpenCodeSessionFlag(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"opencode", "--session", "ses_abc", "/repo"}, "ses_abc"},
		{[]string{"opencode", "-s", "ses_abc"}, "ses_abc"},
		{[]string{"opencode", "--session=ses_abc"}, "ses_abc"},
		{[]string{"opencode", "--session", "not-a-session"}, ""},
		{[]string{"opencode", "--session"}, ""},
		{[]string{"opencode", "."}, ""},
	} {
		if got := openCodeSessionFlag(tc.args); got != tc.want {
			t.Errorf("openCodeSessionFlag(%q) = %q, want %q", tc.args, got, tc.want)
		}
	}
}
