package pullrequest

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moutansos/op/internal/domain"
)

// fakeAzure answers "METHOD /path?query" routes like fakeGitea. queued routes
// are answered in order before falling back to routes.
type fakeAzure struct {
	*httptest.Server
	routes   map[string]route
	queued   map[string][]route
	requests []string
	bodies   map[string]string
}

func newFakeAzure(t *testing.T, routes map[string]route) *fakeAzure {
	t.Helper()
	fake := &fakeAzure{routes: routes, queued: make(map[string][]route), bodies: make(map[string]string)}
	fake.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.RequestURI()
		fake.requests = append(fake.requests, key)
		if r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("X-TFS-FedAuthRedirect") != "Suppress" {
			w.WriteHeader(http.StatusNonAuthoritativeInfo)
			_, _ = w.Write([]byte("<html>Sign in</html>"))
			return
		}
		body, _ := io.ReadAll(r.Body)
		fake.bodies[key] = string(body)
		answer, ok := fake.routes[key]
		if queue := fake.queued[key]; len(queue) > 0 {
			answer, ok, fake.queued[key] = queue[0], true, queue[1:]
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no route for ` + key + `"}`))
			return
		}
		if answer.status == 0 {
			answer.status = http.StatusOK
		}
		w.WriteHeader(answer.status)
		_, _ = w.Write([]byte(answer.body))
	}))
	t.Cleanup(fake.Close)
	return fake
}

func (f *fakeAzure) client(runner *fakeRunner) *Client {
	return NewWithDependencies("/repos/web", Dependencies{
		Runner:   runner,
		LookPath: allowAll,
		HTTP:     f.Server.Client(),
		AzureLogin: func(_ context.Context, organization string) (AzureLogin, error) {
			return AzureLogin{URL: f.URL + "/" + organization, Authorization: "Bearer secret"}, nil
		},
	})
}

func (f *fakeAzure) requested(prefix string) bool {
	for _, request := range f.requests {
		if strings.HasPrefix(request, prefix) {
			return true
		}
	}
	return false
}

var azureWorkspace = Workspace{Directory: "/repos/web", Branch: "main", Remote: "origin", Host: "dev.azure.com", Repo: "acme/My Project/web", Forge: ForgeAzureDevOps}

const (
	azureRepoAPI      = "/acme/My%20Project/_apis/git/repositories/web"
	azurePullsList    = "GET " + azureRepoAPI + "/pullrequests?searchCriteria.status=active&$top=100&api-version=7.1"
	azurePull9        = "GET " + azureRepoAPI + "/pullrequests/9?api-version=7.1"
	azurePatch9       = "PATCH " + azureRepoAPI + "/pullrequests/9?api-version=7.1"
	azureEvaluations9 = "GET /acme/My%20Project/_apis/policy/evaluations?artifactId=vstfs%3A%2F%2F%2FCodeReview%2FCodeReviewId%2Fproj-1%2F9&api-version=7.1-preview.1"
	azureStatuses9    = "GET " + azureRepoAPI + "/pullRequests/9/statuses?api-version=7.1"
	azureRefsFeature  = "GET " + azureRepoAPI + "/refs?filter=heads%2Ffeature&api-version=7.1"
	azureNoStatuses   = `{"count": 0, "value": []}`
)

func azurePullJSON(status, mergeStatus, source string) string {
	return `{"pullRequestId": 9, "title": "Add search", "description": "Body", "status": "` + status + `", "isDraft": false,
		"mergeStatus": "` + mergeStatus + `", "createdBy": {"displayName": "Ben B"},
		"sourceRefName": "refs/heads/feature", "targetRefName": "refs/heads/main",
		"lastMergeSourceCommit": {"commitId": "` + source + `"}, "lastMergeTargetCommit": {"commitId": "base1"}, "lastMergeCommit": {"commitId": "merge1"},
		"reviewers": [{"displayName": "Ann", "vote": 10, "isRequired": true}, {"displayName": "Bo", "vote": 0}],
		"repository": {"project": {"id": "proj-1"}}}`
}

func azureEvaluations(buildStatus string) string {
	return `{"count": 3, "value": [
		{"status": "` + buildStatus + `", "configuration": {"isBlocking": true, "isEnabled": true, "type": {"displayName": "Build"}, "settings": {"buildDefinitionId": 4, "displayName": "CI"}},
		 "context": {"buildId": 77, "buildDefinitionName": "web-ci"}, "startedDate": "2026-11-30T10:00:00Z", "completedDate": "2026-11-30T10:05:00Z"},
		{"status": "approved", "configuration": {"isBlocking": true, "isEnabled": true, "type": {"displayName": "Minimum number of reviewers"}, "settings": {"minimumApproverCount": 1}}},
		{"status": "approved", "configuration": {"isBlocking": true, "isEnabled": true, "type": {"displayName": "Require a merge strategy"}, "settings": {"allowSquash": true, "allowNoFastForward": false}}}
	]}`
}

func TestParseRemoteURLAzureDevOps(t *testing.T) {
	cases := []struct {
		raw, host, repo string
		ok              bool
	}{
		{"https://acme@dev.azure.com/acme/My%20Project/_git/web", "dev.azure.com", "acme/My Project/web", true},
		{"https://dev.azure.com/acme/_git/web", "dev.azure.com", "acme/web/web", true},
		{"https://dev.azure.com/acme/Proj/_git/_optimized/web", "dev.azure.com", "acme/Proj/web", true},
		{"git@ssh.dev.azure.com:v3/acme/My%20Project/web", "ssh.dev.azure.com", "acme/My Project/web", true},
		{"acme@vs-ssh.visualstudio.com:v3/acme/Proj/web", "vs-ssh.visualstudio.com", "acme/Proj/web", true},
		{"https://acme.visualstudio.com/DefaultCollection/Proj/_git/web", "acme.visualstudio.com", "acme/Proj/web", true},
		{"https://acme.visualstudio.com/Proj/_git/web", "acme.visualstudio.com", "acme/Proj/web", true},
		{"https://dev.azure.com/acme/Proj/web", "", "", false},
		{"git@ssh.dev.azure.com:v3/acme/web", "", "", false},
	}
	for _, tc := range cases {
		host, repo, ok := ParseRemoteURL(tc.raw)
		if host != tc.host || repo != tc.repo || ok != tc.ok {
			t.Errorf("ParseRemoteURL(%q) = %q, %q, %v; want %q, %q, %v", tc.raw, host, repo, ok, tc.host, tc.repo, tc.ok)
		}
	}
	for _, host := range []string{"dev.azure.com", "ssh.dev.azure.com", "acme.visualstudio.com", "vs-ssh.visualstudio.com"} {
		if DetectForge(host) != ForgeAzureDevOps {
			t.Errorf("DetectForge(%q) did not detect Azure DevOps", host)
		}
	}
	if azureWorkspace.Ref(9) != "!9" || (Workspace{Forge: ForgeGitHub}).Ref(9) != "#9" {
		t.Error("pull request refs do not follow the forge")
	}
}

func TestAzureLoginPrefersTokenEnvironmentThenCachesAzToken(t *testing.T) {
	t.Setenv("AZURE_DEVOPS_EXT_PAT", "pat")
	login, err := NewWithRunner("/repos/web", &fakeRunner{}, allowAll).loadAzureLogin(context.Background(), "acme")
	if err != nil || login.URL != "https://dev.azure.com/acme" || login.Authorization != "Basic "+base64.StdEncoding.EncodeToString([]byte(":pat")) {
		t.Fatalf("PAT login = %+v, %v", login, err)
	}

	t.Setenv("AZURE_DEVOPS_EXT_PAT", "")
	const azCmd = "az account get-access-token --resource " + azureDevOpsResource + " --output json"
	expires := strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
	runner := &fakeRunner{responses: map[string]response{azCmd: {output: `{"accessToken": "tok", "expires_on": ` + expires + `, "tokenType": "Bearer"}`}}}
	client := NewWithRunner("/repos/web", runner, allowAll)
	for range 2 {
		if login, err = client.loadAzureLogin(context.Background(), "acme"); err != nil || login.Authorization != "Bearer tok" {
			t.Fatalf("az login = %+v, %v", login, err)
		}
	}
	if len(runner.calls) != 1 {
		t.Fatalf("az calls = %q, want the token cached", runner.calls)
	}

	missing := NewWithRunner("/repos/web", &fakeRunner{}, func(string) (string, error) { return "", exec.ErrNotFound })
	if _, err := missing.loadAzureLogin(context.Background(), "acme"); domain.CodeOf(err) != domain.ErrorCodeDependency || !strings.Contains(err.Error(), "AZURE_DEVOPS_EXT_PAT") {
		t.Fatalf("missing az error = %v", err)
	}
}

func TestLoadAzureListsPullRequests(t *testing.T) {
	responses := gitWorkspace("https://acme@dev.azure.com/acme/My%20Project/_git/web", cleanFeature)
	long := strings.Repeat("x", 400)
	azure := newFakeAzure(t, map[string]route{
		azurePullsList: {body: `{"count": 2, "value": [
			{"pullRequestId": 9, "title": "Add search", "description": "` + long + `", "status": "active", "isDraft": true, "mergeStatus": "conflicts",
			 "createdBy": {"displayName": "Ben B"}, "sourceRefName": "refs/heads/feature", "targetRefName": "refs/heads/main",
			 "lastMergeSourceCommit": {"commitId": "abc123"},
			 "reviewers": [{"displayName": "Ann", "vote": -5}, {"displayName": "Cy", "vote": 10}]},
			{"pullRequestId": 10, "title": "From a fork", "status": "active", "mergeStatus": "succeeded", "createdBy": {"displayName": "Dee"},
			 "sourceRefName": "refs/heads/feature", "targetRefName": "refs/heads/main", "forkSource": {"name": "refs/heads/feature"},
			 "reviewers": [{"displayName": "Ann", "vote": 0, "isRequired": true}]}
		]}`},
		azurePull9: {body: `{"pullRequestId": 9, "description": "` + long + ` and the rest"}`},
	})
	snapshot, err := azure.client(&fakeRunner{responses: responses}).Load(context.Background())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if snapshot.Workspace.Forge != ForgeAzureDevOps || snapshot.Workspace.Repo != "acme/My Project/web" || snapshot.Current != 0 || len(snapshot.PullRequests) != 2 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	own, fork := snapshot.PullRequests[0], snapshot.PullRequests[1]
	if own.State != "active" || own.Author != "Ben B" || own.HeadBranch != "feature" || own.BaseBranch != "main" || own.HeadCommit != "abc123" ||
		!own.Draft || own.Mergeable != "conflicts" || own.ReviewDecision != "waiting for author" || !own.RequiredChecks ||
		own.URL != azure.URL+"/acme/My%20Project/_git/web/pullrequest/9" || !strings.HasSuffix(own.Body, "and the rest") {
		t.Fatalf("own = %+v", own)
	}
	if !fork.CrossRepository || fork.ReviewDecision != "review required" || fork.Mergeable != "mergeable" {
		t.Fatalf("fork = %+v", fork)
	}
}

func TestAzureChecksReportBranchPoliciesStatusesReviewersAndConflicts(t *testing.T) {
	azure := newFakeAzure(t, map[string]route{
		azurePull9: {body: strings.Replace(azurePullJSON("active", "conflicts", "abc123"), `"vote": 10, "isRequired": true`, `"vote": 0, "isRequired": true`, 1)},
		azureEvaluations9: {body: `{"value": [
			{"status": "running", "configuration": {"isBlocking": true, "isEnabled": true, "type": {"displayName": "Build"}, "settings": {"buildDefinitionId": 4}},
			 "context": {"buildId": 77, "buildDefinitionName": "web-ci"}},
			{"status": "rejected", "configuration": {"isBlocking": false, "isEnabled": true, "type": {"displayName": "Comment requirements"}, "settings": {}}},
			{"status": "approved", "configuration": {"isBlocking": true, "isEnabled": true, "type": {"displayName": "Status"}, "settings": {"statusGenre": "sonar", "statusName": "quality", "defaultDisplayName": "Quality gate"}}},
			{"status": "rejected", "configuration": {"isBlocking": true, "isEnabled": false, "type": {"displayName": "Work item linking"}, "settings": {}}},
			{"status": "approved", "configuration": {"isBlocking": true, "isEnabled": true, "type": {"displayName": "Require a merge strategy"}, "settings": {"useSquashMerge": true}}}
		]}`},
		azureStatuses9: {body: `{"value": [
			{"id": 1, "state": "pending", "context": {"genre": "lint", "name": "eslint"}},
			{"id": 2, "state": "succeeded", "description": "clean", "targetUrl": "https://lint.example/2", "context": {"genre": "lint", "name": "eslint"}},
			{"id": 3, "state": "failed", "context": {"genre": "sonar", "name": "quality"}}
		]}`},
	})
	checks, err := azure.client(&fakeRunner{}).Checks(context.Background(), azureWorkspace, PullRequest{Number: 9, HeadCommit: "abc123"})
	if err != nil {
		t.Fatalf("checks: %v", err)
	}
	byName := make(map[string]Check)
	for _, check := range checks {
		byName[check.Name] = check
	}
	if len(checks) != 6 {
		t.Fatalf("checks = %+v", checks)
	}
	build := byName["web-ci"]
	if build.State != CheckPending || !build.Required || build.Workflow != "Required" || !build.HasJob || build.RunID != 77 || build.Link != azure.URL+"/acme/My%20Project/_build/results?buildId=77" {
		t.Fatalf("build = %+v", build)
	}
	if comments := byName["Comment requirements"]; comments.State != CheckFail || comments.Required || comments.Workflow != "Optional" {
		t.Fatalf("comments = %+v", comments)
	}
	if quality := byName["Quality gate"]; quality.State != CheckPass || !quality.Required {
		t.Fatalf("quality = %+v", quality)
	}
	if lint := byName["lint/eslint"]; lint.State != CheckPass || lint.Required || lint.Description != "clean" {
		t.Fatalf("lint = %+v, want the newest status", lint)
	}
	if ann := byName["Approval from Ann"]; ann.State != CheckPending || !ann.Required || ann.Description != "no vote" {
		t.Fatalf("required reviewer = %+v", ann)
	}
	if conflicts := byName["Merge conflicts"]; conflicts.State != CheckFail || !conflicts.Required {
		t.Fatalf("conflicts = %+v", conflicts)
	}
	if checks[0].State != CheckFail {
		t.Fatalf("checks are not sorted failures first: %+v", checks)
	}
	if blocking := Blocking(checks); len(blocking) != 3 {
		t.Fatalf("blocking = %+v, want the build, the reviewer, and the conflicts", blocking)
	}
}

func azureMergeRunner() *fakeRunner {
	return &fakeRunner{responses: map[string]response{
		statusCmd: {output: cleanMain},
		"git show-ref --verify --quiet refs/heads/feature":       {},
		"git merge-base --is-ancestor refs/heads/feature abc123": {},
		"git pull --ff-only":    {},
		"git branch -D feature": {},
	}}
}

func squashRequest() MergeRequest {
	return MergeRequest{Number: 9, HeadBranch: "feature", BaseBranch: "main", Method: MergeMethodSquash, DeleteBranch: true, HeadCommit: "abc123"}
}

func TestAzureMergeRefusesUntilBranchPoliciesPass(t *testing.T) {
	cases := []struct {
		name        string
		pull        string
		evaluations string
		request     func(MergeRequest) MergeRequest
		want        string
	}{
		{
			name:        "failed build",
			pull:        azurePullJSON("active", "succeeded", "abc123"),
			evaluations: azureEvaluations("rejected"),
			want:        "!9 can't be completed: CI (failed)",
		},
		{
			name:        "running build",
			pull:        azurePullJSON("active", "succeeded", "abc123"),
			evaluations: azureEvaluations("running"),
			want:        "CI (pending)",
		},
		{
			name:        "required reviewer",
			pull:        strings.Replace(azurePullJSON("active", "succeeded", "abc123"), `"vote": 10, "isRequired": true`, `"vote": -10, "isRequired": true`, 1),
			evaluations: azureEvaluations("approved"),
			want:        "Approval from Ann (failed: rejected)",
		},
		{
			name:        "conflicts",
			pull:        azurePullJSON("active", "conflicts", "abc123"),
			evaluations: azureEvaluations("approved"),
			want:        "Merge conflicts (failed: resolve them before completing)",
		},
		{
			name:        "draft",
			pull:        strings.Replace(azurePullJSON("active", "succeeded", "abc123"), `"isDraft": false`, `"isDraft": true`, 1),
			evaluations: azureEvaluations("approved"),
			want:        "it is a draft",
		},
		{
			name:        "merge strategy",
			pull:        azurePullJSON("active", "succeeded", "abc123"),
			evaluations: azureEvaluations("approved"),
			request:     func(r MergeRequest) MergeRequest { r.Method = MergeMethodMerge; return r },
			want:        "the branch policy on main does not allow Merge (no fast forward); it allows Squash commit",
		},
		{
			name:        "new commits",
			pull:        azurePullJSON("active", "succeeded", "def456"),
			evaluations: azureEvaluations("approved"),
			want:        "!9 has new commits since it was shown",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			azure := newFakeAzure(t, map[string]route{
				azurePull9:        {body: tc.pull},
				azureEvaluations9: {body: tc.evaluations},
				azureStatuses9:    {body: azureNoStatuses},
			})
			request := squashRequest()
			if tc.request != nil {
				request = tc.request(request)
			}
			runner := azureMergeRunner()
			_, err := azure.client(runner).Merge(context.Background(), azureWorkspace, request)
			if err == nil || !strings.Contains(err.Error(), tc.want) || domain.CodeOf(err) != domain.ErrorCodeConflict {
				t.Fatalf("err = %v, want a conflict containing %q", err, tc.want)
			}
			if azure.requested("PATCH ") || runner.called("git pull --ff-only") {
				t.Fatalf("a refused merge still completed: requests = %q, calls = %q", azure.requests, runner.calls)
			}
		})
	}
}

func TestAzureMergeCompletesPinnedWithoutBypassingPolicies(t *testing.T) {
	defer func(waits []time.Duration) { azureCompletionWaits = waits }(azureCompletionWaits)
	azureCompletionWaits = []time.Duration{time.Millisecond}
	azure := newFakeAzure(t, map[string]route{
		azureEvaluations9: {body: azureEvaluations("approved")},
		azureStatuses9:    {body: azureNoStatuses},
		azurePatch9:       {body: azurePullJSON("active", "succeeded", "abc123")},
		azureRefsFeature:  {body: `{"value": [{"name": "refs/heads/feature-2"}]}`},
	})
	azure.queued[azurePull9] = []route{{body: azurePullJSON("active", "succeeded", "abc123")}, {body: azurePullJSON("completed", "succeeded", "abc123")}}
	runner := azureMergeRunner()
	result, err := azure.client(runner).Merge(context.Background(), azureWorkspace, squashRequest())
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	steps := strings.Join(result.Steps, " ")
	if !strings.Contains(steps, "Squash-merged !9 into main.") || !strings.Contains(steps, "Deleted remote branch feature.") || len(result.Warnings) != 0 {
		t.Fatalf("result = %+v", result)
	}
	if runner.called("git push origin --delete refs/heads/feature") || !runner.called("git branch -D feature") {
		t.Fatalf("calls = %q, want Azure DevOps to delete the remote branch", runner.calls)
	}
	if env := runner.envs["git pull --ff-only"]; len(env) != 3 || env[2] != "GIT_CONFIG_VALUE_0=Authorization: Bearer secret" {
		t.Fatalf("pull env = %q, want the API credentials", env)
	}
	var body struct {
		Status                string `json:"status"`
		LastMergeSourceCommit struct {
			CommitID string `json:"commitId"`
		} `json:"lastMergeSourceCommit"`
		CompletionOptions map[string]any `json:"completionOptions"`
	}
	if err := json.Unmarshal([]byte(azure.bodies[azurePatch9]), &body); err != nil {
		t.Fatal(err)
	}
	options := body.CompletionOptions
	if body.Status != "completed" || body.LastMergeSourceCommit.CommitID != "abc123" || options["mergeStrategy"] != "squash" || options["deleteSourceBranch"] != true || options["bypassPolicy"] != false {
		t.Fatalf("PATCH body = %s", azure.bodies[azurePatch9])
	}
}

func TestAzureMergeLeavesCheckoutAloneWhileCompletionIsQueued(t *testing.T) {
	defer func(waits []time.Duration) { azureCompletionWaits = waits }(azureCompletionWaits)
	azureCompletionWaits = []time.Duration{time.Millisecond, time.Millisecond}
	azure := newFakeAzure(t, map[string]route{
		azurePull9:        {body: azurePullJSON("active", "succeeded", "abc123")},
		azureEvaluations9: {body: azureEvaluations("approved")},
		azureStatuses9:    {body: azureNoStatuses},
		azurePatch9:       {body: azurePullJSON("active", "succeeded", "abc123")},
	})
	runner := azureMergeRunner()
	result, err := azure.client(runner).Merge(context.Background(), azureWorkspace, squashRequest())
	if err != nil || !strings.Contains(strings.Join(result.Steps, " "), "accepted !9 but has not merged it yet") || runner.called("git pull --ff-only") {
		t.Fatalf("err = %v, result = %+v, calls = %q", err, result, runner.calls)
	}
}

func TestAzureMergeReportsRejectedCredentials(t *testing.T) {
	azure := newFakeAzure(t, nil)
	client := NewWithDependencies("/repos/web", Dependencies{
		Runner: azureMergeRunner(), LookPath: allowAll, HTTP: azure.Server.Client(),
		AzureLogin: func(context.Context, string) (AzureLogin, error) {
			return AzureLogin{URL: azure.URL + "/acme", Authorization: "Bearer stale"}, nil
		},
	})
	if _, err := client.List(context.Background(), azureWorkspace); domain.CodeOf(err) != domain.ErrorCodeUnauthorized {
		t.Fatalf("err = %v, want unauthorized for a 203 sign-in page", err)
	}
}

func TestAzureDiffFetchesMergePreview(t *testing.T) {
	azure := newFakeAzure(t, map[string]route{azurePull9: {body: azurePullJSON("active", "succeeded", "abc123")}})
	const diffCmd = "git diff --no-color --no-ext-diff --no-textconv --src-prefix=a/ --dst-prefix=b/ -M base1 merge1"
	fetchCmd := "git fetch --no-tags --no-write-fetch-head " + azure.URL + "/acme/My%20Project/_git/web refs/pull/9/merge"
	runner := &fakeRunner{
		queued: map[string][]response{"git cat-file -e base1^{commit}": {failed("missing")}},
		responses: map[string]response{
			"git cat-file -e base1^{commit}":  {},
			"git cat-file -e merge1^{commit}": {},
			fetchCmd:                          {},
			diffCmd:                           {output: "diff --git a/app.go b/app.go\n--- a/app.go\n+++ b/app.go\n@@ -1 +1 @@\n-old\n+new\n"},
		},
	}
	files, err := azure.client(runner).Diff(context.Background(), azureWorkspace, PullRequest{Number: 9})
	if err != nil || len(files) != 1 || files[0].Path != "app.go" || files[0].Additions != 1 {
		t.Fatalf("files = %+v, err = %v, calls = %q", files, err, runner.calls)
	}
	want := []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http." + azure.URL + "/acme/.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Bearer secret"}
	if !runner.called(fetchCmd) || !slices.Equal(runner.envs[fetchCmd], want) {
		t.Fatalf("calls = %q, envs = %q; want the merge preview fetched with the API credentials", runner.calls, runner.envs)
	}
	if strings.Contains(fetchCmd, "secret") {
		t.Fatal("the token is in the fetch arguments")
	}
}

func TestAzureJobReadsBuildTimelineAndLog(t *testing.T) {
	const build = "GET /acme/My%20Project/_apis/build/builds/77"
	azure := newFakeAzure(t, map[string]route{
		build + "/timeline?api-version=7.1": {body: `{"records": [
			{"id": "j1", "type": "Job", "name": "Build", "order": 1, "state": "completed", "result": "failed", "log": {"id": 5}},
			{"id": "t2", "parentId": "j1", "type": "Task", "name": "Test", "order": 2, "state": "completed", "result": "failed"},
			{"id": "t1", "parentId": "j1", "type": "Task", "name": "Checkout", "order": 1, "state": "completed", "result": "succeeded"},
			{"id": "s1", "type": "Stage", "name": "CI", "state": "completed", "result": "failed"}
		]}`},
		build + "/logs/5?api-version=7.1": {body: "2026-11-30T10:00:00.1234567Z ##[section]Starting: Test\n2026-11-30T10:00:01.1234567Z ##[error]Tests failed\n"},
	})
	job, err := azure.client(&fakeRunner{}).Job(context.Background(), azureWorkspace, Check{Name: "web-ci", HasJob: true, RunID: 77})
	if err != nil {
		t.Fatalf("job: %v", err)
	}
	if job.State != CheckFail || len(job.Steps) != 2 || job.Steps[0].Name != "Checkout" || job.Steps[1].State != CheckFail {
		t.Fatalf("job = %+v", job)
	}
	if !strings.Contains(job.Log, "##[section]Starting: Test") || !strings.Contains(job.Log, "##[error]Tests failed") {
		t.Fatalf("log = %q", job.Log)
	}
}
