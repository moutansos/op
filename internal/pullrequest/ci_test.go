package pullrequest

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

func TestGitHubReleaseParametersAndFilteredHistory(t *testing.T) {
	const gh = "gh api --hostname github.com "
	const repo = "repos/moutansos/op/"
	runner := &fakeRunner{responses: map[string]response{
		gh + repo + "actions/workflows/release.yml/runs?per_page=50": {output: `{"workflow_runs":[{"id":74,"name":"Release"}]}`},
		gh + "-H Accept: application/vnd.github.raw+json " + repo + "contents/.github/workflows/release.yml?ref=release%2Fv2": {output: `
name: Release
on:
  push:
  workflow_dispatch:
    inputs:
      version:
        description: Release version
        type: choice
        required: true
        options: [1.00, '2.00', nightly]
        default: 2.00
      dry_run: {type: boolean, default: False}
      deploy_to: {type: environment}
      count: {type: number, default: 0}
      notes: {description: Optional release notes}
jobs:
  publish:
    steps: [{run: 'echo hello'}]
`},
		gh + "--paginate --jq .environments[].name " + repo + "environments?per_page=100": {output: "staging\nproduction\n"},
	}}
	c := NewWithRunner("/repos/op", runner, allowAll)
	flow := Workflow{ID: "release.yml"}
	runs, err := c.WorkflowRuns(t.Context(), githubWorkspace, flow.ID)
	if err != nil || len(runs) != 1 || runs[0].ID != 74 {
		t.Fatalf("history: %+v, %v", runs, err)
	}
	p, err := c.Parameters(t.Context(), githubWorkspace, flow, "release/v2")
	if err != nil || len(p) != 5 {
		t.Fatalf("parameters: %+v, %v", p, err)
	}
	if p[0].Name != "version" || !p[0].Required || p[0].Description != "Release version" || p[0].Default != "2.00" || !slices.Equal(p[0].Options, []string{"1.00", "2.00", "nightly"}) {
		t.Fatalf("release choices: %+v", p[0])
	}
	if !p[1].HasDefault || p[1].Default != "false" || len(p[1].Options) != 2 || !slices.Equal(p[2].Options, []string{"staging", "production"}) || p[3].Default != "0" || p[4].Type != "string" || p[4].Required {
		t.Fatalf("wrong field definitions: %+v", p)
	}
}

func TestActionsDispatchTriggerForms(t *testing.T) {
	for _, yaml := range []string{"on: workflow_dispatch", "on: [push, workflow_dispatch]", "'on': {workflow_dispatch: null}"} {
		if fields, err := actionsParameters([]byte(yaml)); err != nil || len(fields) != 0 {
			t.Fatalf("%s: %+v, %v", yaml, fields, err)
		}
	}
	for _, yaml := range []string{"on: push", "on: {workflow_call: {inputs: {internal: {}}}}", "on: {workflow_dispatch: {inputs: [bad]}}", `on: {workflow_dispatch: {inputs: {a: {options: ["bad\u001b"]}}}}`} {
		if _, err := actionsParameters([]byte(yaml)); err == nil {
			t.Fatalf("accepted %s", yaml)
		}
	}
}

func TestGiteaWorkflowHistoryFallbackAndParameters(t *testing.T) {
	const base = "GET /api/v1/repos/mSyke/agents/"
	const branchSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	const tagSHA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	server := newFakeGitea(t, map[string]route{
		base + "actions/workflows/prod%2Fdeploy%20now.yml/runs?limit=50":      {status: 404},
		base + "actions/runs?limit=50":                                        {body: `{"workflow_runs":[{"id":4,"path":"prod/deploy now.yml@refs/heads/main"},{"id":5,"path":"deploy now.yml@refs/heads/main"}]}`},
		base + "branches/feature/new":                                         {body: `{"name":"feature/new","commit":{"id":"` + branchSHA + `"}}`},
		base + "tags/feature/new":                                             {body: `{"name":"feature/new","commit":{"sha":"` + tagSHA + `"}}`},
		base + "raw/.github/workflows/prod/deploy%20now.yml?ref=" + branchSHA: {body: `on: {workflow_dispatch: {inputs: {target: {type: choice, options: [us, eu]}}}}`},
		base + "raw/.github/workflows/prod/deploy%20now.yml?ref=" + tagSHA:    {body: `on: {workflow_dispatch: {inputs: {version: {required: true}}}}`},
	})
	c := server.client(&fakeRunner{})
	flow := Workflow{ID: "prod/deploy now.yml", Path: ".github/workflows/prod/deploy now.yml"}
	runs, err := c.WorkflowRuns(t.Context(), giteaWorkspace, flow.ID)
	if err != nil || len(runs) != 1 || runs[0].ID != 4 {
		t.Fatalf("history: %+v, %v", runs, err)
	}
	p, err := c.Parameters(t.Context(), giteaWorkspace, flow, "feature/new")
	if err != nil || len(p) != 1 || !slices.Equal(p[0].Options, []string{"us", "eu"}) {
		t.Fatalf("parameters: %+v, %v", p, err)
	}
	p, err = c.Parameters(t.Context(), giteaWorkspace, flow, "refs/tags/feature/new")
	if err != nil || len(p) != 1 || p[0].Name != "version" {
		t.Fatalf("wrong tag definition: %+v, %v", p, err)
	}
	if _, err := c.Parameters(t.Context(), giteaWorkspace, flow, "missing"); err == nil {
		t.Fatal("used default branch for unknown ref")
	}
}

func TestAzurePipelineHistoryAndParametersAtTag(t *testing.T) {
	const base = "GET /acme/My%20Project/_apis/"
	server := newFakeAzure(t, map[string]route{
		"GET " + azureRepoAPI + "?api-version=7.1": {body: `{"id":"web-id"}`},
		base + "build/builds?$top=50&queryOrder=queueTimeDescending&definitions=42&repositoryId=web-id&repositoryType=TfsGit&api-version=7.1": {body: `{"value":[{"id":123}]}`},
		base + "pipelines/42?api-version=7.1": {body: `{"configuration":{"path":"/build/release.yml"}}`},
		"GET " + azureRepoAPI + "/items?path=%2Fbuild%2Frelease.yml&versionDescriptor.version=v2&versionDescriptor.versionType=tag&api-version=7.1": {body: `
parameters:
- name: ring
  displayName: Release ring
  type: string
  values: [canary, stable]
  default: canary
- name: regions
  type: stringList
  values: [west, east]
  default: [west]
- name: revision
  type: number
- name: flags
  type: object
  default: {skipTests: false}
`},
	})
	c := server.client(&fakeRunner{})
	runs, err := c.WorkflowRuns(t.Context(), azureWorkspace, "42")
	if err != nil || len(runs) != 1 || runs[0].ID != 123 {
		t.Fatalf("history: %+v, %v", runs, err)
	}
	p, err := c.Parameters(t.Context(), azureWorkspace, Workflow{ID: "42"}, "refs/tags/v2")
	if err != nil || len(p) != 4 || p[0].Label != "Release ring" || !slices.Equal(p[0].Options, []string{"canary", "stable"}) || p[0].Required || p[1].Default != `["west"]` || !p[2].Required || p[3].Default != `{"skipTests":false}` {
		t.Fatalf("parameters: %+v, %v", p, err)
	}
}

func TestGitHubCIRunsAndDispatch(t *testing.T) {
	ctx := t.Context()
	responses := gitWorkspace("git@github.com:moutansos/op.git", cleanMain)
	const get = "gh api --hostname github.com repos/moutansos/op/actions/"
	responses[get+"runs?per_page=50"] = response{output: `{"workflow_runs":[{
		"id":49078232694,"run_number":128,"name":"CI","display_title":"Test\nPR","head_branch":"main",
		"status":"completed","conclusion":"failure","actor":{"login":"Sam"},"created_at":"2026-12-01T01:02:03Z"}]}`}
	responses[get+"runs/49078232694/jobs?per_page=100&page=1"] = response{output: `{"total_count":2,"jobs":[{"id":1,"name":"Build","status":"in_progress"}]}`}
	responses[get+"runs/49078232694/jobs?per_page=100&page=2"] = response{output: `{"total_count":2,"jobs":[{"id":2,"name":"Test","status":"completed","conclusion":"failure"}]}`}
	responses[get+"workflows?per_page=100&page=1"] = response{output: `{"total_count":3,"workflows":[
		{"state":"disabled_manually","path":".github/workflows/old.yml"},
		{"state":"active","path":".github/workflows/unsafe\u001b[0m.yml"}]}`}
	responses[get+"workflows?per_page=100&page=2"] = response{output: `{"total_count":3,"workflows":[{"state":"active","name":"Release","path":".github/workflows/release.yml"}]}`}
	const post = "gh api --hostname github.com --method POST --input - repos/moutansos/op/actions/workflows/release.yml/dispatches"
	responses[post] = response{}
	runner := &fakeRunner{responses: responses}
	c := NewWithRunner("/repos/op", runner, allowAll)
	s, err := c.LoadCI(ctx)
	if err != nil || len(s.Runs) != 1 || s.Runs[0].State != CheckFail || s.Runs[0].Title != "Test PR" || s.Runs[0].Actor != "Sam" || s.Runs[0].CreatedAt.IsZero() {
		t.Fatalf("runs: %+v, %v", s, err)
	}
	jobs, err := c.RunJobs(ctx, s.Workspace, s.Runs[0])
	if err != nil || len(jobs) != 2 || jobs[0].JobID != 2 || jobs[1].State != CheckPending {
		t.Fatalf("jobs: %+v, %v", jobs, err)
	}
	flows, err := c.Workflows(ctx, s.Workspace)
	if err != nil || len(flows) != 1 || flows[0].Name != "Release" {
		t.Fatalf("workflows: %+v, %v", flows, err)
	}
	const value = `a=b "private" $HOME`
	d := Dispatch{Ref: "refs/heads/feature/foo", Inputs: map[string]any{"stage": value}}
	if err := c.Dispatch(ctx, s.Workspace, flows[0].ID, d); err != nil || !runner.called(post) {
		t.Fatalf("dispatch: %v, %v", err, runner.calls)
	}
	var sent Dispatch
	if json.Unmarshal([]byte(runner.stdin), &sent) != nil || sent.Ref != "feature/foo" || sent.Inputs["stage"] != value {
		t.Fatalf("dispatch stdin: %s", runner.stdin)
	}
}

func TestGiteaCIRunJobIDsAndWorkflowFilenames(t *testing.T) {
	ctx := t.Context()
	const base = "/api/v1/repos/mSyke/agents/actions/"
	const post = "POST " + base + "workflows/production%2Fdeploy%20now.yaml/dispatches"
	server := newFakeGitea(t, map[string]route{
		"GET " + base + "runs?limit=50":                {body: `{"workflow_runs":[{"id":92,"run_number":4,"path":"production/deploy now.yaml@refs/heads/main","status":"completed","conclusion":"success","started_at":"2026-12-01T01:02:03Z"}]}`},
		"GET " + base + "runs/92/jobs?limit=50&page=1": {body: `{"jobs":[{"id":73,"name":"Build"}]}`},
		"GET " + base + "jobs/73":                      {body: `{"name":"Build","status":"completed","conclusion":"success"}`},
		"GET " + base + "jobs/73/logs":                 {body: "hello"},
		"GET " + base + "workflows": {body: `{"workflows":[
			{"id":"deploy now.yaml","path":".gitea/workflows/deploy now.yaml","state":"active"},
			{"id":"production/deploy now.yaml","path":".gitea/workflows/production/deploy now.yaml","state":"active"},
			{"id":"unsafe\u202e.yaml","state":"active"},
			{"id":"../bad.yaml","state":"active"}]}`},
		post: {status: 204},
	})
	c := server.client(&fakeRunner{responses: gitWorkspace("git@code.msyke.dev:mSyke/agents.git", cleanMain)})
	s, err := c.LoadCI(ctx)
	if err != nil || len(s.Runs) != 1 || s.Runs[0].Workflow != "production/deploy now.yaml" || s.Runs[0].Branch != "main" || s.Runs[0].CreatedAt.IsZero() {
		t.Fatalf("runs: %+v, %v", s, err)
	}
	jobs, err := c.RunJobs(ctx, s.Workspace, s.Runs[0])
	if err != nil || len(jobs) != 1 {
		t.Fatalf("jobs: %+v, %v", jobs, err)
	}
	job, err := c.Job(ctx, s.Workspace, jobs[0])
	if err != nil || job.Log != "hello" {
		t.Fatalf("job: %+v, %v", job, err)
	}
	flows, err := c.Workflows(ctx, s.Workspace)
	if err != nil || len(flows) != 2 || flows[0].ID != "deploy now.yaml" || flows[1].ID != "production/deploy now.yaml" {
		t.Fatalf("workflows: %+v, %v", flows, err)
	}
	d := Dispatch{Ref: "main", Inputs: map[string]any{"dryRun": "true"}}
	if err := c.Dispatch(ctx, s.Workspace, flows[1].ID, d); err != nil {
		t.Fatal(err)
	}
	var sent Dispatch
	if json.Unmarshal([]byte(server.bodies[post]), &sent) != nil || sent.Ref != "refs/heads/main" || sent.Inputs["dryRun"] != "true" {
		t.Fatalf("dispatch: %s", server.bodies[post])
	}
}

func TestAzureCIUsesRepositoryFilterAndTemplateParameters(t *testing.T) {
	ctx := t.Context()
	const base = "/acme/My%20Project/_apis/"
	const filter = "repositoryId=repo-1&repositoryType=TfsGit&api-version=7.1"
	const post = "POST " + base + "pipelines/42/runs?api-version=7.1"
	server := newFakeAzure(t, map[string]route{
		"GET " + azureRepoAPI + "?api-version=7.1":                                      {body: `{"id":"repo-1"}`},
		"GET " + base + "build/builds?$top=50&queryOrder=queueTimeDescending&" + filter: {body: `{"value":[{"id":123,"definition":{"name":"Web"},"buildNumber":"25.3","sourceBranch":"refs/heads/release/v2","status":"completed","result":"partiallySucceeded"}]}`},
		"GET " + base + "build/definitions?" + filter:                                   {body: `{"value":[{"id":42,"name":"Web"},{"id":43,"queueStatus":"disabled"}]}`},
		post: {body: `{"id":124}`},
	})
	c := server.client(&fakeRunner{responses: gitWorkspace("https://dev.azure.com/acme/My%20Project/_git/web", cleanMain)})
	s, err := c.LoadCI(ctx)
	if err != nil || len(s.Runs) != 1 || s.Runs[0].Number != "25.3" || s.Runs[0].Branch != "release/v2" || s.Runs[0].State != CheckNeutral {
		t.Fatalf("runs: %+v, %v", s, err)
	}
	jobs, err := c.RunJobs(ctx, s.Workspace, s.Runs[0])
	if err != nil || len(jobs) != 1 || !jobs[0].HasJob || jobs[0].RunID != 123 {
		t.Fatalf("build: %+v, %v", jobs, err)
	}
	flows, err := c.Workflows(ctx, s.Workspace)
	if err != nil || len(flows) != 1 || flows[0].ID != "42" {
		t.Fatalf("pipelines: %+v, %v", flows, err)
	}
	d := Dispatch{Ref: "refs/tags/v2", Inputs: map[string]any{"stage": "qa"}}
	if err := c.Dispatch(ctx, s.Workspace, flows[0].ID, d); err != nil {
		t.Fatal(err)
	}
	var sent struct {
		Resources struct {
			Repositories struct{ Self struct{ RefName string } }
		}
		TemplateParameters map[string]string
	}
	if json.Unmarshal([]byte(server.bodies[post]), &sent) != nil || sent.Resources.Repositories.Self.RefName != d.Ref || sent.TemplateParameters["stage"] != "qa" {
		t.Fatalf("dispatch: %s", server.bodies[post])
	}
}

func TestCIDispatchRejectsBadTargetsAndReportsFailure(t *testing.T) {
	server := newFakeGitea(t, map[string]route{
		"POST /api/v1/repos/mSyke/agents/actions/workflows/test.yml/dispatches": {status: 422, body: `{"message":"missing workflow_dispatch"}`},
	})
	c := server.client(&fakeRunner{})
	for _, id := range []string{"", "..", "foo/bar", "foo\r.yml", "/deploy.yml", "x/../deploy.yml", "x//deploy.yml", "x/./deploy.yml"} {
		if err := c.Dispatch(t.Context(), giteaWorkspace, id, Dispatch{Ref: "main"}); err == nil {
			t.Fatalf("accepted workflow %q", id)
		}
	}
	if err := c.Dispatch(t.Context(), giteaWorkspace, "test.yml", Dispatch{}); err == nil || len(server.requests) > 0 {
		t.Fatalf("invalid dispatch sent: %v", server.requests)
	}
	if err := c.Dispatch(t.Context(), giteaWorkspace, "test.yml", Dispatch{Ref: "main"}); err == nil || !strings.Contains(err.Error(), "missing workflow_dispatch") {
		t.Fatalf("dispatch error: %v", err)
	}
}
