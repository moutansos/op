package pullrequest

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/moutansos/op/internal/domain"
)

const IssueListLimit = 100

type Issue struct {
	Number int
	Title  string
	Author string
	Body   string
}

type IssueComment struct {
	ID        int64
	Author    string
	Body      string
	CreatedAt time.Time
}

type IssueSnapshot struct {
	Workspace Workspace
	Issues    []Issue
}

// GitHub and Gitea use the same REST fields for creating and returning issues.
type issueDraft struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type restIssue struct {
	Number      int
	Title, Body string
	User        struct{ Login string }
	PullRequest *struct{} `json:"pull_request"`
}

func (i restIssue) issue() Issue {
	return Issue{Number: i.Number, Title: cleanLine(i.Title), Author: cleanLine(i.User.Login), Body: clean(i.Body)}
}

// Repository issues are optional: Azure Boards belongs to a project, not a repo.
type issueForge interface {
	forge
	issues(context.Context, Workspace) ([]Issue, error)
	createIssue(context.Context, Workspace, issueDraft) ([]byte, error)
	closeIssue(context.Context, Workspace, int) error
	comments(context.Context, Workspace, int) ([]IssueComment, error)
	comment(context.Context, Workspace, int, string) error
}

// LoadIssues lists up to 100 open issues, excluding pull requests.
func (c *Client) LoadIssues(ctx context.Context) (IssueSnapshot, error) {
	w, err := c.Workspace(ctx)
	if err != nil {
		return IssueSnapshot{}, err
	}
	f, err := c.issueForge(w)
	if err != nil {
		return IssueSnapshot{}, err
	}
	issues, err := f.issues(ctx, w)
	return IssueSnapshot{Workspace: w, Issues: issues}, err
}

// CreateIssue uses the workspace the user was browsing, even if the checkout
// has switched branches since the list was loaded.
func (c *Client) CreateIssue(ctx context.Context, w Workspace, title, body string) (Issue, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return Issue{}, domain.FieldError(domain.ErrorCodeInvalidArgument, "issues.create", "title", "an issue title is required")
	}
	f, err := c.issueForge(w)
	if err != nil {
		return Issue{}, err
	}
	data, err := f.createIssue(ctx, w, issueDraft{Title: title, Body: body})
	if err != nil {
		return Issue{}, err
	}
	var created restIssue
	if err := json.Unmarshal(data, &created); err != nil || created.Number <= 0 {
		return Issue{}, domain.NewError(domain.ErrorCodeInternal, "issues.create", "Issue accepted but number unknown. Refresh the list before retrying.", err)
	}
	return created.issue(), nil
}

func (c *Client) CloseIssue(ctx context.Context, w Workspace, number int) error {
	if number <= 0 {
		return domain.FieldError(domain.ErrorCodeInvalidArgument, "issues.close", "number", "expected a positive issue number")
	}
	f, err := c.issueForge(w)
	if err != nil {
		return err
	}
	return f.closeIssue(ctx, w, number)
}

func (c *Client) IssueComments(ctx context.Context, w Workspace, number int) ([]IssueComment, error) {
	if number <= 0 {
		return nil, domain.FieldError(domain.ErrorCodeInvalidArgument, "issues.comments", "number", "expected a positive issue number")
	}
	f, err := c.issueForge(w)
	if err != nil {
		return nil, err
	}
	return f.comments(ctx, w, number)
}

func (c *Client) AddIssueComment(ctx context.Context, w Workspace, number int, body string) error {
	if number <= 0 || strings.TrimSpace(body) == "" {
		return domain.NewError(domain.ErrorCodeInvalidArgument, "issues.comment", "a positive issue number and a comment are required", nil)
	}
	f, err := c.issueForge(w)
	if err != nil {
		return err
	}
	return f.comment(ctx, w, number, body)
}

func (g githubForge) issues(ctx context.Context, w Workspace) ([]Issue, error) {
	data, err := g.gh(ctx, w, "issue", "list", "--repo", ghRepo(w), "--state", "open", "--limit", strconv.Itoa(IssueListLimit), "--json", "number,title,author,body")
	if err != nil {
		return nil, commandError(ctx, "issues.list", w.Repo, "list issues", err)
	}
	var raw []struct {
		Number      int
		Title, Body string
		Author      struct{ Login string }
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, domain.NewError(domain.ErrorCodeInternal, "issues.list", "decode gh issues", err)
	}
	issues := make([]Issue, 0, len(raw))
	for _, item := range raw {
		issues = append(issues, Issue{Number: item.Number, Title: cleanLine(item.Title), Author: cleanLine(item.Author.Login), Body: clean(item.Body)})
	}
	return issues, nil
}

func (g giteaForge) issues(ctx context.Context, w Workspace) ([]Issue, error) {
	var issues []Issue
	// Some servers return pull requests despite type=issues. A page of
	// only pulls neither exhausts the result nor counts toward the limit.
	for page := 1; page <= giteaMaxPages && len(issues) < IssueListLimit; page++ {
		path := g.repoPath(w, fmt.Sprintf("/issues?state=open&type=issues&limit=%d&page=%d", giteaPageSize, page))
		data, err := g.request(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, g.fail(ctx, "issues.list", w.Repo, "list issues", err)
		}
		var raw []restIssue
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, domain.NewError(domain.ErrorCodeInternal, "issues.list", "decode Gitea issues", err)
		}
		if len(raw) == 0 {
			break
		}
		for _, item := range raw {
			if item.PullRequest == nil && len(issues) < IssueListLimit {
				issues = append(issues, item.issue())
			}
		}
	}
	return issues, nil
}

func (g githubForge) createIssue(ctx context.Context, w Workspace, draft issueDraft) ([]byte, error) {
	// Use stdin for both fields so private issue text stays out of process arguments.
	payload, err := json.Marshal(draft)
	if err != nil {
		return nil, err
	}
	data, err := g.client.runner.Run(ctx, Command{
		Directory: w.Directory, Name: "gh", Stdin: string(payload),
		Args: []string{"api", "--hostname", w.Host, "--method", "POST", "--input", "-", "repos/" + w.Repo + "/issues"},
	})
	if err != nil {
		return nil, commandError(ctx, "issues.create", w.Repo, "create issue", err)
	}
	return data, nil
}

func (g giteaForge) createIssue(ctx context.Context, w Workspace, draft issueDraft) ([]byte, error) {
	data, err := g.request(ctx, http.MethodPost, g.repoPath(w, "/issues"), draft)
	if err != nil {
		return nil, g.fail(ctx, "issues.create", w.Repo, "create issue", err)
	}
	return data, nil
}

func (g githubForge) closeIssue(ctx context.Context, w Workspace, number int) error {
	if _, err := g.gh(ctx, w, "issue", "close", strconv.Itoa(number), "--repo", ghRepo(w)); err != nil {
		return commandError(ctx, "issues.close", w.Ref(number), "close issue", err)
	}
	return nil
}

func (g giteaForge) closeIssue(ctx context.Context, w Workspace, number int) error {
	path := g.repoPath(w, fmt.Sprintf("/issues/%d", number))
	data, err := g.request(ctx, http.MethodPatch, path, map[string]string{"state": "closed"})
	if err != nil {
		return g.fail(ctx, "issues.close", w.Ref(number), "close issue", err)
	}
	// A redirect can turn PATCH into GET and return a successful read of an
	// unchanged issue. Only remove it from the list after a confirmed close.
	var updated struct {
		Number int
		State  string
	}
	if err := json.Unmarshal(data, &updated); err != nil || updated.Number != number || updated.State != "closed" {
		return domain.ResourceError(domain.ErrorCodeInternal, "issues.close", w.Ref(number), "Gitea did not confirm the close; refresh the issue list", err)
	}
	return nil
}

// The two REST APIs use the same comment fields. gh api --paginate writes
// successive JSON arrays; Gitea returns one such array per request.
func decodeComments(data []byte) ([]IssueComment, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	var comments []IssueComment
	for {
		var raw []struct {
			ID        int64
			User      struct{ Login string }
			Body      string
			CreatedAt time.Time `json:"created_at"`
		}
		if err := dec.Decode(&raw); err != nil {
			return nil, domain.NewError(domain.ErrorCodeInternal, "issues.comments", "decode comments", err)
		}
		for _, item := range raw {
			comments = append(comments, IssueComment{ID: item.ID, Author: cleanLine(item.User.Login), Body: clean(item.Body), CreatedAt: item.CreatedAt})
		}
		if !dec.More() {
			return comments, nil
		}
	}
}

func (g githubForge) comments(ctx context.Context, w Workspace, number int) ([]IssueComment, error) {
	path := fmt.Sprintf("repos/%s/issues/%d/comments?per_page=100", w.Repo, number)
	data, err := g.gh(ctx, w, "api", "--hostname", w.Host, "--paginate", path)
	if err != nil {
		return nil, commandError(ctx, "issues.comments", w.Ref(number), "read comments", err)
	}
	return decodeComments(data)
}

func (g giteaForge) comments(ctx context.Context, w Workspace, number int) ([]IssueComment, error) {
	var comments []IssueComment
	for page := 1; ; page++ {
		path := g.repoPath(w, fmt.Sprintf("/issues/%d/comments?limit=%d&page=%d", number, giteaPageSize, page))
		data, err := g.request(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, g.fail(ctx, "issues.comments", w.Ref(number), "read comments", err)
		}
		batch, err := decodeComments(data)
		if err != nil || len(batch) == 0 {
			return comments, err
		}
		// Older servers may ignore pagination and repeat the first page.
		if len(comments) > 0 && batch[0].ID != 0 && batch[0].ID == comments[0].ID {
			return comments, nil
		}
		comments = append(comments, batch...)
	}
}

func (g githubForge) comment(ctx context.Context, w Workspace, number int, body string) error {
	// Keep private or multiline comment text out of the process arguments.
	_, err := g.client.runner.Run(ctx, Command{Directory: w.Directory, Name: "gh", Stdin: body,
		Args: []string{"issue", "comment", strconv.Itoa(number), "--repo", ghRepo(w), "--body-file", "-"}})
	if err != nil {
		return commandError(ctx, "issues.comment", w.Ref(number), "post comment", err)
	}
	return nil
}

func (g giteaForge) comment(ctx context.Context, w Workspace, number int, body string) error {
	path := g.repoPath(w, fmt.Sprintf("/issues/%d/comments", number))
	if _, err := g.request(ctx, http.MethodPost, path, map[string]string{"body": body}); err != nil {
		return g.fail(ctx, "issues.comment", w.Ref(number), "post comment", err)
	}
	return nil
}
