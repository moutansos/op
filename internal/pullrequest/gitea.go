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
// credentials as tea without storing its own. When several logins match,
// tea's default login wins.
func LoadTeaLogin(host string) (GiteaLogin, error) {
	return loadTeaLogin(host, time.Now())
}

func loadTeaLogin(host string, now time.Time) (GiteaLogin, error) {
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
		var match *teaLogin
		for index := range logins {
			if logins[index].matches(host) && (match == nil || (logins[index].isDefault && !match.isDefault)) {
				match = &logins[index]
			}
		}
		if match == nil {
			continue
		}
		if match.token == "" {
			return GiteaLogin{}, domain.ResourceError(domain.ErrorCodeUnauthorized, op, host, "the tea login for this host has no token; run tea login add again with a token", nil)
		}
		if match.tokenExpiry > 0 && now.Unix() >= match.tokenExpiry {
			// tea refreshes OAuth tokens itself; op only reads them.
			return GiteaLogin{}, domain.ResourceError(domain.ErrorCodeUnauthorized, op, host, "the tea login token for this host has expired; run any tea command, such as tea whoami, to refresh it", nil)
		}
		return GiteaLogin{URL: match.url, Token: match.token}, nil
	}
	return GiteaLogin{}, domain.ResourceError(domain.ErrorCodeDependency, op, host, "no tea login for this host; run tea login add", nil)
}

type teaLogin struct {
	url, token, sshHost string
	isDefault           bool
	// tokenExpiry is a Unix time, or 0 for a token that does not expire.
	tokenExpiry int64
}

func (l teaLogin) matches(host string) bool {
	parsed, err := url.Parse(l.url)
	if err == nil && strings.EqualFold(parsed.Hostname(), host) {
		return true
	}
	return l.sshHost != "" && strings.EqualFold(l.sshHost, host)
}

// parseTeaLogins reads the logins list of tea's YAML config. It handles the
// flat mappings tea writes, with list items indented or not, rather than
// general YAML.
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
		item := strings.HasPrefix(trimmed, "- ") || trimmed == "-"
		if line == trimmed && !item {
			inLogins = strings.HasPrefix(trimmed, "logins:")
			continue
		}
		if !inLogins {
			continue
		}
		if item {
			logins = append(logins, teaLogin{})
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, "-"))
		}
		if len(logins) == 0 {
			continue
		}
		key, value, found := strings.Cut(trimmed, ":")
		if !found {
			continue
		}
		value = yamlScalar(strings.TrimSpace(value))
		current := &logins[len(logins)-1]
		switch strings.TrimSpace(key) {
		case "url":
			current.url = value
		case "token":
			current.token = value
		case "ssh_host":
			current.sshHost = value
		case "default":
			current.isDefault = value == "true"
		case "token_expiry":
			current.tokenExpiry, _ = strconv.ParseInt(value, 10, 64)
		}
	}
	return logins
}

// yamlScalar unquotes a quoted value, or drops a trailing " # comment" from
// a plain one.
func yamlScalar(value string) string {
	if len(value) >= 2 && (value[0] == '"' && value[len(value)-1] == '"' || value[0] == '\'' && value[len(value)-1] == '\'') {
		if value[0] == '"' {
			if unquoted, err := strconv.Unquote(value); err == nil {
				return unquoted
			}
		}
		return strings.ReplaceAll(value[1:len(value)-1], "''", "'")
	}
	if index := strings.Index(value, " #"); index >= 0 {
		value = strings.TrimSpace(value[:index])
	}
	return value
}

// maxResponseBytes bounds one API response, such as a diff or job log.
const maxResponseBytes = 32 << 20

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
	headers := map[string]string{"Authorization": "token " + g.login.Token, "Accept": "application/json"}
	return apiRequest(ctx, g.client.http, method, strings.TrimRight(g.login.URL, "/")+"/api/v1/"+path, headers, body)
}

// apiRequest sends a REST request with a JSON body, if any, and returns the
// body of a 2xx response. Other responses become an *apiError.
func apiRequest(ctx context.Context, doer HTTPDoer, method, target string, headers map[string]string, body any) ([]byte, error) {
	var payload io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, target, payload)
	if err != nil {
		return nil, err
	}
	for key, value := range headers {
		request.Header.Set(key, value)
	}
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := doer.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, maxResponseBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxResponseBytes {
		return nil, fmt.Errorf("the response is larger than %d MiB", maxResponseBytes>>20)
	}
	if response.StatusCode == http.StatusNonAuthoritativeInfo {
		// Azure DevOps answers a credential it does not accept with a 203
		// sign-in page.
		return nil, &apiError{status: http.StatusUnauthorized, message: "the credentials were not accepted"}
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		var decoded struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(data, &decoded)
		return nil, &apiError{status: response.StatusCode, message: cleanLine(decoded.Message)}
	}
	return data, nil
}

func (g giteaForge) fail(ctx context.Context, op, resource, action string, err error) error {
	return apiFailure(ctx, op, resource, action, err)
}

func apiFailure(ctx context.Context, op, resource, action string, err error) error {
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
		Title:           cleanLine(p.Title),
		State:           strings.ToLower(p.State),
		Author:          cleanLine(p.User.Login),
		URL:             cleanLine(p.HTMLURL),
		Body:            clean(p.Body),
		HeadBranch:      cleanLine(head),
		BaseBranch:      cleanLine(p.Base.Ref),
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

// Gitea caps page sizes at its MAX_RESPONSE_ITEMS setting, which may be
// below what is asked for, so pages are read until one comes back empty.
const (
	giteaPageSize = 50
	giteaMaxPages = 10
)

// pages calls fetch for successive pages until it reports none, or until
// limit items or giteaMaxPages pages were read.
func pages(limit int, fetch func(page int) (int, error)) error {
	total := 0
	for page := 1; page <= giteaMaxPages && total < limit; page++ {
		count, err := fetch(page)
		if err != nil {
			return err
		}
		if count == 0 {
			return nil
		}
		total += count
	}
	return nil
}

func (g giteaForge) list(ctx context.Context, workspace Workspace) ([]PullRequest, error) {
	var pulls []PullRequest
	err := pages(100, func(page int) (int, error) {
		path := g.repoPath(workspace, fmt.Sprintf("/pulls?state=open&limit=%d&page=%d", giteaPageSize, page))
		data, err := g.request(ctx, http.MethodGet, path, nil)
		if err != nil {
			return 0, g.fail(ctx, "pullrequest.list", workspace.Repo, "list pull requests", err)
		}
		var raw []giteaPull
		if err := json.Unmarshal(data, &raw); err != nil {
			return 0, domain.NewError(domain.ErrorCodeInternal, "pullrequest.list", "decode Gitea pull requests", err)
		}
		for _, item := range raw {
			pulls = append(pulls, item.pullRequest())
		}
		return len(raw), nil
	})
	if err != nil {
		return nil, err
	}
	if len(pulls) > 100 {
		pulls = pulls[:100]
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
		return false, &unconfirmedMerge{err: err}
	}
	var pull giteaPull
	if err := json.Unmarshal(data, &pull); err != nil {
		return false, &unconfirmedMerge{err: err}
	}
	return pull.Merged, nil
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
	var statuses []giteaStatus
	err := pages(500, func(page int) (int, error) {
		path := g.repoPath(workspace, fmt.Sprintf("/commits/%s/status?limit=%d&page=%d", url.PathEscape(pull.HeadCommit), giteaPageSize, page))
		data, err := g.request(ctx, http.MethodGet, path, nil)
		if err != nil {
			return 0, g.fail(ctx, "pullrequest.checks", "#"+strconv.Itoa(pull.Number), "list checks", err)
		}
		var combined struct {
			Statuses []giteaStatus `json:"statuses"`
		}
		if err := json.Unmarshal(data, &combined); err != nil {
			return 0, domain.NewError(domain.ErrorCodeInternal, "pullrequest.checks", "decode Gitea statuses", err)
		}
		statuses = append(statuses, combined.Statuses...)
		return len(combined.Statuses), nil
	})
	if err != nil {
		return nil, err
	}
	host := ""
	if base, err := url.Parse(g.login.URL); err == nil {
		host = base.Hostname()
	}
	checks := make([]Check, 0, len(statuses))
	for _, status := range statuses {
		name, workflow := cleanLine(status.Context), ""
		// Gitea Actions contexts read "Workflow / job (event)".
		if before, after, found := strings.Cut(name, " / "); found {
			workflow, name = before, after
		}
		checks = append(checks, withJobLink(Check{
			Name:        name,
			Workflow:    workflow,
			Description: cleanLine(status.Description),
			Link:        g.absolute(cleanLine(status.TargetURL)),
			State:       giteaStatusState(status.Status),
		}, host))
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
	case "skipped":
		return CheckSkipped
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

func (g giteaForge) job(ctx context.Context, workspace Workspace, check Check) (Job, error) {
	id := check.JobID
	// Only status links can contain a legacy job index. The runs API
	// supplies an authoritative job ID, even beyond the first page.
	if !check.resolvedJobID {
		var err error
		id, err = g.resolveJob(ctx, workspace, check)
		if err != nil {
			return Job{}, err
		}
	}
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

// resolveJob turns a status link's job number into a job ID. Gitea 1.26 and
// later link job IDs, but earlier versions, and statuses written before an
// upgrade, link the job's index within its run. The run's job list tells
// them apart: a job with that ID wins, otherwise the number is an index.
func (g giteaForge) resolveJob(ctx context.Context, workspace Workspace, check Check) (int64, error) {
	path := g.repoPath(workspace, fmt.Sprintf("/actions/runs/%d/jobs?limit=%d", check.RunID, giteaPageSize))
	data, err := g.request(ctx, http.MethodGet, path, nil)
	if err != nil {
		return 0, g.fail(ctx, "pullrequest.job", path, "list the run's jobs", err)
	}
	var run struct {
		Jobs []struct {
			ID int64 `json:"id"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(data, &run); err != nil {
		return 0, domain.NewError(domain.ErrorCodeInternal, "pullrequest.job", "decode the run's jobs", err)
	}
	for _, job := range run.Jobs {
		if job.ID == check.JobID {
			return job.ID, nil
		}
	}
	if check.JobID >= 0 && check.JobID < int64(len(run.Jobs)) {
		return run.Jobs[check.JobID].ID, nil
	}
	return 0, domain.ResourceError(domain.ErrorCodeNotFound, "pullrequest.job", check.Link, "the run has no such job", nil)
}
