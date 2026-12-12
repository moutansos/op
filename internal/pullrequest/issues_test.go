package pullrequest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/moutansos/op/internal/domain"
)

func TestGitHubIssuesUseResolvedRepoAndPaginatedThread(t *testing.T) {
	ctx := context.Background()
	responses := gitWorkspace("git@github.com:moutansos/op.git", dirtySuffix)
	responses["gh issue list --repo github.com/moutansos/op --state open --limit 100 --json number,title,author,body"] = response{output: `[
		{"number":17,"title":"Issues\nView","body":"Hello\r\nworld","author":{"login":"ben"}}]`}
	responses["gh api --hostname github.com --paginate repos/moutansos/op/issues/17/comments?per_page=100"] = response{output: `
		[{"user":{"login":"A\tB"},"body":"first\u001b\u202e","created_at":"2026-12-02T12:30:00Z"}]
		[{"user":{"login":"C"},"body":"second"}]`}
	responses["gh issue comment 17 --repo github.com/moutansos/op --body-file -"] = response{}
	runner := &fakeRunner{responses: responses}
	client := NewWithRunner("/repos/op/src", runner, allowAll)
	s, err := client.LoadIssues(ctx)
	if err != nil || len(s.Issues) != 1 || s.Issues[0] != (Issue{Number: 17, Title: "Issues View", Author: "ben", Body: "Hello\nworld"}) {
		t.Fatalf("issues = %+v, err = %v", s, err)
	}
	comments, err := client.IssueComments(ctx, s.Workspace, 17)
	if err != nil || len(comments) != 2 || comments[0].Author != "A B" || comments[0].Body != "first" || comments[0].CreatedAt.IsZero() || comments[1].Body != "second" {
		t.Fatalf("comments = %+v, err = %v", comments, err)
	}
	const body = "--help\n`$HOME` and 'quotes'"
	if err := client.AddIssueComment(ctx, s.Workspace, 17, body); err != nil || runner.stdin != body {
		t.Fatalf("post: %v, stdin = %q", err, runner.stdin)
	}
}

func TestGiteaIssuesExcludePullsAndReadShortPages(t *testing.T) {
	ctx := context.Background()
	const list = "GET /api/v1/repos/mSyke/agents/issues?state=open&type=issues&limit=50&page="
	const comments = "GET /api/v1/repos/mSyke/agents/issues/9/comments?limit=50&page="
	const post = "POST /api/v1/repos/mSyke/agents/issues/9/comments"
	pulls := `[` + strings.Repeat(`{"pull_request":{}},`, 49) + `{"pull_request":{}}]`
	server := newFakeGitea(t, map[string]route{
		list + "1":     {body: pulls},
		list + "2":     {body: pulls},
		list + "3":     {body: `[{"number":11,"pull_request":{}},{"number":9,"title":"Bug","user":{"login":"Dee"},"body":"Details"}]`},
		list + "4":     {body: `[]`},
		comments + "1": {body: `[{"id":11,"body":"first"}]`},
		comments + "2": {body: `[{"id":12,"body":"second","user":{"login":"Lee"}}]`},
		comments + "3": {body: `[]`},
		post:           {status: 201},
	})
	client := server.client(&fakeRunner{responses: gitWorkspace("git@code.msyke.dev:mSyke/agents.git", cleanMain)})
	s, err := client.LoadIssues(ctx)
	if err != nil || len(s.Issues) != 1 || s.Issues[0] != (Issue{Number: 9, Title: "Bug", Author: "Dee", Body: "Details"}) {
		t.Fatalf("issues = %+v, err = %v", s, err)
	}
	thread, err := client.IssueComments(ctx, s.Workspace, 9)
	if err != nil || len(thread) != 2 || thread[0].Body != "first" || thread[1].Author != "Lee" {
		t.Fatalf("comments = %+v, err = %v", thread, err)
	}
	const body = "Try this:\n\"hello\""
	if err := client.AddIssueComment(ctx, s.Workspace, 9, body); err != nil {
		t.Fatal(err)
	}
	var sent map[string]string
	if err := json.Unmarshal([]byte(server.bodies[post]), &sent); err != nil || sent["body"] != body {
		t.Fatalf("post body = %q, err = %v", server.bodies[post], err)
	}
}

func TestIssueCommentValidationAndUnsupportedForge(t *testing.T) {
	runner := &fakeRunner{}
	client := NewWithRunner("/repos/op", runner, allowAll)
	ctx := context.Background()
	for _, err := range []error{
		client.AddIssueComment(ctx, githubWorkspace, 0, "body"),
		client.AddIssueComment(ctx, githubWorkspace, 1, " \n"),
	} {
		if !domain.IsCode(err, domain.ErrorCodeInvalidArgument) {
			t.Fatalf("validation error = %v", err)
		}
	}
	if _, err := client.IssueComments(ctx, azureWorkspace, 1); err == nil || !strings.Contains(err.Error(), "project-level") || len(runner.calls) != 0 {
		t.Fatalf("error = %v, calls = %v", err, runner.calls)
	}
}
