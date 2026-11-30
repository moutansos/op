package pullrequest

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/moutansos/op/internal/domain"
)

// githubForge drives GitHub and GitHub Enterprise through the gh CLI.
type githubForge struct {
	client *Client
}

func (g githubForge) gh(ctx context.Context, workspace Workspace, args ...string) ([]byte, error) {
	return g.client.run(ctx, workspace.Directory, "gh", args...)
}

func (g githubForge) list(ctx context.Context, workspace Workspace) ([]PullRequest, error) {
	output, err := g.gh(ctx, workspace, "pr", "list", "--repo", ghRepo(workspace), "--state", "open", "--limit", "100", "--json", githubFields)
	if err != nil {
		return nil, commandError(ctx, "pullrequest.list", workspace.Repo, "list pull requests", err)
	}
	return parseGitHub(output)
}

func (g githubForge) merge(ctx context.Context, workspace Workspace, request MergeRequest) (bool, error) {
	number := strconv.Itoa(request.Number)
	args := []string{"pr", "merge", number, "--repo", ghRepo(workspace), "--" + string(request.Method)}
	if request.HeadCommit != "" {
		args = append(args, "--match-head-commit", request.HeadCommit)
	}
	if _, err := g.gh(ctx, workspace, args...); err != nil {
		return false, commandError(ctx, "pullrequest.merge", "#"+number, "merge pull request", err)
	}
	// A merge queue or required checks accept the request without merging.
	output, err := g.gh(ctx, workspace, "pr", "view", number, "--repo", ghRepo(workspace), "--json", "state", "--jq", ".state")
	if err != nil {
		return false, &unconfirmedMerge{err: err}
	}
	return strings.TrimSpace(string(output)) == "MERGED", nil
}

const githubCheckFields = "name,state,bucket,link,workflow,description,startedAt,completedAt"

type githubCheckRow struct {
	Name        string    `json:"name"`
	State       string    `json:"state"`
	Bucket      string    `json:"bucket"`
	Link        string    `json:"link"`
	Workflow    string    `json:"workflow"`
	Description string    `json:"description"`
	StartedAt   time.Time `json:"startedAt"`
	CompletedAt time.Time `json:"completedAt"`
}

func (g githubForge) checks(ctx context.Context, workspace Workspace, pull PullRequest) ([]Check, error) {
	output, err := g.gh(ctx, workspace, "pr", "checks", strconv.Itoa(pull.Number), "--repo", ghRepo(workspace), "--json", githubCheckFields)
	var rows []githubCheckRow
	// gh exits 1 when a check failed and 8 while checks are pending, but still
	// prints the JSON.
	if decodeErr := json.Unmarshal(output, &rows); decodeErr != nil || len(output) == 0 {
		if err != nil && strings.Contains(err.Error(), "no checks reported") {
			return nil, nil
		}
		if err != nil {
			return nil, commandError(ctx, "pullrequest.checks", "#"+strconv.Itoa(pull.Number), "list checks", err)
		}
		return nil, domain.NewError(domain.ErrorCodeInternal, "pullrequest.checks", "decode gh output", decodeErr)
	}
	checks := make([]Check, 0, len(rows))
	for _, row := range rows {
		checks = append(checks, withJobLink(Check{
			Name:        cleanLine(row.Name),
			Workflow:    cleanLine(row.Workflow),
			Description: cleanLine(row.Description),
			Link:        cleanLine(row.Link),
			State:       githubBucketState(row.Bucket),
			StartedAt:   row.StartedAt,
			CompletedAt: row.CompletedAt,
		}, workspace.Host))
	}
	return checks, nil
}

func githubBucketState(bucket string) CheckState {
	switch bucket {
	case "pass":
		return CheckPass
	case "fail":
		return CheckFail
	case "skipping":
		return CheckSkipped
	case "cancel":
		return CheckCancelled
	default:
		return CheckPending
	}
}

func (g githubForge) diff(ctx context.Context, workspace Workspace, pull PullRequest) ([]byte, error) {
	output, err := g.gh(ctx, workspace, "pr", "diff", strconv.Itoa(pull.Number), "--repo", ghRepo(workspace), "--color", "never")
	if err != nil {
		return nil, commandError(ctx, "pullrequest.diff", "#"+strconv.Itoa(pull.Number), "read diff", err)
	}
	return output, nil
}

func (g githubForge) job(ctx context.Context, workspace Workspace, check Check) (Job, error) {
	path := "repos/" + workspace.Repo + "/actions/jobs/" + strconv.FormatInt(check.JobID, 10)
	output, err := g.gh(ctx, workspace, "api", "--hostname", workspace.Host, path)
	if err != nil {
		return Job{}, commandError(ctx, "pullrequest.job", path, "read job", err)
	}
	job, err := decodeActionsJob(output)
	if err != nil {
		return Job{}, err
	}
	logs, err := g.gh(ctx, workspace, "api", "--hostname", workspace.Host, "--allow-escape-sequences", path+"/logs")
	if err != nil && strings.Contains(err.Error(), "unknown flag") {
		// Older gh has no --allow-escape-sequences and prints logs as they
		// are; cleanLog removes the escapes either way.
		logs, err = g.gh(ctx, workspace, "api", "--hostname", workspace.Host, path+"/logs")
	}
	if err != nil {
		job.LogError = "The log is not available yet: " + firstLine(err)
		return job, nil
	}
	job.Log = cleanLog(logs)
	return job, nil
}

const githubFields = "number,title,state,author,url,body,headRefName,headRefOid,isCrossRepository,baseRefName,isDraft,mergeable,reviewDecision,statusCheckRollup,additions,deletions,changedFiles,updatedAt"

type githubPull struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	Author struct {
		Login string `json:"login"`
	} `json:"author"`
	URL               string        `json:"url"`
	Body              string        `json:"body"`
	HeadRefName       string        `json:"headRefName"`
	HeadRefOid        string        `json:"headRefOid"`
	IsCrossRepository bool          `json:"isCrossRepository"`
	BaseRefName       string        `json:"baseRefName"`
	IsDraft           bool          `json:"isDraft"`
	Mergeable         string        `json:"mergeable"`
	ReviewDecision    string        `json:"reviewDecision"`
	StatusCheckRollup []githubCheck `json:"statusCheckRollup"`
	Additions         int           `json:"additions"`
	Deletions         int           `json:"deletions"`
	ChangedFiles      int           `json:"changedFiles"`
	UpdatedAt         time.Time     `json:"updatedAt"`
}

// githubCheck is either a CheckRun (status and conclusion) or a commit
// StatusContext (state).
type githubCheck struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	State      string `json:"state"`
}

func parseGitHub(output []byte) ([]PullRequest, error) {
	var raw []githubPull
	if err := json.Unmarshal(output, &raw); err != nil {
		return nil, domain.NewError(domain.ErrorCodeInternal, "pullrequest.list", "decode gh output", err)
	}
	pulls := make([]PullRequest, 0, len(raw))
	for _, item := range raw {
		pulls = append(pulls, PullRequest{
			Number:          item.Number,
			Title:           cleanLine(item.Title),
			State:           strings.ToLower(item.State),
			Author:          cleanLine(item.Author.Login),
			URL:             cleanLine(item.URL),
			Body:            clean(item.Body),
			HeadBranch:      cleanLine(item.HeadRefName),
			BaseBranch:      cleanLine(item.BaseRefName),
			HeadCommit:      item.HeadRefOid,
			CrossRepository: item.IsCrossRepository,
			Draft:           item.IsDraft,
			Mergeable:       githubMergeable(item.Mergeable),
			ReviewDecision:  strings.ToLower(strings.ReplaceAll(item.ReviewDecision, "_", " ")),
			Checks:          summarizeChecks(item.StatusCheckRollup),
			Additions:       item.Additions,
			Deletions:       item.Deletions,
			ChangedFiles:    item.ChangedFiles,
			UpdatedAt:       item.UpdatedAt,
		})
	}
	return pulls, nil
}

func githubMergeable(value string) string {
	switch value {
	case "MERGEABLE":
		return "mergeable"
	case "CONFLICTING":
		return "conflicts"
	default:
		return "unknown"
	}
}

func summarizeChecks(checks []githubCheck) Checks {
	var summary Checks
	for _, check := range checks {
		outcome := check.Conclusion
		if check.State != "" {
			outcome = check.State
		} else if check.Status != "COMPLETED" {
			outcome = "PENDING"
		}
		switch outcome {
		case "SUCCESS", "NEUTRAL", "SKIPPED":
			summary.Passed++
		case "PENDING", "EXPECTED", "QUEUED", "IN_PROGRESS", "WAITING", "REQUESTED", "":
			summary.Pending++
		default:
			summary.Failed++
		}
	}
	return summary
}
