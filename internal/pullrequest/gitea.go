package pullrequest

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/moutansos/op/internal/domain"
)

// GiteaLogin is a Gitea instance's web URL and API token.
type GiteaLogin struct {
	URL   string
	Token string
}

// LoadTeaLogin finds the tea CLI login for host, so op uses the same Gitea
// credentials as tea without storing its own.
func LoadTeaLogin(host string) (GiteaLogin, error) {
	const op = "pullrequest.gitea_login"
	var candidates []string
	if root := os.Getenv("XDG_CONFIG_HOME"); root != "" {
		candidates = append(candidates, filepath.Join(root, "tea", "config.yml"))
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".config", "tea", "config.yml"), filepath.Join(home, ".tea", "tea.yml"))
	}
	for _, path := range candidates {
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		logins := parseTeaLogins(file)
		file.Close()
		for _, login := range logins {
			if !login.matches(host) {
				continue
			}
			if login.token == "" {
				return GiteaLogin{}, domain.ResourceError(domain.ErrorCodeUnauthorized, op, host, "the tea login for this host has no token; run tea login add again with a token", nil)
			}
			return GiteaLogin{URL: login.url, Token: login.token}, nil
		}
	}
	return GiteaLogin{}, domain.ResourceError(domain.ErrorCodeDependency, op, host, "no tea login for this host; run tea login add", nil)
}

type teaLogin struct {
	url, token, sshHost string
}

func (l teaLogin) matches(host string) bool {
	parsed, err := url.Parse(l.url)
	if err == nil && strings.EqualFold(parsed.Hostname(), host) {
		return true
	}
	return l.sshHost != "" && strings.EqualFold(l.sshHost, host)
}

// parseTeaLogins reads the logins list of tea's YAML config. It handles the
// flat mappings tea writes rather than general YAML.
func parseTeaLogins(reader io.Reader) []teaLogin {
	var logins []teaLogin
	inLogins := false
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		line := scanner.Text()
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if line == trimmed {
			inLogins = strings.HasPrefix(trimmed, "logins:")
			continue
		}
		if !inLogins {
			continue
		}
		if rest, found := strings.CutPrefix(trimmed, "- "); found {
			logins = append(logins, teaLogin{})
			trimmed = rest
		}
		if len(logins) == 0 {
			continue
		}
		key, value, found := strings.Cut(trimmed, ":")
		if !found {
			continue
		}
		value = unquoteYAML(strings.TrimSpace(value))
		current := &logins[len(logins)-1]
		switch strings.TrimSpace(key) {
		case "url":
			current.url = value
		case "token":
			current.token = value
		case "ssh_host":
			current.sshHost = value
		}
	}
	return logins
}

func unquoteYAML(value string) string {
	if len(value) >= 2 && (value[0] == '"' && value[len(value)-1] == '"' || value[0] == '\'' && value[len(value)-1] == '\'') {
		if value[0] == '"' {
			if unquoted, err := strconv.Unquote(value); err == nil {
				return unquoted
			}
		}
		return strings.ReplaceAll(value[1:len(value)-1], "''", "'")
	}
	return value
}

// giteaForge calls the Gitea REST API. Its Actions endpoints mirror GitHub's.
type giteaForge struct {
	client *Client
	login  GiteaLogin
}

// apiError is a non-2xx Gitea API response.
type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string {
	if e.message == "" {
		return fmt.Sprintf("HTTP %d", e.status)
	}
	return fmt.Sprintf("HTTP %d: %s", e.status, e.message)
}

func (g giteaForge) repoPath(workspace Workspace, rest string) string {
	segments := strings.Split(workspace.Repo, "/")
	for index := range segments {
		segments[index] = url.PathEscape(segments[index])
	}
	return "repos/" + strings.Join(segments, "/") + rest
}

func (g giteaForge) request(ctx context.Context, method, path string, body any) ([]byte, error) {
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(g.login.URL, "/")+"/api/v1/"+path, payload)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "token "+g.login.Token)
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := g.client.http.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if err != nil {
		return nil, err
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		var decoded struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &decoded)
		return nil, &apiError{status: response.StatusCode, message: clean(decoded.Message)}
	}
	return data, nil
}

func (g giteaForge) fail(ctx context.Context, op, resource, action string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return domain.ResourceError(domain.CodeOf(ctxErr), op, resource, action, ctxErr)
	}
	code := domain.ErrorCodeDependency
	var api *apiError
	if errors.As(err, &api) {
		switch api.status {
		case http.StatusUnauthorized, http.StatusForbidden:
			code = domain.ErrorCodeUnauthorized
		case http.StatusNotFound:
			code = domain.ErrorCodeNotFound
		case http.StatusConflict, http.StatusMethodNotAllowed:
			code = domain.ErrorCodeConflict
		default:
			code = domain.ErrorCodeInternal
		}
	}
	return domain.ResourceError(code, op, resource, action+": "+err.Error(), err)
}

type giteaRepo struct {
	FullName string `json:"full_name"`
}

type giteaPull struct {
	Number    int    `json:"number"`
	Title     string `json:"title"`
	Body      string `json:"body"`
	State     string `json:"state"`
	Draft     bool   `json:"draft"`
	Mergeable bool   `json:"mergeable"`
	Merged    bool   `json:"merged"`
	HTMLURL   string `json:"html_url"`
	User      struct {
		Login string `json:"login"`
	} `json:"user"`
	Head struct {
		Ref   string     `json:"ref"`
		Label string     `json:"label"`
		SHA   string     `json:"sha"`
		Repo  *giteaRepo `json:"repo"`
	} `json:"head"`
	Base struct {
		Ref  string     `json:"ref"`
		Repo *giteaRepo `json:"repo"`
	} `json:"base"`
	Additions    *int      `json:"additions"`
	Deletions    *int      `json:"deletions"`
	ChangedFiles *int      `json:"changed_files"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func (p giteaPull) pullRequest() PullRequest {
	cross := p.Head.Repo == nil || p.Base.Repo == nil || !strings.EqualFold(p.Head.Repo.FullName, p.Base.Repo.FullName)
	head := p.Head.Ref
	if strings.HasPrefix(head, "refs/") {
		// Gitea reports refs/pull/N/head once the branch is gone.
		head = p.Head.Label
		if _, branch, found := strings.Cut(head, ":"); found && cross {
			head = branch
		}
	}
	mergeable := "not mergeable"
	if p.Mergeable {
		mergeable = "mergeable"
	}
	pull := PullRequest{
		Number:          p.Number,
		Title:           clean(p.Title),
		State:           strings.ToLower(p.State),
		Author:          clean(p.User.Login),
		URL:             clean(p.HTMLURL),
		Body:            clean(p.Body),
		HeadBranch:      clean(head),
		BaseBranch:      clean(p.Base.Ref),
		HeadCommit:      p.Head.SHA,
		CrossRepository: cross,
		Draft:           p.Draft,
		Mergeable:       mergeable,
		UpdatedAt:       p.UpdatedAt,
	}
	if p.Additions != nil && p.Deletions != nil && p.ChangedFiles != nil {
		pull.Additions, pull.Deletions, pull.ChangedFiles = *p.Additions, *p.Deletions, *p.ChangedFiles
	}
	return pull
}

const giteaPageSize = 50

func (g giteaForge) list(ctx context.Context, workspace Workspace) ([]PullRequest, error) {
	var pulls []PullRequest
	for page := 1; page <= 2; page++ {
		path := g.repoPath(workspace, fmt.Sprintf("/pulls?state=open&limit=%d&page=%d", giteaPageSize, page))
		data, err := g.request(ctx, http.MethodGet, path, nil)
		if err != nil {
			return nil, g.fail(ctx, "pullrequest.list", workspace.Repo, "list pull requests", err)
		}
		var raw []giteaPull
		if err := json.Unmarshal(data, &raw); err != nil {
			return nil, domain.NewError(domain.ErrorCodeInternal, "pullrequest.list", "decode Gitea pull requests", err)
		}
		for _, item := range raw {
			pulls = append(pulls, item.pullRequest())
		}
		if len(raw) < giteaPageSize {
			break
		}
	}
	return pulls, nil
}

func (g giteaForge) merge(ctx context.Context, workspace Workspace, request MergeRequest) (bool, error) {
	number := strconv.Itoa(request.Number)
	body := map[string]any{"Do": string(request.Method)}
	if request.HeadCommit != "" {
		body["head_commit_id"] = request.HeadCommit
	}
	if _, err := g.request(ctx, http.MethodPost, g.repoPath(workspace, "/pulls/"+number+"/merge"), body); err != nil {
		return false, g.fail(ctx, "pullrequest.merge", "#"+number, "merge pull request", err)
	}
	data, err := g.request(ctx, http.MethodGet, g.repoPath(workspace, "/pulls/"+number), nil)
	if err != nil {
		return false, nil
	}
	var pull giteaPull
	return json.Unmarshal(data, &pull) == nil && pull.Merged, nil
}

type giteaStatus struct {
	Context     string `json:"context"`
	Status      string `json:"status"`
	TargetURL   string `json:"target_url"`
	Description string `json:"description"`
}

func (g giteaForge) checks(ctx context.Context, workspace Workspace, pull PullRequest) ([]Check, error) {
	if pull.HeadCommit == "" {
		return nil, nil
	}
	path := g.repoPath(workspace, "/commits/"+url.PathEscape(pull.HeadCommit)+"/status?limit=100")
	data, err := g.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, g.fail(ctx, "pullrequest.checks", "#"+strconv.Itoa(pull.Number), "list checks", err)
	}
	var combined struct {
		Statuses []giteaStatus `json:"statuses"`
	}
	if err := json.Unmarshal(data, &combined); err != nil {
		return nil, domain.NewError(domain.ErrorCodeInternal, "pullrequest.checks", "decode Gitea statuses", err)
	}
	checks := make([]Check, 0, len(combined.Statuses))
	for _, status := range combined.Statuses {
		link := g.absolute(clean(status.TargetURL))
		name, workflow := clean(status.Context), ""
		// Gitea Actions contexts read "Workflow / job (event)".
		if before, after, found := strings.Cut(name, " / "); found {
			workflow, name = before, after
		}
		checks = append(checks, Check{
			Name:        name,
			Workflow:    workflow,
			Description: clean(status.Description),
			Link:        link,
			State:       giteaStatusState(status.Status),
			JobID:       jobIDFromLink(link),
		})
	}
	return checks, nil
}

func (g giteaForge) absolute(target string) string {
	base, err := url.Parse(g.login.URL)
	if err != nil || target == "" {
		return target
	}
	reference, err := url.Parse(target)
	if err != nil {
		return target
	}
	return base.ResolveReference(reference).String()
}

func giteaStatusState(status string) CheckState {
	switch status {
	case "success":
		return CheckPass
	case "failure", "error":
		return CheckFail
	case "warning":
		return CheckNeutral
	default:
		return CheckPending
	}
}

func (g giteaForge) diff(ctx context.Context, workspace Workspace, pull PullRequest) ([]byte, error) {
	number := strconv.Itoa(pull.Number)
	data, err := g.request(ctx, http.MethodGet, g.repoPath(workspace, "/pulls/"+number+".diff"), nil)
	if err != nil {
		return nil, g.fail(ctx, "pullrequest.diff", "#"+number, "read diff", err)
	}
	return data, nil
}

func (g giteaForge) job(ctx context.Context, workspace Workspace, id int64) (Job, error) {
	path := g.repoPath(workspace, "/actions/jobs/"+strconv.FormatInt(id, 10))
	data, err := g.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return Job{}, g.fail(ctx, "pullrequest.job", path, "read job", err)
	}
	job, err := decodeActionsJob(data)
	if err != nil {
		return Job{}, err
	}
	logs, err := g.request(ctx, http.MethodGet, path+"/logs", nil)
	if err != nil {
		job.LogError = "The log is not available yet: " + err.Error()
		return job, nil
	}
	job.Log = cleanLog(logs)
	return job, nil
}
