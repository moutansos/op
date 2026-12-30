package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

const pullURL = "https://github.com/moutansos/op/pull/"

func toolMessage(name string, input map[string]any, output string) map[string]any {
	return map[string]any{"type": "assistant", "content": []any{map[string]any{
		"type": "tool", "name": name,
		"state": map[string]any{
			"status":  "completed",
			"input":   input,
			"content": []any{map[string]any{"type": "text", "text": output}},
		},
	}}}
}

func shellMessage(command, output string) map[string]any {
	return toolMessage("shell", map[string]any{"command": command}, output)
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
		if runtime.prDirectory != "/repos/op" || !slices.Equal(runtime.prSession.Created, []string{want}) {
			t.Errorf("%s: directory = %q, session = %q, want %q", title, runtime.prDirectory, runtime.prSession, want)
		}
	}
}

func TestPullRequestsIgnoreOpenCodeTabsWithoutOwnTitle(t *testing.T) {
	messages := map[string][][]map[string]any{
		"ses_first":  {{shellMessage("gh pr create --fill", pullURL+"11")}},
		"ses_second": {{shellMessage("gh pr create --fill", pullURL+"12")}},
	}
	t.Run("new tab next to the --session one", func(t *testing.T) {
		fixture := newOpenCodeFixture(t, "OpenCode")
		fixture.paneArgs = []string{"--session", "ses_first"}
		fixture.sessions = []openCodeSession{session("ses_first", "Issue #1", "/worktrees/op-fix", 1)}
		fixture.messages = messages
		runtime := fixture.open(t, "pr")
		if runtime.prDirectory != "/worktrees/op-fix" || len(runtime.prSession.Created) != 0 {
			t.Fatalf("directory = %q, session = %q", runtime.prDirectory, runtime.prSession)
		}
	})
	t.Run("shared title", func(t *testing.T) {
		fixture := newOpenCodeFixture(t, "OC | Task")
		fixture.sessions = []openCodeSession{session("ses_first", "Task", "/repos/op", 1), session("ses_second", "Task", "/repos/op", 2)}
		fixture.messages = messages
		if runtime := fixture.open(t, "pr"); len(runtime.prSession.Created) != 0 {
			t.Fatalf("session = %q, want none for an ambiguous title", runtime.prSession)
		}
	})
}

func TestPullRequestsReadOpenCodeMessagePages(t *testing.T) {
	related := []map[string]any{textMessage("assistant", "Related: "+pullURL+"5")}
	created := []map[string]any{shellMessage("gh pr create --fill", pullURL+"7")}
	filler := make([][]map[string]any, openCodeMessagePages)
	for index := range filler {
		filler[index] = []map[string]any{textMessage("user", "go on")}
	}
	for name, tc := range map[string]struct {
		pages              [][]map[string]any
		failPage           int
		created, mentioned []string
	}{
		"created on older pages": {
			pages:   [][]map[string]any{related, created, {shellMessage("gh pr create", pullURL+"6")}},
			created: []string{pullURL + "7", pullURL + "6"}, mentioned: []string{pullURL + "5"},
		},
		"created elsewhere since": {
			pages:   [][]map[string]any{{shellMessage("gh pr create", "https://github.com/other/repo/pull/2")}, created},
			created: []string{"https://github.com/other/repo/pull/2", pullURL + "7"},
		},
		"page after a created one fails": {pages: [][]map[string]any{append(slices.Clone(related), created...), related}, failPage: 2, created: []string{pullURL + "7"}},
		"only mentioned":                 {pages: [][]map[string]any{related}, mentioned: []string{pullURL + "5"}},
		"first page fails":               {pages: [][]map[string]any{created}, failPage: 1},
		"older page fails":               {pages: [][]map[string]any{related, created}, failPage: 2},
		"older pages not reached":        {pages: append([][]map[string]any{related}, append(filler, created)...)},
		"no messages":                    {},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := newOpenCodeFixture(t, "OC | Task")
			fixture.sessions = []openCodeSession{session("ses_a", "Task", "/worktrees/op-fix", 1)}
			fixture.messages = map[string][][]map[string]any{"ses_a": tc.pages}
			fixture.failPage = tc.failPage
			runtime := fixture.open(t, "pr")
			if runtime.prDirectory != "/worktrees/op-fix" {
				t.Errorf("directory = %q", runtime.prDirectory)
			}
			if got := runtime.prSession; !slices.Equal(got.Created, tc.created) || !slices.Equal(got.Mentioned, tc.mentioned) {
				t.Errorf("session = %q, want created %q, mentioned %q", got, tc.created, tc.mentioned)
			}
		})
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
	three := []string{pullURL + "3"}
	for name, tc := range map[string]struct {
		message            map[string]any
		created, mentioned []string
	}{
		"gh":                   {message: shellMessage("git push && gh pr create --fill", pullURL+"3\n"), created: three},
		"line breaks":          {message: shellMessage("git push\ngh pr create --fill", pullURL+"3\n"), created: three},
		"substitution":         {message: shellMessage(`url=$(gh pr create --fill); echo "PR: $url"`, "PR: "+pullURL+"3\n"), mentioned: three},
		"printed substitution": {message: shellMessage(`url=$(gh pr create --fill); echo "$url"`, pullURL+"3\n"), created: three},
		"environment":          {message: shellMessage("GH_PAGER= gh pr create --fill", pullURL+"3\n"), created: three},
		"--help quoted":        {message: shellMessage(`gh pr create --title "Document --help"`, pullURL+"3\n"), created: three},
		"acp command":          {message: toolMessage("acp_run_command", map[string]any{"CommandLine": "gh pr create --fill"}, `{"output":"Creating pull request\r\n`+pullURL+`3\r\n"}`), created: three},
		"forge tool": {
			message: toolMessage("github_create_pull_request", map[string]any{"title": "x"}, `{"url":"https://api.github.com/repos/moutansos/op/pulls/3","html_url":"`+pullURL+`3"}`),
			created: three,
		},
		"command wrappers": {message: shellMessage("if ! GH_TOKEN=$(gh auth token) timeout 60 gh -R moutansos/op pr create --fill; then exit 1; fi", pullURL+"3\n"), created: three},
		"forge tool description links another": {
			message: toolMessage("create_pull_request", map[string]any{"title": "x"}, `{"body":"Follows `+pullURL+`1","html_url": "`+pullURL+`3"}`),
			created: three,
		},
		"forge review in a script": {message: toolMessage("execute", map[string]any{"code": "await tools.github.create_pull_request_review({})"}, `{"html_url":"`+pullURL+`3"}`), mentioned: three},
		"forge tool in a script":   {message: toolMessage("execute", map[string]any{"code": "await tools.gitea.create_pull_request({})"}, `{"html_url":"`+pullURL+`3"}`), created: three},
		"tea prints the description first": {
			message: shellMessage("tea pulls create --title x", "Follows https://git.example/o/r/pulls/1\n\nhttps://git.example/o/r/pulls/2\n"),
			created: []string{"https://git.example/o/r/pulls/2"},
		},
		"two repositories": {
			message: shellMessage("gh pr create --fill; cd ../other; gh pr create --fill", pullURL+"3\nhttps://github.com/moutansos/other/pull/8\n"),
			created: []string{"https://github.com/moutansos/other/pull/8", pullURL + "3"},
		},
		"created then listed": {message: shellMessage("gh pr create --fill && gh pr list --json url", pullURL+"3\n"+`[{"url":"`+pullURL+`3"},{"url":"`+pullURL+`1"}]`), created: three},
		"help":                {message: shellMessage("gh pr list --json url; gh pr create --help", pullURL+"3 "+pullURL+"4")},
		"search":              {message: shellMessage(`rg "gh pr create" docs`, "docs/a.md: "+pullURL+"3")},
		"search alternatives": {message: shellMessage(`jq 'test("(gh pr create|tea pulls create)")' log`, pullURL+"3\n")},
		"file":                {message: toolMessage("read", map[string]any{"path": "README.md"}, "Superseded by "+pullURL+"3")},
		"viewed":              {message: shellMessage("gh pr view 3", "url: "+pullURL+"3"), mentioned: three},
		"listing":             {message: shellMessage("gh pr list --json url", pullURL+"3 "+pullURL+"4")},
		"new branch pushed":   {message: shellMessage("git push", "visit "+pullURL+"new/branch")},
		"push names the pull": {message: shellMessage("git -C /repos/op push", "remote: "+pullURL+"3"), mentioned: three},
		"user":                {message: textMessage("user", "Review "+pullURL+"3/files."), mentioned: three},
		"subagent":            {message: textMessage("synthetic", "Opened "+pullURL+"3."), mentioned: three},
		"markdown link":       {message: textMessage("assistant", "[#3]("+pullURL+"3) is up: "+pullURL+"3"), mentioned: three},
		"unexpected input":    {message: toolMessage("shell", map[string]any{"command": []string{"gh", "pr"}}, pullURL+"3")},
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
