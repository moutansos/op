package pullrequest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/moutansos/op/internal/domain"
)

// azureDevOpsResource is the Entra ID application of Azure DevOps, which az
// issues tokens for.
const azureDevOpsResource = "499b84ac-1321-427f-aa17-267ca6975798"

// AzureLogin is an Azure DevOps organization's URL and the Authorization
// header value for its REST API.
type AzureLogin struct {
	URL           string
	Authorization string
}

type azureToken struct {
	authorization string
	expires       time.Time
}

// loadAzureLogin authenticates the way the Azure DevOps CLI extension does: a
// personal access token in AZURE_DEVOPS_EXT_PAT wins, otherwise az login
// provides an Entra ID token.
func (c *Client) loadAzureLogin(ctx context.Context, organization string) (AzureLogin, error) {
	const op = "pullrequest.azure_login"
	login := AzureLogin{URL: "https://dev.azure.com/" + url.PathEscape(organization)}
	if pat := strings.TrimSpace(os.Getenv("AZURE_DEVOPS_EXT_PAT")); pat != "" {
		login.Authorization = "Basic " + base64.StdEncoding.EncodeToString([]byte(":"+pat))
		return login, nil
	}
	c.azureMu.Lock()
	defer c.azureMu.Unlock()
	if c.azureToken.authorization != "" && c.now().Before(c.azureToken.expires) {
		login.Authorization = c.azureToken.authorization
		return login, nil
	}
	if _, err := c.lookPath("az"); err != nil {
		return AzureLogin{}, domain.ResourceError(domain.ErrorCodeDependency, op, organization, "Azure DevOps needs a personal access token in AZURE_DEVOPS_EXT_PAT, or the Azure CLI (az) signed in with az login", err)
	}
	output, err := c.run(ctx, c.directory, "az", "account", "get-access-token", "--resource", azureDevOpsResource, "--output", "json")
	if err != nil {
		if ctx.Err() != nil {
			return AzureLogin{}, commandError(ctx, op, organization, "get an Azure DevOps token", err)
		}
		return AzureLogin{}, domain.ResourceError(domain.ErrorCodeUnauthorized, op, organization, "get an Azure DevOps token from az: "+firstLine(err)+"; run az login or set AZURE_DEVOPS_EXT_PAT", err)
	}
	var token struct {
		AccessToken string `json:"accessToken"`
		// expires_on is a Unix time from az 2.54; older versions only
		// report a local time string in expiresOn.
		ExpiresOn json.RawMessage `json:"expires_on"`
	}
	if err := json.Unmarshal(output, &token); err != nil || token.AccessToken == "" {
		return AzureLogin{}, domain.NewError(domain.ErrorCodeInternal, op, "decode the az access token", err)
	}
	expires := c.now().Add(30 * time.Minute)
	if unix, err := strconv.ParseInt(strings.Trim(string(token.ExpiresOn), `"`), 10, 64); err == nil && unix > 0 {
		expires = time.Unix(unix, 0).Add(-5 * time.Minute)
	}
	c.azureToken = azureToken{authorization: "Bearer " + token.AccessToken, expires: expires}
	login.Authorization = c.azureToken.authorization
	return login, nil
}

// splitAzureRepo splits an Azure DevOps Workspace.Repo. Organization,
// project, and repository names cannot contain slashes.
func splitAzureRepo(workspace Workspace) (organization, project, repo string) {
	parts := strings.SplitN(workspace.Repo, "/", 3)
	for len(parts) < 3 {
		parts = append(parts, "")
	}
	return parts[0], parts[1], parts[2]
}

const (
	azureAPIVersion       = "api-version=7.1"
	azurePolicyAPIVersion = "api-version=7.1-preview.1"
)

// azureCompletionWaits paces re-reading a pull request after asking Azure
// DevOps to complete it, which merges in the background.
var azureCompletionWaits = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 3 * time.Second, 5 * time.Second}

// azureForge calls the Azure DevOps REST API. Branch policies gate
// completion, so every check it reports says whether it is required.
type azureForge struct {
	client *Client
	login  AzureLogin
}

func (a azureForge) projectURL(workspace Workspace, rest string) string {
	_, project, _ := splitAzureRepo(workspace)
	return strings.TrimRight(a.login.URL, "/") + "/" + url.PathEscape(project) + rest
}

func (a azureForge) repoURL(workspace Workspace, rest string) string {
	_, _, repo := splitAzureRepo(workspace)
	return a.projectURL(workspace, "/_apis/git/repositories/"+url.PathEscape(repo)+rest)
}

func (a azureForge) webURL(workspace Workspace) string {
	_, _, repo := splitAzureRepo(workspace)
	return a.projectURL(workspace, "/_git/"+url.PathEscape(repo))
}

func (a azureForge) request(ctx context.Context, method, target, accept string, body any) ([]byte, error) {
	return apiRequest(ctx, a.client.http, method, target, map[string]string{
		"Authorization": a.login.Authorization,
		"Accept":        accept,
		// Asks for a 401 rather than a sign-in page when the credential is
		// not accepted.
		"X-TFS-FedAuthRedirect": "Suppress",
	}, body)
}

func (a azureForge) get(ctx context.Context, target string, value any) error {
	data, err := a.request(ctx, http.MethodGet, target, "application/json", nil)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

type azureCommit struct {
	CommitID string `json:"commitId"`
}

func commitID(commit *azureCommit) string {
	if commit == nil {
		return ""
	}
	return commit.CommitID
}

type azureReviewer struct {
	DisplayName string `json:"displayName"`
	Vote        int    `json:"vote"`
	IsRequired  bool   `json:"isRequired"`
	HasDeclined bool   `json:"hasDeclined"`
}

type azurePull struct {
	PullRequestID       int    `json:"pullRequestId"`
	Title               string `json:"title"`
	Description         string `json:"description"`
	Status              string `json:"status"`
	IsDraft             bool   `json:"isDraft"`
	MergeStatus         string `json:"mergeStatus"`
	MergeFailureMessage string `json:"mergeFailureMessage"`
	CreatedBy           struct {
		DisplayName string `json:"displayName"`
	} `json:"createdBy"`
	SourceRefName         string          `json:"sourceRefName"`
	TargetRefName         string          `json:"targetRefName"`
	LastMergeSourceCommit *azureCommit    `json:"lastMergeSourceCommit"`
	LastMergeTargetCommit *azureCommit    `json:"lastMergeTargetCommit"`
	LastMergeCommit       *azureCommit    `json:"lastMergeCommit"`
	Reviewers             []azureReviewer `json:"reviewers"`
	ForkSource            *struct{}       `json:"forkSource"`
	Repository            struct {
		Project struct {
			ID string `json:"id"`
		} `json:"project"`
	} `json:"repository"`
}

func (p azurePull) pullRequest(webURL string) PullRequest {
	return PullRequest{
		Number:          p.PullRequestID,
		Title:           cleanLine(p.Title),
		State:           strings.ToLower(p.Status),
		Author:          cleanLine(p.CreatedBy.DisplayName),
		URL:             webURL + "/pullrequest/" + strconv.Itoa(p.PullRequestID),
		Body:            clean(p.Description),
		HeadBranch:      cleanLine(strings.TrimPrefix(p.SourceRefName, "refs/heads/")),
		BaseBranch:      cleanLine(strings.TrimPrefix(p.TargetRefName, "refs/heads/")),
		HeadCommit:      commitID(p.LastMergeSourceCommit),
		CrossRepository: p.ForkSource != nil,
		Draft:           p.IsDraft,
		Mergeable:       azureMergeable(p.MergeStatus),
		ReviewDecision:  azureReviewDecision(p.Reviewers),
		RequiredChecks:  true,
	}
}

func azureMergeable(status string) string {
	switch status {
	case "succeeded":
		return "mergeable"
	case "conflicts":
		return "conflicts"
	case "rejectedByPolicy":
		return "rejected by policy"
	case "failure":
		return "merge failed"
	case "queued":
		return "checking"
	default:
		return "unknown"
	}
}

// azureVote names a reviewer's vote as Azure DevOps does.
func azureVote(vote int) string {
	switch {
	case vote >= 10:
		return "approved"
	case vote >= 5:
		return "approved with suggestions"
	case vote <= -10:
		return "rejected"
	case vote <= -5:
		return "waiting for author"
	default:
		return "no vote"
	}
}

// azureReviewDecision summarizes the votes, most severe first.
func azureReviewDecision(reviewers []azureReviewer) string {
	worst, best, requiredMissing := 0, 0, false
	for _, reviewer := range reviewers {
		worst, best = min(worst, reviewer.Vote), max(best, reviewer.Vote)
		if reviewer.IsRequired && reviewer.Vote < 5 {
			requiredMissing = true
		}
	}
	switch {
	case worst < 0:
		return azureVote(worst)
	case requiredMissing:
		return "review required"
	case best > 0:
		return azureVote(best)
	}
	return ""
}

func (a azureForge) pull(ctx context.Context, workspace Workspace, number int) (azurePull, error) {
	var pull azurePull
	err := a.get(ctx, a.repoURL(workspace, "/pullrequests/"+strconv.Itoa(number)+"?"+azureAPIVersion), &pull)
	return pull, err
}

// azureTruncated reports a description the list API cut at 400 characters.
func azureTruncated(description string) bool {
	return len(utf16.Encode([]rune(description))) >= 400
}

func (a azureForge) list(ctx context.Context, workspace Workspace) ([]PullRequest, error) {
	var page struct {
		Value []azurePull `json:"value"`
	}
	target := a.repoURL(workspace, "/pullrequests?searchCriteria.status=active&$top=100&"+azureAPIVersion)
	if err := a.get(ctx, target, &page); err != nil {
		return nil, apiFailure(ctx, "pullrequest.list", workspace.Repo, "list pull requests", err)
	}
	webURL := a.webURL(workspace)
	pulls := make([]PullRequest, 0, len(page.Value))
	for _, item := range page.Value {
		if azureTruncated(item.Description) {
			if full, err := a.pull(ctx, workspace, item.PullRequestID); err == nil {
				item.Description = full.Description
			}
		}
		pulls = append(pulls, item.pullRequest(webURL))
	}
	return pulls, nil
}

type azurePolicySettings struct {
	DisplayName          string `json:"displayName"`
	BuildDefinitionID    *int   `json:"buildDefinitionId"`
	StatusName           string `json:"statusName"`
	StatusGenre          string `json:"statusGenre"`
	DefaultDisplayName   string `json:"defaultDisplayName"`
	MinimumApproverCount int    `json:"minimumApproverCount"`
	AllowNoFastForward   *bool  `json:"allowNoFastForward"`
	AllowSquash          *bool  `json:"allowSquash"`
	AllowRebase          *bool  `json:"allowRebase"`
	AllowRebaseMerge     *bool  `json:"allowRebaseMerge"`
	UseSquashMerge       *bool  `json:"useSquashMerge"`
}

type azureEvaluation struct {
	Status        string    `json:"status"`
	StartedDate   time.Time `json:"startedDate"`
	CompletedDate time.Time `json:"completedDate"`
	Configuration struct {
		IsBlocking bool `json:"isBlocking"`
		IsEnabled  bool `json:"isEnabled"`
		IsDeleted  bool `json:"isDeleted"`
		Type       struct {
			DisplayName string `json:"displayName"`
		} `json:"type"`
		Settings azurePolicySettings `json:"settings"`
	} `json:"configuration"`
	Context struct {
		BuildID             int64  `json:"buildId"`
		BuildDefinitionName string `json:"buildDefinitionName"`
		IsExpired           bool   `json:"isExpired"`
	} `json:"context"`
}

// Merge strategies in the order Azure DevOps offers them, with the names its
// complete dialog uses.
var azureStrategies = []struct{ id, name string }{
	{"noFastForward", "Merge (no fast forward)"},
	{"squash", "Squash commit"},
	{"rebase", "Rebase and fast-forward"},
	{"rebaseMerge", "Semi-linear merge"},
}

func azureStrategy(method MergeMethod) string {
	if method == MergeMethodSquash {
		return "squash"
	}
	return "noFastForward"
}

func azureStrategyName(id string) string {
	for _, strategy := range azureStrategies {
		if strategy.id == id {
			return strategy.name
		}
	}
	return id
}

// strategies reads a "Limit merge types" policy. Policies written before
// it existed only choose between squash and no-fast-forward.
func (s azurePolicySettings) strategies() (map[string]bool, bool) {
	allowed := func(value *bool) bool { return value != nil && *value }
	if s.AllowNoFastForward != nil || s.AllowSquash != nil || s.AllowRebase != nil || s.AllowRebaseMerge != nil {
		return map[string]bool{
			"noFastForward": allowed(s.AllowNoFastForward),
			"squash":        allowed(s.AllowSquash),
			"rebase":        allowed(s.AllowRebase),
			"rebaseMerge":   allowed(s.AllowRebaseMerge),
		}, true
	}
	if s.UseSquashMerge != nil {
		return map[string]bool{"squash": *s.UseSquashMerge, "noFastForward": !*s.UseSquashMerge}, true
	}
	return nil, false
}

func azurePolicyState(status string) CheckState {
	switch status {
	case "approved":
		return CheckPass
	case "rejected", "broken":
		return CheckFail
	case "notApplicable":
		return CheckSkipped
	default:
		return CheckPending
	}
}

func requiredLabel(required bool) string {
	if required {
		return "Required"
	}
	return "Optional"
}

func (a azureForge) evaluationCheck(workspace Workspace, evaluation azureEvaluation) Check {
	config := evaluation.Configuration
	settings := config.Settings
	check := Check{
		Name:     cleanLine(config.Type.DisplayName),
		Workflow: requiredLabel(config.IsBlocking),
		State:    azurePolicyState(evaluation.Status),
		Required: config.IsBlocking,
	}
	switch {
	case settings.BuildDefinitionID != nil:
		for _, name := range []string{settings.DisplayName, evaluation.Context.BuildDefinitionName} {
			if name = cleanLine(name); name != "" {
				check.Name = name
				break
			}
		}
		check.StartedAt, check.CompletedAt = evaluation.StartedDate, evaluation.CompletedDate
		if build := evaluation.Context.BuildID; build > 0 {
			check.Link = a.projectURL(workspace, "/_build/results?buildId="+strconv.FormatInt(build, 10))
			check.HasJob, check.RunID = true, build
		}
		if evaluation.Context.IsExpired {
			check.State, check.Description = CheckFail, "expired; queue the build again"
		}
	case settings.StatusName != "":
		check.Name = cleanLine(settings.DefaultDisplayName)
		if check.Name == "" {
			check.Name = cleanLine(azureStatusName(settings.StatusGenre, settings.StatusName))
		}
	case settings.MinimumApproverCount > 0:
		check.Description = fmt.Sprintf("%d approvals required", settings.MinimumApproverCount)
		if settings.MinimumApproverCount == 1 {
			check.Description = "1 approval required"
		}
	}
	return check
}

func azureStatusName(genre, name string) string {
	if genre == "" {
		return name
	}
	return genre + "/" + name
}

type azureStatus struct {
	ID          int    `json:"id"`
	State       string `json:"state"`
	Description string `json:"description"`
	TargetURL   string `json:"targetUrl"`
	Context     struct {
		Name  string `json:"name"`
		Genre string `json:"genre"`
	} `json:"context"`
}

func azureStatusState(state string) CheckState {
	switch state {
	case "succeeded":
		return CheckPass
	case "failed", "error":
		return CheckFail
	case "notApplicable":
		return CheckSkipped
	default:
		return CheckPending
	}
}

// gates reads everything that decides whether a pull request can be
// completed: its branch policies, statuses, required reviewers, and merge
// preview. allowed is nil when no policy limits the merge strategy.
func (a azureForge) gates(ctx context.Context, workspace Workspace, pull azurePull) (checks []Check, allowed map[string]bool, err error) {
	const op = "pullrequest.checks"
	ref := workspace.Ref(pull.PullRequestID)
	var evaluations struct {
		Value []azureEvaluation `json:"value"`
	}
	artifact := "vstfs:///CodeReview/CodeReviewId/" + pull.Repository.Project.ID + "/" + strconv.Itoa(pull.PullRequestID)
	if err := a.get(ctx, a.projectURL(workspace, "/_apis/policy/evaluations?artifactId="+url.QueryEscape(artifact)+"&"+azurePolicyAPIVersion), &evaluations); err != nil {
		return nil, nil, apiFailure(ctx, op, ref, "read branch policies", err)
	}
	var statuses struct {
		Value []azureStatus `json:"value"`
	}
	if err := a.get(ctx, a.repoURL(workspace, "/pullRequests/"+strconv.Itoa(pull.PullRequestID)+"/statuses?"+azureAPIVersion), &statuses); err != nil {
		return nil, nil, apiFailure(ctx, op, ref, "read statuses", err)
	}

	covered := make(map[string]bool)
	for _, evaluation := range evaluations.Value {
		config := evaluation.Configuration
		if !config.IsEnabled || config.IsDeleted || evaluation.Status == "notApplicable" {
			continue
		}
		if strategies, ok := config.Settings.strategies(); ok {
			if config.IsBlocking {
				if allowed == nil {
					allowed = strategies
				} else {
					for id := range allowed {
						allowed[id] = allowed[id] && strategies[id]
					}
				}
			}
			continue
		}
		if config.Settings.StatusName != "" {
			covered[strings.ToLower(azureStatusName(config.Settings.StatusGenre, config.Settings.StatusName))] = true
		}
		checks = append(checks, a.evaluationCheck(workspace, evaluation))
	}

	// A status is posted again for each push; the newest one counts.
	latest := make(map[string]azureStatus)
	var order []string
	for _, status := range statuses.Value {
		key := strings.ToLower(azureStatusName(status.Context.Genre, status.Context.Name))
		if covered[key] {
			continue
		}
		previous, seen := latest[key]
		if !seen {
			order = append(order, key)
		}
		if !seen || status.ID > previous.ID {
			latest[key] = status
		}
	}
	for _, key := range order {
		status := latest[key]
		checks = append(checks, Check{
			Name:        cleanLine(azureStatusName(status.Context.Genre, status.Context.Name)),
			Workflow:    requiredLabel(false),
			Description: cleanLine(status.Description),
			Link:        cleanLine(status.TargetURL),
			State:       azureStatusState(status.State),
		})
	}

	for _, reviewer := range pull.Reviewers {
		if !reviewer.IsRequired {
			continue
		}
		check := Check{
			Name:        "Approval from " + cleanLine(reviewer.DisplayName),
			Workflow:    requiredLabel(true),
			Description: azureVote(reviewer.Vote),
			State:       CheckPending,
			Required:    true,
		}
		switch {
		case reviewer.Vote >= 5:
			check.State = CheckPass
		case reviewer.Vote < 0:
			check.State = CheckFail
		case reviewer.HasDeclined:
			check.Description = "declined to review"
		}
		checks = append(checks, check)
	}

	merge := Check{Name: "Merge conflicts", Workflow: requiredLabel(true), Required: true}
	switch pull.MergeStatus {
	case "succeeded":
		merge.Name, merge.State = "No merge conflicts", CheckPass
	case "conflicts":
		merge.State, merge.Description = CheckFail, "resolve them before completing"
	case "queued":
		merge.State, merge.Description = CheckPending, "checking"
	case "rejectedByPolicy", "failure":
		merge.Name, merge.State, merge.Description = "Merge", CheckFail, cleanLine(pull.MergeFailureMessage)
	}
	if merge.State != "" {
		checks = append(checks, merge)
	}
	return checks, allowed, nil
}

func (a azureForge) checks(ctx context.Context, workspace Workspace, pull PullRequest) ([]Check, error) {
	current, err := a.pull(ctx, workspace, pull.Number)
	if err != nil {
		return nil, apiFailure(ctx, "pullrequest.checks", workspace.Ref(pull.Number), "read pull request", err)
	}
	checks, _, err := a.gates(ctx, workspace, current)
	return checks, err
}

// merge completes a pull request. The gates are read again first and
// anything that would stop Azure DevOps from completing it is refused here;
// policies are never bypassed.
func (a azureForge) merge(ctx context.Context, workspace Workspace, request MergeRequest) (bool, error) {
	const op = "pullrequest.merge"
	ref := workspace.Ref(request.Number)
	current, err := a.pull(ctx, workspace, request.Number)
	if err != nil {
		return false, apiFailure(ctx, op, ref, "read pull request", err)
	}
	source := commitID(current.LastMergeSourceCommit)
	if request.HeadCommit != "" && source != request.HeadCommit {
		return false, domain.ResourceError(domain.ErrorCodeConflict, op, ref, ref+" has new commits since it was shown; refresh and review them first", nil)
	}
	checks, allowed, err := a.gates(ctx, workspace, current)
	if err != nil {
		return false, err
	}
	var blockers []string
	switch {
	case current.Status != "active":
		blockers = append(blockers, "it is "+cleanLine(current.Status))
	case current.IsDraft:
		blockers = append(blockers, "it is a draft")
	}
	for _, check := range Blocking(checks) {
		blockers = append(blockers, check.Blocker())
	}
	strategy := azureStrategy(request.Method)
	if allowed != nil && !allowed[strategy] {
		var names []string
		for _, candidate := range azureStrategies {
			if allowed[candidate.id] {
				names = append(names, candidate.name)
			}
		}
		blockers = append(blockers, fmt.Sprintf("the branch policy on %s does not allow %s; it allows %s", request.BaseBranch, azureStrategyName(strategy), strings.Join(names, ", ")))
	}
	if len(blockers) > 0 {
		return false, domain.ResourceError(domain.ErrorCodeConflict, op, ref, ref+" can't be completed: "+strings.Join(blockers, "; "), nil)
	}

	body := map[string]any{
		"status":                "completed",
		"lastMergeSourceCommit": map[string]string{"commitId": source},
		"completionOptions": map[string]any{
			"mergeStrategy":      strategy,
			"deleteSourceBranch": request.DeleteBranch && !request.CrossRepository,
			"bypassPolicy":       false,
		},
	}
	target := a.repoURL(workspace, "/pullrequests/"+strconv.Itoa(request.Number)+"?"+azureAPIVersion)
	data, err := a.request(ctx, http.MethodPatch, target, "application/json", body)
	if err != nil {
		return false, apiFailure(ctx, op, ref, "complete pull request", err)
	}
	if err := json.Unmarshal(data, &current); err != nil {
		return false, &unconfirmedMerge{err: err}
	}
	for attempt := 0; ; attempt++ {
		switch {
		case current.Status == "completed":
			return true, nil
		case current.Status == "abandoned":
			return false, domain.ResourceError(domain.ErrorCodeConflict, op, ref, ref+" was abandoned", nil)
		case current.MergeStatus == "conflicts", current.MergeStatus == "rejectedByPolicy", current.MergeStatus == "failure":
			reason := cleanLine(current.MergeFailureMessage)
			if reason == "" {
				reason = azureMergeable(current.MergeStatus)
			}
			return false, domain.ResourceError(domain.ErrorCodeConflict, op, ref, "Azure DevOps could not complete "+ref+": "+reason, nil)
		}
		if attempt == len(azureCompletionWaits) {
			return false, nil
		}
		timer := time.NewTimer(azureCompletionWaits[attempt])
		select {
		case <-ctx.Done():
			timer.Stop()
			return false, &unconfirmedMerge{err: ctx.Err()}
		case <-timer.C:
		}
		if current, err = a.pull(ctx, workspace, request.Number); err != nil {
			return false, &unconfirmedMerge{err: err}
		}
	}
}

func (a azureForge) branchDeleted(ctx context.Context, workspace Workspace, branch string) (bool, error) {
	var refs struct {
		Value []struct {
			Name string `json:"name"`
		} `json:"value"`
	}
	// filter matches ref name prefixes, so the exact name is compared below.
	if err := a.get(ctx, a.repoURL(workspace, "/refs?filter="+url.QueryEscape("heads/"+branch)+"&"+azureAPIVersion), &refs); err != nil {
		return false, err
	}
	for _, ref := range refs.Value {
		if ref.Name == "refs/heads/"+branch {
			return false, nil
		}
	}
	return true, nil
}

// diff shows what Azure DevOps shows: the pull request's merge preview
// against the target branch. Azure DevOps has no patch API, so the commits
// are fetched over HTTPS with the API credentials and diffed by git. The
// repository URL is fetched rather than the remote, which may use SSH or
// have no credentials in a popup that cannot prompt.
func (a azureForge) diff(ctx context.Context, workspace Workspace, pull PullRequest) ([]byte, error) {
	const op = "pullrequest.diff"
	ref := workspace.Ref(pull.Number)
	current, err := a.pull(ctx, workspace, pull.Number)
	if err != nil {
		return nil, apiFailure(ctx, op, ref, "read pull request", err)
	}
	from, to := commitID(current.LastMergeTargetCommit), commitID(current.LastMergeCommit)
	revisions := []string{from, to}
	refs := []string{fmt.Sprintf("refs/pull/%d/merge", pull.Number)}
	if to == "" {
		// Without a merge preview, for example while it has conflicts, show
		// the source branch against its merge base with the target.
		if current.ForkSource != nil {
			return nil, domain.ResourceError(domain.ErrorCodeNotFound, op, ref, "Azure DevOps has no merge preview for "+ref+", and its fork branch cannot be fetched from here", nil)
		}
		to = commitID(current.LastMergeSourceCommit)
		revisions = []string{from + "..." + to}
		refs = []string{current.TargetRefName, current.SourceRefName}
	}
	if from == "" || to == "" {
		return nil, domain.ResourceError(domain.ErrorCodeNotFound, op, ref, "Azure DevOps has not computed the commits of "+ref+" yet; refresh in a moment", nil)
	}
	dir := workspace.Directory
	if !a.client.hasCommits(ctx, dir, from, to) {
		args := append([]string{"fetch", "--no-tags", "--no-write-fetch-head", a.webURL(workspace)}, refs...)
		if _, err := a.client.runEnv(ctx, a.gitEnv(), dir, "git", args...); err != nil {
			return nil, commandError(ctx, op, ref, "fetch the pull request's commits", err)
		}
		if !a.client.hasCommits(ctx, dir, from, to) {
			return nil, domain.ResourceError(domain.ErrorCodeConflict, op, ref, "the fetched commits of "+ref+" have moved on; refresh", nil)
		}
	}
	args := append([]string{"diff", "--no-color", "--no-ext-diff", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", "-M"}, revisions...)
	output, err := a.client.run(ctx, dir, "git", args...)
	if err != nil {
		return nil, commandError(ctx, op, ref, "read diff", err)
	}
	return output, nil
}

// gitEnv gives git the API credentials for the organization through
// GIT_CONFIG_* (git 2.31 or later), so fetches and pulls work without a git
// credential helper and without the token appearing in process arguments.
func (a azureForge) gitEnv() []string {
	return []string{
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=http." + strings.TrimRight(a.login.URL, "/") + "/.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: " + a.login.Authorization,
	}
}

func (c *Client) hasCommits(ctx context.Context, dir string, commits ...string) bool {
	for _, commit := range commits {
		if _, err := c.run(ctx, dir, "git", "cat-file", "-e", commit+"^{commit}"); err != nil {
			return false
		}
	}
	return true
}

type azureRecord struct {
	ID         string    `json:"id"`
	ParentID   string    `json:"parentId"`
	Type       string    `json:"type"`
	Name       string    `json:"name"`
	Order      int       `json:"order"`
	State      string    `json:"state"`
	Result     string    `json:"result"`
	StartTime  time.Time `json:"startTime"`
	FinishTime time.Time `json:"finishTime"`
	Log        *struct {
		ID int `json:"id"`
	} `json:"log"`
}

func azureRecordState(state, result string) CheckState {
	if state != "completed" {
		return CheckPending
	}
	switch result {
	case "succeeded":
		return CheckPass
	case "succeededWithIssues":
		return CheckNeutral
	case "canceled", "abandoned":
		return CheckCancelled
	case "skipped":
		return CheckSkipped
	default:
		return CheckFail
	}
}

// job reads a build's tasks as steps and its jobs' logs, which Azure
// Pipelines writes in the same ##[...] format as GitHub Actions.
func (a azureForge) job(ctx context.Context, workspace Workspace, check Check) (Job, error) {
	const op = "pullrequest.job"
	build := a.projectURL(workspace, "/_apis/build/builds/"+strconv.FormatInt(check.RunID, 10))
	var timeline struct {
		Records []azureRecord `json:"records"`
	}
	if err := a.get(ctx, build+"/timeline?"+azureAPIVersion, &timeline); err != nil {
		return Job{}, apiFailure(ctx, op, check.Link, "read the build timeline", err)
	}
	var jobs []azureRecord
	tasks := make(map[string][]azureRecord)
	for _, record := range timeline.Records {
		switch record.Type {
		case "Job":
			jobs = append(jobs, record)
		case "Task":
			tasks[record.ParentID] = append(tasks[record.ParentID], record)
		}
	}
	slices.SortStableFunc(jobs, func(x, y azureRecord) int {
		if x.StartTime.IsZero() != y.StartTime.IsZero() {
			if x.StartTime.IsZero() {
				return 1
			}
			return -1
		}
		if compared := x.StartTime.Compare(y.StartTime); compared != 0 {
			return compared
		}
		return x.Order - y.Order
	})

	job := Job{Name: check.Name, State: check.State}
	states := make([]CheckState, 0, len(jobs))
	var log strings.Builder
	var logErr error
	for _, record := range jobs {
		states = append(states, azureRecordState(record.State, record.Result))
		steps := tasks[record.ID]
		slices.SortStableFunc(steps, func(x, y azureRecord) int { return x.Order - y.Order })
		for _, step := range steps {
			name := cleanLine(step.Name)
			if len(jobs) > 1 {
				name = cleanLine(record.Name) + " › " + name
			}
			job.Steps = append(job.Steps, Step{
				Number:      len(job.Steps) + 1,
				Name:        name,
				State:       azureRecordState(step.State, step.Result),
				StartedAt:   step.StartTime,
				CompletedAt: step.FinishTime,
			})
		}
		if record.Log == nil {
			continue
		}
		text, err := a.request(ctx, http.MethodGet, build+"/logs/"+strconv.Itoa(record.Log.ID)+"?"+azureAPIVersion, "text/plain", nil)
		if err != nil {
			logErr = err
			continue
		}
		if len(jobs) > 1 {
			log.WriteString("##[group]Job: " + cleanLine(record.Name) + "\n")
		}
		log.Write(text)
		if len(text) > 0 && text[len(text)-1] != '\n' {
			log.WriteString("\n")
		}
	}
	if len(states) > 0 {
		job.State = azureBuildState(states)
	}
	if log.Len() > 0 {
		job.Log = cleanLog([]byte(log.String()))
	} else if logErr != nil {
		job.LogError = "The log is not available yet: " + firstLine(logErr)
	} else {
		job.LogError = "The log is not available until a job finishes."
	}
	return job, nil
}

func azureBuildState(states []CheckState) CheckState {
	for _, state := range []CheckState{CheckPending, CheckFail, CheckCancelled, CheckNeutral, CheckPass} {
		if slices.Contains(states, state) {
			return state
		}
	}
	return CheckSkipped
}
