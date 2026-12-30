package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

const pullURL = "https://github.com/moutansos/op/pull/"

func shellMessage(command, output string) map[string]any {
	return map[string]any{"type": "assistant", "content": []any{map[string]any{
		"type": "tool", "name": "shell",
		"state": map[string]any{
			"status":  "completed",
			"input":   map[string]any{"command": command},
			"content": []any{map[string]any{"type": "text", "text": output}},
		},
	}}}
}

func textMessage(kind, text string) map[string]any {
	if kind == "assistant" {
		return map[string]any{"type": kind, "content": []any{map[string]any{"type": "text", "text": text}}}
	}
	return map[string]any{"type": kind, "text": text}
}

func TestPullRequestsPreferFocusedOpenCodeTab(t *testing.T) {
	// Both tabs share the checkout, so only their messages differ.
	fixture := newOpenCodeFixture(t, "OC | Issue #1")
	fixture.sessions = []openCodeSession{
		session("ses_first", "Issue #1", "/repos/op", 1),
		session("ses_second", "Issue #2", "/repos/op", 2),
	}
	fixture.messages = map[string][][]map[string]any{
		"ses_first":  {{shellMessage("gh pr create --fill", pullURL+"11\n")}},
		"ses_second": {{shellMessage("gh pr create --fill", pullURL+"12\n")}},
	}
	for title, want := range map[string]string{"OC | Issue #1": pullURL + "11", "OC | Issue #2": pullURL + "12"} {
		fixture.paneTitle = title
		runtime := fixture.open(t, "pr")
		if runtime.prDirectory != "/repos/op" || !slices.Equal(runtime.prPreferred, []string{want}) {
			t.Errorf("%s: directory = %q, preferred = %q, want %q", title, runtime.prDirectory, runtime.prPreferred, want)
		}
	}
}

func TestPullRequestsReadOlderOpenCodeMessages(t *testing.T) {
	fixture := newOpenCodeFixture(t, "OC | Task")
	fixture.sessions = []openCodeSession{session("ses_a", "Task", "/repos/op", 1)}
	fixture.messages = map[string][][]map[string]any{"ses_a": {
		{textMessage("assistant", "Related: "+pullURL+"5")},
		{shellMessage("gh pr create --fill", pullURL+"7")},
		{shellMessage("gh pr create --fill", pullURL+"6")},
	}}
	runtime := fixture.open(t, "pr")
	if want := []string{pullURL + "7", pullURL + "5"}; !slices.Equal(runtime.prPreferred, want) {
		t.Fatalf("preferred = %q, want %q", runtime.prPreferred, want)
	}
}

func TestPullRequestsWithoutOpenCodeMessagesKeepSessionDirectory(t *testing.T) {
	fixture := newOpenCodeFixture(t, "OC | Task")
	fixture.sessions = []openCodeSession{session("ses_a", "Task", "/worktrees/op-fix", 1)}
	runtime := fixture.open(t, "pr")
	if runtime.prDirectory != "/worktrees/op-fix" || len(runtime.prPreferred) != 0 {
		t.Fatalf("directory = %q, preferred = %q", runtime.prDirectory, runtime.prPreferred)
	}
}

func TestIssuesDoNotReadOpenCodeMessages(t *testing.T) {
	fixture := newOpenCodeFixture(t, "OC | Task")
	fixture.sessions = []openCodeSession{session("ses_a", "Task", "/repos/op", 1)}
	fixture.open(t, issuesID)
	for _, call := range fixture.apiCalls {
		if strings.Contains(call, "/message") {
			t.Fatalf("issues popup read messages: %q", call)
		}
	}
}

func TestOpenCodeMessagePullRequests(t *testing.T) {
	for name, tc := range map[string]struct {
		message            map[string]any
		created, mentioned []string
	}{
		"gh":          {message: shellMessage("git push && gh pr create --fill", pullURL+"3\n"), created: []string{pullURL + "3"}},
		"line breaks": {message: shellMessage("git push\ngh pr create --fill", pullURL+"3\n"), created: []string{pullURL + "3"}},
		"tea prints the description first": {
			message: shellMessage("tea pulls create --title x", "Follows https://git.example/o/r/pulls/1\n\nhttps://git.example/o/r/pulls/2\n"),
			created: []string{"https://git.example/o/r/pulls/2"},
		},
		"help":          {message: shellMessage("tea pulls create --help", "Create a pull-request")},
		"viewed":        {message: shellMessage("gh pr view 3", "url: "+pullURL+"3"), mentioned: []string{pullURL + "3"}},
		"listing":       {message: shellMessage("gh pr list --json url", pullURL+"3 "+pullURL+"4")},
		"push hint":     {message: shellMessage("git push", "visit "+pullURL+"new/branch")},
		"user":          {message: textMessage("user", "Review "+pullURL+"3/files."), mentioned: []string{pullURL + "3"}},
		"subagent":      {message: textMessage("synthetic", "Opened "+pullURL+"3."), mentioned: []string{pullURL + "3"}},
		"markdown link": {message: textMessage("assistant", "[#3]("+pullURL+"3) is up: "+pullURL+"3"), mentioned: []string{pullURL + "3"}},
		"azure": {
			message:   textMessage("assistant", "https://dev.azure.com/acme/My%20Project/_git/web/pullrequest/9"),
			mentioned: []string{"https://dev.azure.com/acme/My%20Project/_git/web/pullrequest/9"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			encoded, err := json.Marshal(tc.message)
			if err != nil {
				t.Fatal(err)
			}
			var message openCodeMessage
			if err := json.Unmarshal(encoded, &message); err != nil {
				t.Fatal(err)
			}
			created, mentioned := message.pullRequests()
			if !slices.Equal(created, tc.created) || !slices.Equal(mentioned, tc.mentioned) {
				t.Fatalf("created = %q, mentioned = %q; want %q, %q", created, mentioned, tc.created, tc.mentioned)
			}
		})
	}
}
