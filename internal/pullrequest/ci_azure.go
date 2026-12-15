package pullrequest

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/moutansos/op/internal/domain"
)

// Build and definition lists are project-wide. Both filters require the
// repository GUID, not the name from the Git remote.
func (a azureForge) buildList(ctx context.Context, w Workspace, endpoint string, result any) error {
	var repo struct{ ID string }
	if err := a.get(ctx, a.repoURL(w, "?"+azureAPIVersion), &repo); err != nil {
		return apiFailure(ctx, "ci.list", w.Repo, "resolve repository", err)
	}
	if repo.ID == "" {
		return errors.New("Azure DevOps did not return a repository ID")
	}
	query := "repositoryId=" + url.QueryEscape(repo.ID) + "&repositoryType=TfsGit&" + azureAPIVersion
	if err := a.get(ctx, a.projectURL(w, "/_apis/build/"+endpoint+query), result); err != nil {
		return apiFailure(ctx, "ci.list", w.Repo, "list Azure builds or pipelines", err)
	}
	return nil
}

func (a azureForge) runs(ctx context.Context, w Workspace, id string) ([]CIRun, error) {
	var result struct {
		Value []struct {
			ID                                                               int64
			BuildNumber, SourceBranch, SourceVersion, Reason, Status, Result string
			Definition                                                       struct{ Name string }
			RequestedFor                                                     struct{ DisplayName string }
			QueueTime                                                        time.Time
		}
	}
	endpoint := "builds?$top=50&queryOrder=queueTimeDescending&"
	if id != "" {
		endpoint += "definitions=" + id + "&"
	}
	if err := a.buildList(ctx, w, endpoint, &result); err != nil {
		return nil, err
	}
	var runs []CIRun
	for _, b := range result.Value {
		state := azureRecordState(b.Status, b.Result)
		if b.Result == "partiallySucceeded" {
			state = CheckNeutral
		}
		runs = append(runs, CIRun{ID: b.ID, Number: cleanLine(b.BuildNumber), Workflow: cleanLine(b.Definition.Name),
			Branch: cleanLine(strings.TrimPrefix(b.SourceBranch, "refs/heads/")), Commit: cleanLine(b.SourceVersion),
			Actor: cleanLine(b.RequestedFor.DisplayName), Event: cleanLine(b.Reason), State: state, CreatedAt: b.QueueTime})
	}
	return runs, nil
}

// The Azure Job reader combines the build timeline and all job logs.
func (a azureForge) runJobs(_ context.Context, _ Workspace, run CIRun) ([]Check, error) {
	return []Check{{HasJob: true, RunID: run.ID, Name: run.Workflow, State: run.State}}, nil
}

func (a azureForge) workflows(ctx context.Context, w Workspace) ([]Workflow, error) {
	var result struct {
		Value []struct {
			ID                int64
			Name, QueueStatus string
		}
	}
	if err := a.buildList(ctx, w, "definitions?", &result); err != nil {
		return nil, err
	}
	var workflows []Workflow
	for _, d := range result.Value {
		if d.QueueStatus != "disabled" {
			workflows = append(workflows, Workflow{ID: strconv.FormatInt(d.ID, 10), Name: cleanLine(d.Name)})
		}
	}
	return workflows, nil
}

func (a azureForge) dispatch(ctx context.Context, w Workspace, id string, d Dispatch) error {
	pipeline, err := strconv.ParseInt(id, 10, 64)
	if err != nil || pipeline <= 0 {
		return domain.FieldError(domain.ErrorCodeInvalidArgument, "ci.dispatch", "pipeline", "expected a positive pipeline ID")
	}
	body := map[string]any{
		"resources":          map[string]any{"repositories": map[string]any{"self": map[string]string{"refName": fullRef(d.Ref)}}},
		"templateParameters": d.Inputs,
	}
	target := a.projectURL(w, "/_apis/pipelines/"+id+"/runs?"+azureAPIVersion)
	data, err := a.request(ctx, http.MethodPost, target, "application/json", body)
	if err != nil {
		return apiFailure(ctx, "ci.dispatch", id, "start pipeline", err)
	}
	var run struct{ ID int64 }
	if json.Unmarshal(data, &run) != nil || run.ID <= 0 {
		return errors.New("Azure DevOps did not confirm the run; refresh the list before retrying")
	}
	return nil
}
