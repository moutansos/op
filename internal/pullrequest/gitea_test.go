package pullrequest

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/moutansos/op/internal/domain"
)

type route struct {
	status   int
	body     string
	location string
}

// fakeGitea answers "METHOD /api/v1/path?query" routes and records requests.
type fakeGitea struct {
	*httptest.Server
	routes   map[string]route
	requests []string
	bodies   map[string]string
}

func newFakeGitea(t *testing.T, routes map[string]route) *fakeGitea {
	t.Helper()
	fake := &fakeGitea{routes: routes, bodies: make(map[string]string)}
	fake.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + r.URL.RequestURI()
		fake.requests = append(fake.requests, key)
		if r.Header.Get("Authorization") != "token secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		body, _ := io.ReadAll(r.Body)
		fake.bodies[key] = string(body)
		answer, ok := fake.routes[key]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"message":"no route for ` + key + `"}`))
			return
		}
		if answer.status == 0 {
			answer.status = http.StatusOK
		}
		if answer.location != "" {
			w.Header().Set("Location", answer.location)
		}
		w.WriteHeader(answer.status)
		_, _ = w.Write([]byte(answer.body))
	}))
	t.Cleanup(fake.Close)
	return fake
}

func (f *fakeGitea) client(runner *fakeRunner) *Client {
	return NewWithDependencies("/repos/agents", Dependencies{
		Runner:   runner,
		LookPath: allowAll,
		HTTP:     f.Server.Client(),
		GiteaLogin: func(host string) (GiteaLogin, error) {
			return GiteaLogin{URL: f.URL, Token: "secret"}, nil
		},
	})
}

var giteaWorkspace = Workspace{Directory: "/repos/agents", Branch: "main", Remote: "origin", Host: "code.msyke.dev", Repo: "mSyke/agents", Forge: ForgeGitea}

const (
	giteaPullsPage  = "GET /api/v1/repos/mSyke/agents/pulls?state=open&limit=50&page=1"
	giteaPullsPage2 = "GET /api/v1/repos/mSyke/agents/pulls?state=open&limit=50&page=2"
)

func TestLoadGiteaListsPullRequestsOverAPI(t *testing.T) {
	responses := gitWorkspace("https://code.msyke.dev/mSyke/agents.git", cleanFeature)
	responses["gh auth status --hostname code.msyke.dev"] = failed("not logged in")
	gitea := newFakeGitea(t, map[string]route{giteaPullsPage2: {body: `[]`}, giteaPullsPage: {body: `[
		{"number": 4, "title": "Add thing", "body": "Body", "state": "open", "draft": true, "mergeable": false,
		 "html_url": "https://code.msyke.dev/mSyke/agents/pulls/4", "user": {"login": "mSyke"},
		 "head": {"ref": "feature", "label": "feature", "sha": "abc123", "repo": {"full_name": "mSyke/agents"}},
		 "base": {"ref": "main", "repo": {"full_name": "mSyke/agents"}}, "updated_at": "2026-11-25T00:13:36Z"},
		{"number": 5, "title": "From a fork", "state": "open", "mergeable": true, "user": {"login": "other"},
		 "head": {"ref": "refs/pull/5/head", "label": "other:feature", "sha": "def456", "repo": {"full_name": "other/agents"}},
		 "base": {"ref": "main", "repo": {"full_name": "mSyke/agents"}}}
	]`}})
	snapshot, err := gitea.client(&fakeRunner{responses: responses}).Load(context.Background())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if snapshot.Workspace.Forge != ForgeGitea || snapshot.Current != 0 || len(snapshot.PullRequests) != 2 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	own, fork := snapshot.PullRequests[0], snapshot.PullRequests[1]
	if own.HeadCommit != "abc123" || !own.Draft || own.CrossRepository || own.Mergeable != "not mergeable" || own.Author != "mSyke" || own.UpdatedAt.IsZero() {
		t.Fatalf("own = %+v", own)
	}
	if fork.HeadBranch != "feature" || !fork.CrossRepository || fork.Mergeable != "mergeable" {
		t.Fatalf("fork = %+v", fork)
	}
}

func TestGiteaMergePinsHeadAndConfirmsMerged(t *testing.T) {
	gitea := newFakeGitea(t, map[string]route{
		"POST /api/v1/repos/mSyke/agents/pulls/4/merge": {},
		"GET /api/v1/repos/mSyke/agents/pulls/4":        {body: `{"number": 4, "merged": true}`},
	})
	runner := &fakeRunner{responses: map[string]response{
		statusCmd: {output: cleanMain},
		"git show-ref --verify --quiet refs/heads/feature":       {},
		"git merge-base --is-ancestor refs/heads/feature abc123": {},
		"git push origin --delete refs/heads/feature":            {},
		"git pull --ff-only":    {},
		"git branch -D feature": {},
	}}
	result, err := gitea.client(runner).Merge(context.Background(), giteaWorkspace, MergeRequest{
		Number: 4, HeadBranch: "feature", BaseBranch: "main", Method: MergeMethodSquash, DeleteBranch: true, HeadCommit: "abc123",
	})
	if err != nil || len(result.Warnings) != 0 || !runner.called("git branch -D feature") {
		t.Fatalf("err = %v, result = %+v, calls = %q", err, result, runner.calls)
	}
	var body map[string]string
	if err := json.Unmarshal([]byte(gitea.bodies["POST /api/v1/repos/mSyke/agents/pulls/4/merge"]), &body); err != nil {
		t.Fatal(err)
	}
	if body["Do"] != "squash" || body["head_commit_id"] != "abc123" {
		t.Fatalf("merge body = %v", body)
	}
}

func TestGiteaMergeReportsConflictAndUnmergedState(t *testing.T) {
	gitea := newFakeGitea(t, map[string]route{
		"POST /api/v1/repos/mSyke/agents/pulls/4/merge": {status: http.StatusMethodNotAllowed, body: `{"message":"Please try again later"}`},
	})
	runner := &fakeRunner{responses: map[string]response{statusCmd: {output: cleanMain}, "git show-ref --verify --quiet refs/heads/feature": failed("")}}
	request := MergeRequest{Number: 4, HeadBranch: "feature", BaseBranch: "main", Method: MergeMethodMerge}
	_, err := gitea.client(runner).Merge(context.Background(), giteaWorkspace, request)
	if !domain.IsCode(err, domain.ErrorCodeConflict) || !strings.Contains(err.Error(), "Please try again later") {
		t.Fatalf("err = %v", err)
	}

	gitea.routes["POST /api/v1/repos/mSyke/agents/pulls/4/merge"] = route{}
	gitea.routes["GET /api/v1/repos/mSyke/agents/pulls/4"] = route{body: `{"merged": false}`}
	result, err := gitea.client(runner).Merge(context.Background(), giteaWorkspace, request)
	if err != nil || !strings.Contains(strings.Join(result.Steps, " "), "not merged it yet") || runner.called("git pull --ff-only") {
		t.Fatalf("err = %v, result = %+v", err, result)
	}
}

func TestGiteaChecksJobAndDiff(t *testing.T) {
	gitea := newFakeGitea(t, map[string]route{
		"GET /api/v1/repos/mSyke/agents/commits/abc123/status?limit=50&page=1": {body: `{"state": "failure", "statuses": [
			{"context": "PR Gates / build (pull_request)", "status": "success", "target_url": "/mSyke/agents/actions/runs/7/jobs/11", "description": "Successful in 9m1s"},
			{"context": "PR Gates / test (pull_request)", "status": "failure", "target_url": "/mSyke/agents/actions/runs/7/jobs/12", "description": "Failing after 2m"},
			{"context": "deploy", "status": "pending", "target_url": "https://ci.example.com/x"},
			{"context": "PR Gates / lint (pull_request)", "status": "skipped", "target_url": "/mSyke/agents/actions/runs/7/jobs/13"}
		]}`},
		"GET /api/v1/repos/mSyke/agents/commits/abc123/status?limit=50&page=2": {body: `{"statuses": []}`},
		"GET /api/v1/repos/mSyke/agents/actions/runs/7/jobs?limit=50":          {body: `{"jobs": [{"id": 11}, {"id": 12}, {"id": 13}]}`},
		"GET /api/v1/repos/mSyke/agents/actions/jobs/12": {body: `{"name": "test", "status": "completed", "conclusion": "failure", "steps": [
			{"number": 0, "name": "Checkout", "status": "completed", "conclusion": "success"},
			{"number": 1, "name": "Run tests", "status": "completed", "conclusion": "failure"}
		]}`},
		"GET /api/v1/repos/mSyke/agents/actions/jobs/12/logs": {body: "2026-11-19T06:48:20.27Z \x1b[31mFAIL\x1b[0m thing\n"},
		"GET /api/v1/repos/mSyke/agents/pulls/4.diff":         {body: "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,2 +1,2 @@\n-old\n+new\n same\n"},
	})
	client := gitea.client(&fakeRunner{})
	pull := PullRequest{Number: 4, HeadCommit: "abc123"}
	checks, err := client.Checks(context.Background(), giteaWorkspace, pull)
	if err != nil || len(checks) != 4 {
		t.Fatalf("checks = %+v, err = %v", checks, err)
	}
	first := checks[0]
	if first.State != CheckFail || first.Name != "test (pull_request)" || first.Workflow != "PR Gates" || !first.HasJob || first.RunID != 7 || first.JobID != 12 || first.Link != gitea.URL+"/mSyke/agents/actions/runs/7/jobs/12" {
		t.Fatalf("first check = %+v", first)
	}
	if checks[1].State != CheckPending || checks[1].HasJob || checks[2].State != CheckPass || checks[3].State != CheckSkipped {
		t.Fatalf("order = %+v", checks)
	}

	job, err := client.Job(context.Background(), giteaWorkspace, first)
	if err != nil || job.State != CheckFail || len(job.Steps) != 2 || job.Steps[1].State != CheckFail {
		t.Fatalf("job = %+v, err = %v", job, err)
	}
	if job.Log != "2026-11-19T06:48:20.27Z FAIL thing\n" {
		t.Fatalf("log = %q", job.Log)
	}

	files, err := client.Diff(context.Background(), giteaWorkspace, pull)
	if err != nil || len(files) != 1 || files[0].Additions != 1 || files[0].Deletions != 1 {
		t.Fatalf("files = %+v, err = %v", files, err)
	}
}

func TestGiteaJobWithoutLogKeepsSteps(t *testing.T) {
	gitea := newFakeGitea(t, map[string]route{
		"GET /api/v1/repos/mSyke/agents/actions/runs/7/jobs?limit=50": {body: `{"jobs": [{"id": 12}]}`},
		"GET /api/v1/repos/mSyke/agents/actions/jobs/12":              {body: `{"name": "test", "status": "in_progress", "steps": []}`},
	})
	job, err := gitea.client(&fakeRunner{}).Job(context.Background(), giteaWorkspace, Check{HasJob: true, RunID: 7, JobID: 12})
	if err != nil || job.State != CheckPending || !strings.Contains(job.LogError, "not available") {
		t.Fatalf("job = %+v, err = %v", job, err)
	}
	if _, err := gitea.client(&fakeRunner{}).Job(context.Background(), giteaWorkspace, Check{}); !domain.IsCode(err, domain.ErrorCodeInvalidArgument) {
		t.Fatalf("external check err = %v", err)
	}
}

func TestGiteaUnauthorizedIsTyped(t *testing.T) {
	gitea := newFakeGitea(t, nil)
	client := NewWithDependencies("/repos/agents", Dependencies{
		Runner: &fakeRunner{}, LookPath: allowAll, HTTP: gitea.Server.Client(),
		GiteaLogin: func(string) (GiteaLogin, error) { return GiteaLogin{URL: gitea.URL, Token: "wrong"}, nil },
	})
	if _, err := client.List(context.Background(), giteaWorkspace); !domain.IsCode(err, domain.ErrorCodeUnauthorized) {
		t.Fatalf("err = %v", err)
	}
}

func TestParseTeaLogins(t *testing.T) {
	config := `logins:
    - name: work
      url: https://git.example.com/gitea
      token: "abc\"def"
      default: false
      ssh_host: ""
    - name: home
      url: 'https://code.msyke.dev'
      token: tok
      ssh_host: ssh.msyke.dev
preferences:
    editor: false
`
	logins := parseTeaLogins(strings.NewReader(config))
	if len(logins) != 2 || logins[0].token != `abc"def` || logins[0].url != "https://git.example.com/gitea" || logins[1].url != "https://code.msyke.dev" {
		t.Fatalf("logins = %+v", logins)
	}
	if !logins[0].matches("GIT.example.com") || !logins[1].matches("ssh.msyke.dev") || logins[1].matches("github.com") {
		t.Fatal("login host matching is wrong")
	}
}

func TestLoadTeaLoginReadsXDGConfig(t *testing.T) {
	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("HOME", t.TempDir())
	if err := writeFile(root+"/tea/config.yml", "logins:\n  - name: x\n    url: https://code.msyke.dev\n    token: tok\n  - name: y\n    url: https://empty.example.com\n"); err != nil {
		t.Fatal(err)
	}
	login, err := LoadTeaLogin("code.msyke.dev")
	if err != nil || login.Token != "tok" || login.URL != "https://code.msyke.dev" {
		t.Fatalf("login = %+v, err = %v", login, err)
	}
	if _, err := LoadTeaLogin("empty.example.com"); !domain.IsCode(err, domain.ErrorCodeUnauthorized) {
		t.Fatalf("tokenless err = %v", err)
	}
	if _, err := LoadTeaLogin("other.example.com"); !domain.IsCode(err, domain.ErrorCodeDependency) || !strings.Contains(err.Error(), "tea login add") {
		t.Fatalf("missing err = %v", err)
	}
}

func TestGiteaResolvesLegacyJobIndex(t *testing.T) {
	gitea := newFakeGitea(t, map[string]route{
		"GET /api/v1/repos/mSyke/agents/actions/runs/7/jobs?limit=50": {body: `{"jobs": [{"id": 501}, {"id": 502}]}`},
		"GET /api/v1/repos/mSyke/agents/actions/jobs/501":             {body: `{"name": "first", "status": "completed", "conclusion": "success"}`},
		"GET /api/v1/repos/mSyke/agents/actions/jobs/501/logs":        {body: "ok\n"},
		"GET /api/v1/repos/mSyke/agents/actions/jobs/502":             {body: `{"name": "second", "status": "completed", "conclusion": "failure"}`},
		"GET /api/v1/repos/mSyke/agents/actions/jobs/502/logs":        {body: "bad\n"},
	})
	client := gitea.client(&fakeRunner{})
	// Older Gitea linked .../runs/7/jobs/0 for the run's first job.
	first, err := client.Job(context.Background(), giteaWorkspace, withJobLink(Check{Link: gitea.URL + "/mSyke/agents/actions/runs/7/jobs/0"}, "127.0.0.1"))
	if err != nil || first.Name != "first" {
		t.Fatalf("index 0 = %+v, %v", first, err)
	}
	second, err := client.Job(context.Background(), giteaWorkspace, Check{HasJob: true, RunID: 7, JobID: 1})
	if err != nil || second.Name != "second" {
		t.Fatalf("index 1 = %+v, %v", second, err)
	}
	byID, err := client.Job(context.Background(), giteaWorkspace, Check{HasJob: true, RunID: 7, JobID: 502})
	if err != nil || byID.Name != "second" {
		t.Fatalf("id 502 = %+v, %v", byID, err)
	}
	if _, err := client.Job(context.Background(), giteaWorkspace, Check{HasJob: true, RunID: 7, JobID: 9}); !domain.IsCode(err, domain.ErrorCodeNotFound) {
		t.Fatalf("missing job err = %v", err)
	}
}

func TestGiteaPaginatesUntilEmptyPage(t *testing.T) {
	pull := func(number int) string {
		return `{"number": ` + strconv.Itoa(number) + `, "head": {"ref": "b", "repo": {"full_name": "mSyke/agents"}}, "base": {"ref": "main", "repo": {"full_name": "mSyke/agents"}}}`
	}
	// The server caps pages at two items, below the 50 asked for.
	gitea := newFakeGitea(t, map[string]route{
		giteaPullsPage:  {body: "[" + pull(1) + "," + pull(2) + "]"},
		giteaPullsPage2: {body: "[" + pull(3) + "]"},
		"GET /api/v1/repos/mSyke/agents/pulls?state=open&limit=50&page=3": {body: "[]"},
	})
	pulls, err := gitea.client(&fakeRunner{}).List(context.Background(), giteaWorkspace)
	if err != nil || len(pulls) != 3 {
		t.Fatalf("pulls = %d, err = %v", len(pulls), err)
	}
}

func TestGiteaMergeThatCannotBeConfirmedLeavesCheckoutAlone(t *testing.T) {
	gitea := newFakeGitea(t, map[string]route{
		"POST /api/v1/repos/mSyke/agents/pulls/4/merge": {},
		"GET /api/v1/repos/mSyke/agents/pulls/4":        {status: http.StatusBadGateway},
	})
	runner := &fakeRunner{responses: map[string]response{statusCmd: {output: cleanMain}, "git show-ref --verify --quiet refs/heads/feature": failed("")}}
	result, err := gitea.client(runner).Merge(context.Background(), giteaWorkspace, MergeRequest{Number: 4, HeadBranch: "feature", BaseBranch: "main", Method: MergeMethodMerge})
	if err != nil || !strings.Contains(strings.Join(result.Steps, " "), "could not be read back") || runner.called("git pull --ff-only") {
		t.Fatalf("err = %v, result = %+v, calls = %q", err, result, runner.calls)
	}
}

func TestGiteaRefusesOversizedResponse(t *testing.T) {
	gitea := newFakeGitea(t, map[string]route{
		"GET /api/v1/repos/mSyke/agents/pulls/4.diff": {body: strings.Repeat("x", maxResponseBytes+1)},
	})
	_, err := gitea.client(&fakeRunner{}).Diff(context.Background(), giteaWorkspace, PullRequest{Number: 4})
	if err == nil || !strings.Contains(err.Error(), "larger than 32 MiB") {
		t.Fatalf("err = %v", err)
	}
}

func TestGiteaRedirectKeepsTokenOnItsHost(t *testing.T) {
	var leaked bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		leaked = leaked || r.Header.Get("Authorization") != ""
		_, _ = w.Write([]byte("[]"))
	}))
	defer other.Close()
	gitea := newFakeGitea(t, map[string]route{
		giteaPullsPage: {status: http.StatusFound, location: other.URL + "/api/v1/repos/mSyke/agents/pulls"},
	})
	// The default client, with op's redirect policy.
	client := NewWithDependencies("/repos/agents", Dependencies{
		Runner: &fakeRunner{}, LookPath: allowAll,
		GiteaLogin: func(string) (GiteaLogin, error) { return GiteaLogin{URL: gitea.URL, Token: "secret"}, nil },
	})
	_, err := client.List(context.Background(), giteaWorkspace)
	if err == nil || !strings.Contains(err.Error(), "refusing to follow a redirect") || leaked {
		t.Fatalf("err = %v, leaked = %v", err, leaked)
	}
	if strings.Contains(err.Error(), "secret") {
		t.Fatalf("token appeared in the error: %v", err)
	}
}

func TestParseTeaLoginsVariants(t *testing.T) {
	config := `# tea config
logins:
- name: old
  url: https://code.msyke.dev
  token: first # written by hand
  default: false
- name: main
  url: https://code.msyke.dev
  token: second
  default: true
  token_expiry: 1700000000
preferences: {}
`
	logins := parseTeaLogins(strings.NewReader(config))
	if len(logins) != 2 || logins[0].token != "first" || !logins[1].isDefault || logins[1].tokenExpiry != 1700000000 {
		t.Fatalf("logins = %+v", logins)
	}

	root := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", root)
	t.Setenv("HOME", t.TempDir())
	if err := writeFile(root+"/tea/config.yml", config); err != nil {
		t.Fatal(err)
	}
	// The default login wins, and its expiry is honored.
	login, err := loadTeaLogin("code.msyke.dev", time.Unix(1600000000, 0))
	if err != nil || login.Token != "second" {
		t.Fatalf("login = %+v, err = %v", login, err)
	}
	if _, err := loadTeaLogin("code.msyke.dev", time.Unix(1800000000, 0)); !domain.IsCode(err, domain.ErrorCodeUnauthorized) || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("expired err = %v", err)
	}
}
