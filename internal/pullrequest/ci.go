package pullrequest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/moutansos/op/internal/domain"
)

type CIRun struct {
	ID                                                    int64
	Number, Workflow, Title, Branch, Event, Actor, Commit string
	State                                                 CheckState
	CreatedAt                                             time.Time
}

type CISnapshot struct {
	Workspace Workspace
	Runs      []CIRun
}

// Workflow.ID is a GitHub filename, Gitea workflow-relative path or Azure pipeline ID.
type Workflow struct {
	ID, Name string
	Path     string // Gitea can use a custom workflows directory.
}

type Dispatch struct {
	Ref    string         `json:"ref"`
	Inputs map[string]any `json:"inputs,omitempty"`
}

type ciForge interface {
	runs(context.Context, Workspace, string) ([]CIRun, error)
	runJobs(context.Context, Workspace, CIRun) ([]Check, error)
	workflows(context.Context, Workspace) ([]Workflow, error)
	parameters(context.Context, Workspace, Workflow, string) ([]CIParameter, error)
	dispatch(context.Context, Workspace, string, Dispatch) error
}

func (c *Client) LoadCI(ctx context.Context) (CISnapshot, error) {
	w, err := c.Workspace(ctx)
	if err != nil {
		return CISnapshot{}, err
	}
	f, err := c.forge(ctx, w)
	if err != nil {
		return CISnapshot{}, err
	}
	runs, err := f.runs(ctx, w, "")
	return CISnapshot{Workspace: w, Runs: runs}, err
}

// WorkflowRuns loads the selected workflow's own history so infrequent
// releases are still available beyond the first page of repository runs.
func (c *Client) WorkflowRuns(ctx context.Context, w Workspace, id string) ([]CIRun, error) {
	if !validWorkflowID(w.Forge, id) {
		return nil, errors.New("invalid workflow ID")
	}
	f, err := c.forge(ctx, w)
	if err != nil {
		return nil, err
	}
	return f.runs(ctx, w, id)
}

func (c *Client) Workflows(ctx context.Context, w Workspace) ([]Workflow, error) {
	f, err := c.forge(ctx, w)
	if err != nil {
		return nil, err
	}
	return f.workflows(ctx, w)
}

// IDs are displayed as well as dispatched. Reject unsafe entries rather than
// rewriting them, which could target a different workflow.
func validWorkflowID(forge Forge, id string) bool {
	if !fs.ValidPath(id) || id == "." || strings.Contains(id, `\`) || cleanLine(id) != id {
		return false
	}
	if forge == ForgeAzureDevOps {
		n, err := strconv.ParseInt(id, 10, 64)
		return err == nil && n > 0 && strconv.FormatInt(n, 10) == id
	}
	return (forge == ForgeGitea || !strings.Contains(id, "/")) && (path.Ext(id) == ".yml" || path.Ext(id) == ".yaml")
}

func (c *Client) Dispatch(ctx context.Context, w Workspace, workflow string, d Dispatch) error {
	d.Ref = strings.TrimSpace(d.Ref)
	if d.Ref == "" || d.Ref == "refs/heads/" || d.Ref == "refs/tags/" {
		return domain.FieldError(domain.ErrorCodeInvalidArgument, "ci.dispatch", "ref", "enter a branch or tag")
	}
	if !validWorkflowID(w.Forge, workflow) {
		return domain.FieldError(domain.ErrorCodeInvalidArgument, "ci.dispatch", "workflow", "invalid workflow ID")
	}
	f, err := c.forge(ctx, w)
	if err != nil {
		return err
	}
	return f.dispatch(ctx, w, workflow, d)
}

func (g githubForge) actions(ctx context.Context, w Workspace, endpoint string, result any) error {
	data, err := g.gh(ctx, w, "api", "--hostname", w.Host, "repos/"+w.Repo+"/actions/"+endpoint)
	if err != nil {
		return commandError(ctx, "ci.list", w.Repo, "read Actions", err)
	}
	return json.Unmarshal(data, result)
}

func (g giteaForge) actions(ctx context.Context, w Workspace, endpoint string, result any) error {
	data, err := g.request(ctx, http.MethodGet, g.repoPath(w, "/actions/"+endpoint), nil)
	if err != nil {
		return g.fail(ctx, "ci.list", w.Repo, "read Actions", err)
	}
	return json.Unmarshal(data, result)
}

type actionRuns struct {
	Runs []struct {
		ID                                    int64
		Number                                int64 `json:"run_number"`
		Name, Path, Event, Status, Conclusion string
		Title                                 string `json:"display_title"`
		Branch                                string `json:"head_branch"`
		Commit                                string `json:"head_sha"`
		Actor                                 struct{ Login string }
		CreatedAt                             time.Time `json:"created_at"`
		StartedAt                             time.Time `json:"started_at"`
	} `json:"workflow_runs"`
}

func (a actionRuns) list() []CIRun {
	var runs []CIRun
	for _, r := range a.Runs {
		if r.Name == "" && r.Path != "" {
			// Gitea reports workflow.yml@refs/heads/branch.
			filename, ref, _ := strings.Cut(r.Path, "@refs/")
			r.Name = strings.TrimPrefix(filename, ".github/workflows/")
			if r.Branch == "" {
				r.Branch = strings.TrimPrefix(ref, "heads/")
			}
		}
		if r.CreatedAt.IsZero() {
			r.CreatedAt = r.StartedAt
		}
		runs = append(runs, CIRun{
			ID: r.ID, Number: strconv.FormatInt(r.Number, 10), Workflow: cleanLine(r.Name), Title: cleanLine(r.Title),
			Branch: cleanLine(r.Branch), Event: cleanLine(r.Event), Actor: cleanLine(r.Actor.Login), Commit: cleanLine(r.Commit),
			State: actionsState(r.Status, r.Conclusion), CreatedAt: r.CreatedAt,
		})
	}
	return runs
}

func (g githubForge) runs(ctx context.Context, w Workspace, id string) ([]CIRun, error) {
	var result actionRuns
	endpoint := "runs?per_page=50"
	if id != "" {
		endpoint = "workflows/" + url.PathEscape(id) + "/" + endpoint
	}
	err := g.actions(ctx, w, endpoint, &result)
	return result.list(), err
}

func (g giteaForge) runs(ctx context.Context, w Workspace, id string) ([]CIRun, error) {
	var result actionRuns
	if id != "" {
		err := g.actions(ctx, w, "workflows/"+url.PathEscape(id)+"/runs?limit=50", &result)
		if err == nil || domain.CodeOf(err) != domain.ErrorCodeNotFound {
			return result.list(), err
		}
	}
	// Older Gitea versions only expose repository-wide runs. Match the
	// workflow path, never the display name or basename.
	if err := g.actions(ctx, w, "runs?limit=50", &result); err != nil {
		return nil, err
	}
	if id != "" {
		filtered := result.Runs[:0]
		for _, run := range result.Runs {
			filename, _, _ := strings.Cut(run.Path, "@refs/")
			if filename == id {
				filtered = append(filtered, run)
			}
		}
		result.Runs = filtered
	}
	return result.list(), nil
}

func (c *Client) RunJobs(ctx context.Context, w Workspace, run CIRun) ([]Check, error) {
	f, err := c.forge(ctx, w)
	if err != nil {
		return nil, err
	}
	return f.runJobs(ctx, w, run)
}

func (g githubForge) runJobs(ctx context.Context, w Workspace, run CIRun) ([]Check, error) {
	return actionJobs(ctx, w, run, "per_page=100", g.actions)
}

func (g giteaForge) runJobs(ctx context.Context, w Workspace, run CIRun) ([]Check, error) {
	return actionJobs(ctx, w, run, "limit=50", g.actions)
}

func actionJobs(ctx context.Context, w Workspace, run CIRun, param string, get func(context.Context, Workspace, string, any) error) ([]Check, error) {
	var checks []Check
	for page := 1; ; page++ {
		var result struct {
			Total int `json:"total_count"`
			Jobs  []struct {
				ID                       int64
				Name, Status, Conclusion string
				StartedAt                time.Time `json:"started_at"`
				CompletedAt              time.Time `json:"completed_at"`
			}
		}
		endpoint := fmt.Sprintf("runs/%d/jobs?%s&page=%d", run.ID, param, page)
		if err := get(ctx, w, endpoint, &result); err != nil {
			return nil, err
		}
		for _, j := range result.Jobs {
			checks = append(checks, Check{RunID: run.ID, JobID: j.ID, HasJob: true, resolvedJobID: true, Name: cleanLine(j.Name),
				Workflow: run.Workflow, State: actionsState(j.Status, j.Conclusion), StartedAt: j.StartedAt, CompletedAt: j.CompletedAt})
		}
		if len(result.Jobs) == 0 || len(checks) >= result.Total {
			break
		}
	}
	sortChecks(checks)
	return checks, nil
}

func (g githubForge) workflows(ctx context.Context, w Workspace) ([]Workflow, error) {
	var workflows []Workflow
	for page, seen := 1, 0; ; page++ {
		var result struct {
			Total     int `json:"total_count"`
			Workflows []struct{ Name, Path, State string }
		}
		if err := g.actions(ctx, w, fmt.Sprintf("workflows?per_page=100&page=%d", page), &result); err != nil {
			return nil, err
		}
		for _, item := range result.Workflows {
			id, ok := strings.CutPrefix(item.Path, ".github/workflows/")
			if item.State == "active" && ok && validWorkflowID(ForgeGitHub, id) {
				workflows = append(workflows, Workflow{ID: id, Name: cleanLine(item.Name)})
			}
		}
		seen += len(result.Workflows)
		if len(result.Workflows) == 0 || seen >= result.Total {
			return workflows, nil
		}
	}
}

func (g giteaForge) workflows(ctx context.Context, w Workspace) ([]Workflow, error) {
	var result struct {
		Workflows []struct{ ID, Name, State, Path string }
	}
	if err := g.actions(ctx, w, "workflows", &result); err != nil {
		return nil, err
	}
	var workflows []Workflow
	for _, item := range result.Workflows {
		if item.State == "active" && validWorkflowID(ForgeGitea, item.ID) {
			workflows = append(workflows, Workflow{ID: item.ID, Name: cleanLine(item.Name), Path: item.Path})
		}
	}
	return workflows, nil
}

func (g githubForge) dispatch(ctx context.Context, w Workspace, id string, d Dispatch) error {
	d.Ref = shortRef(d.Ref)
	payload, err := json.Marshal(d)
	if err != nil {
		return err
	}
	// Keep parameter values out of the process list.
	_, err = g.client.runner.Run(ctx, Command{Directory: w.Directory, Name: "gh", Stdin: string(payload),
		Args: []string{"api", "--hostname", w.Host, "--method", "POST", "--input", "-", "repos/" + w.Repo + "/actions/workflows/" + url.PathEscape(id) + "/dispatches"}})
	if err != nil {
		return commandError(ctx, "ci.dispatch", id, "start workflow", err)
	}
	return nil
}

func fullRef(ref string) string {
	if strings.HasPrefix(ref, "refs/") {
		return ref
	}
	return "refs/heads/" + ref
}

func (g giteaForge) dispatch(ctx context.Context, w Workspace, id string, d Dispatch) error {
	d.Ref = fullRef(d.Ref)
	endpoint := g.repoPath(w, "/actions/workflows/"+url.PathEscape(id)+"/dispatches")
	if _, err := g.request(ctx, http.MethodPost, endpoint, d); err != nil {
		return g.fail(ctx, "ci.dispatch", id, "start workflow", err)
	}
	return nil
}
