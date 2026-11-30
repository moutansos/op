package pullrequest

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func writeFile(path, content string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(content), 0o600)
}

const githubChecksCmd = "gh pr checks 9 --repo github.com/moutansos/op --json " + githubCheckFields

func TestGitHubChecksAcceptFailingExitCode(t *testing.T) {
	runner := &fakeRunner{responses: map[string]response{githubChecksCmd: {
		output: `[
			{"name": "Race tests", "state": "SUCCESS", "bucket": "pass", "link": "https://github.com/moutansos/op/actions/runs/1/job/22", "workflow": "CI",
			 "startedAt": "2026-11-29T05:46:00Z", "completedAt": "2026-11-29T05:46:48Z"},
			{"name": "Integration", "state": "FAILURE", "bucket": "fail", "link": "https://github.com/moutansos/op/actions/runs/1/job/33", "workflow": "CI"},
			{"name": "codecov", "state": "PENDING", "bucket": "pending", "link": "https://codecov.io/x"},
			{"name": "Lint", "bucket": "skipping"}
		]`,
		err: &CommandError{Stderr: "", Err: errExit},
	}}}
	checks, err := NewWithRunner("/repos/op", runner, allowAll).Checks(context.Background(), githubWorkspace, PullRequest{Number: 9})
	if err != nil {
		t.Fatalf("checks: %v", err)
	}
	var names []string
	for _, check := range checks {
		names = append(names, check.Name)
	}
	if !slices.Equal(names, []string{"Integration", "codecov", "Race tests", "Lint"}) {
		t.Fatalf("order = %v", names)
	}
	if !checks[0].HasJob || checks[0].RunID != 1 || checks[0].JobID != 33 || checks[1].HasJob || checks[2].Duration() != 48*time.Second || checks[3].State != CheckSkipped {
		t.Fatalf("checks = %+v", checks)
	}
	if summary := Summarize(checks); summary != (Checks{Passed: 2, Failed: 1, Pending: 1}) {
		t.Fatalf("summary = %+v", summary)
	}
}

func TestGitHubChecksWithNoneReported(t *testing.T) {
	runner := &fakeRunner{responses: map[string]response{githubChecksCmd: failed("no checks reported on the 'feature' branch")}}
	checks, err := NewWithRunner("/repos/op", runner, allowAll).Checks(context.Background(), githubWorkspace, PullRequest{Number: 9})
	if err != nil || len(checks) != 0 {
		t.Fatalf("checks = %+v, err = %v", checks, err)
	}
	runner.responses[githubChecksCmd] = failed("HTTP 502")
	if _, err := NewWithRunner("/repos/op", runner, allowAll).Checks(context.Background(), githubWorkspace, PullRequest{Number: 9}); err == nil || !strings.Contains(err.Error(), "502") {
		t.Fatalf("err = %v", err)
	}
}

func TestGitHubJobAndDiff(t *testing.T) {
	runner := &fakeRunner{responses: map[string]response{
		"gh api --hostname github.com repos/moutansos/op/actions/jobs/33": {output: `{"name": "Integration", "status": "completed", "conclusion": "failure",
			"steps": [{"number": 1, "name": "Set up job", "status": "completed", "conclusion": "success"},
			          {"number": 2, "name": "Run tests", "status": "completed", "conclusion": "failure"}]}`},
		"gh api --hostname github.com --allow-escape-sequences repos/moutansos/op/actions/jobs/33/logs": {output: "\x1b[36;1mgo test\x1b[0m\n--- FAIL: TestX\n"},
		"gh pr diff 9 --repo github.com/moutansos/op --color never":                                     {output: "diff --git a/x b/x\nnew file mode 100644\n--- /dev/null\n+++ b/x\n@@ -0,0 +1 @@\n+hi\n"},
	}}
	client := NewWithRunner("/repos/op", runner, allowAll)
	integration := Check{HasJob: true, RunID: 1, JobID: 33}
	job, err := client.Job(context.Background(), githubWorkspace, integration)
	if err != nil || job.State != CheckFail || len(job.Steps) != 2 || job.Log != "go test\n--- FAIL: TestX\n" {
		t.Fatalf("job = %+v, err = %v", job, err)
	}
	files, err := client.Diff(context.Background(), githubWorkspace, PullRequest{Number: 9})
	if err != nil || len(files) != 1 || files[0].Status != DiffCreated || files[0].Path != "x" {
		t.Fatalf("files = %+v, err = %v", files, err)
	}

	runner.responses["gh api --hostname github.com --allow-escape-sequences repos/moutansos/op/actions/jobs/33/logs"] = failed("HTTP 404: Not Found")
	job, err = client.Job(context.Background(), githubWorkspace, integration)
	if err != nil || job.Log != "" || !strings.Contains(job.LogError, "404") {
		t.Fatalf("job = %+v, err = %v", job, err)
	}
}

func TestWithJobLink(t *testing.T) {
	cases := []struct {
		link, host string
		run, job   int64
		ok         bool
	}{
		{"https://github.com/o/r/actions/runs/46230579892/job/141245238435", "github.com", 46230579892, 141245238435, true},
		{"https://code.msyke.dev/o/r/actions/runs/1086/jobs/1529", "code.msyke.dev", 1086, 1529, true},
		{"https://code.msyke.dev/o/r/actions/runs/1086/jobs/0?x=1", "code.msyke.dev", 1086, 0, true},
		{"https://github.com/o/r/actions/runs/46230579892", "github.com", 0, 0, false},
		{"https://codecov.io/gh/o/r/job/5", "github.com", 0, 0, false},
		{"https://evil.example.com/o/r/actions/runs/1/jobs/2", "code.msyke.dev", 0, 0, false},
		{"", "github.com", 0, 0, false},
	}
	for _, tc := range cases {
		check := withJobLink(Check{Link: tc.link}, tc.host)
		if check.HasJob != tc.ok || check.RunID != tc.run || check.JobID != tc.job {
			t.Errorf("withJobLink(%q, %q) = %v %d/%d", tc.link, tc.host, check.HasJob, check.RunID, check.JobID)
		}
	}
	if a, b := (Check{RunID: 1, JobID: 2}), (Check{RunID: 3, JobID: 2}); a.JobKey() == b.JobKey() {
		t.Fatal("jobs of different runs share a cache key")
	}
}

func TestGitHubJobRetriesWithoutEscapeFlag(t *testing.T) {
	runner := &fakeRunner{responses: map[string]response{
		"gh api --hostname github.com repos/moutansos/op/actions/jobs/33":                               {output: `{"name": "x", "status": "completed", "conclusion": "success"}`},
		"gh api --hostname github.com --allow-escape-sequences repos/moutansos/op/actions/jobs/33/logs": failed("unknown flag: --allow-escape-sequences"),
		"gh api --hostname github.com repos/moutansos/op/actions/jobs/33/logs":                          {output: "\x1b[1mdone\x1b[0m\n"},
	}}
	job, err := NewWithRunner("/repos/op", runner, allowAll).Job(context.Background(), githubWorkspace, Check{HasJob: true, RunID: 1, JobID: 33})
	if err != nil || job.Log != "done\n" || job.LogError != "" {
		t.Fatalf("job = %+v, err = %v", job, err)
	}
}

func TestSummarizeCountsCancelledAsFailed(t *testing.T) {
	summary := Summarize([]Check{{State: CheckCancelled}, {State: CheckSkipped}, {State: CheckNeutral}, {State: CheckPending}})
	if summary != (Checks{Failed: 1, Passed: 2, Pending: 1}) {
		t.Fatalf("summary = %+v", summary)
	}
}

func TestCleanLogAndLine(t *testing.T) {
	if got := cleanLog([]byte("Downloading 10%\rDownloading 50%\rDownloading 100%\r\nnext\r\n")); got != "Downloading 100%\nnext\n" {
		t.Fatalf("cleanLog = %q", got)
	}
	if got := cleanLine("  fix:\tparse\nthe\u202Econfig  "); got != "fix: parse theconfig" {
		t.Fatalf("cleanLine = %q", got)
	}
	if got := clean("body\n\twith \u2066isolate\u2069"); got != "body\n\twith isolate" {
		t.Fatalf("clean = %q", got)
	}
}

func TestActionsState(t *testing.T) {
	cases := []struct {
		status, conclusion string
		want               CheckState
	}{
		{"in_progress", "", CheckPending},
		{"queued", "", CheckPending},
		{"completed", "success", CheckPass},
		{"completed", "failure", CheckFail},
		{"completed", "timed_out", CheckFail},
		{"completed", "cancelled", CheckCancelled},
		{"completed", "skipped", CheckSkipped},
	}
	for _, tc := range cases {
		if got := actionsState(tc.status, tc.conclusion); got != tc.want {
			t.Errorf("actionsState(%q, %q) = %q, want %q", tc.status, tc.conclusion, got, tc.want)
		}
	}
}
