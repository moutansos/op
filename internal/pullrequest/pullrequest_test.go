package pullrequest

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/moutansos/op/internal/domain"
)

type response struct {
	output string
	err    error
}

type fakeRunner struct {
	responses map[string]response
	calls     []string
}

func (f *fakeRunner) Run(_ context.Context, command Command) ([]byte, error) {
	key := strings.Join(append([]string{command.Name}, command.Args...), " ")
	f.calls = append(f.calls, key)
	result, ok := f.responses[key]
	if !ok {
		return nil, errors.New("unexpected command: " + key)
	}
	return []byte(result.output), result.err
}

func (f *fakeRunner) called(key string) bool { return slices.Contains(f.calls, key) }

func failed(stderr string) response {
	return response{err: &CommandError{Stderr: stderr, Err: errors.New("exit status 1")}}
}

func allowAll(string) (string, error) { return "/usr/bin/tool", nil }

func gitWorkspace(remoteURL, status string) map[string]response {
	return map[string]response{
		"git rev-parse --show-toplevel":                          {output: "/repos/op\n"},
		"git --no-optional-locks status --porcelain=v2 --branch": {output: status},
		"git config --get branch.feature.remote":                 {output: "origin\n"},
		"git remote get-url origin":                              {output: remoteURL + "\n"},
	}
}

const cleanFeature = "# branch.oid abc\n# branch.head feature\n# branch.upstream origin/feature\n"

func TestParseRemoteURL(t *testing.T) {
	cases := []struct {
		raw, host, repo string
		ok              bool
	}{
		{"https://github.com/moutansos/op", "github.com", "moutansos/op", true},
		{"https://github.com/moutansos/op.git", "github.com", "moutansos/op", true},
		{"git@github.com:moutansos/op.git", "github.com", "moutansos/op", true},
		{"ssh://git@code.msyke.dev:2222/mSyke/agents.git", "code.msyke.dev", "mSyke/agents", true},
		{"https://user@Code.Msyke.dev/mSyke/agents.git/", "code.msyke.dev", "mSyke/agents", true},
		{"/srv/git/op.git", "", "", false},
		{"https://github.com/op", "", "", false},
		{"@:x/y", "", "", false},
	}
	for _, tc := range cases {
		host, repo, ok := ParseRemoteURL(tc.raw)
		if host != tc.host || repo != tc.repo || ok != tc.ok {
			t.Errorf("ParseRemoteURL(%q) = %q, %q, %v; want %q, %q, %v", tc.raw, host, repo, ok, tc.host, tc.repo, tc.ok)
		}
	}
}

func TestDetectForge(t *testing.T) {
	if DetectForge("github.com") != ForgeGitHub || DetectForge("acme.ghe.com") != ForgeGitHub {
		t.Fatal("GitHub hosts were not detected")
	}
	if DetectForge("code.msyke.dev") != ForgeGitea {
		t.Fatal("other hosts should use Gitea")
	}
}

func TestLoadGitHubSelectsPullRequestForCurrentBranch(t *testing.T) {
	responses := gitWorkspace("git@github.com:moutansos/op.git", cleanFeature+"1 .M N... 100644 100644 100644 a b file.go\n")
	responses["gh pr list --repo github.com/moutansos/op --state open --limit 100 --json "+githubFields] = response{output: `[
		{"number": 12, "title": "Other", "state": "OPEN", "author": {"login": "ben"}, "headRefName": "other", "baseRefName": "main"},
		{"number": 9, "title": "PR viewer", "state": "OPEN", "author": {"login": "ben"}, "url": "https://github.com/moutansos/op/pull/9",
		 "headRefName": "feature", "baseRefName": "main", "isDraft": true, "mergeable": "CONFLICTING", "reviewDecision": "CHANGES_REQUESTED",
		 "additions": 10, "deletions": 2, "changedFiles": 3, "updatedAt": "2026-11-28T06:24:05Z",
		 "statusCheckRollup": [
			{"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "SUCCESS"},
			{"__typename": "CheckRun", "status": "COMPLETED", "conclusion": "FAILURE"},
			{"__typename": "CheckRun", "status": "IN_PROGRESS", "conclusion": ""},
			{"__typename": "StatusContext", "state": "SUCCESS"},
			{"__typename": "StatusContext", "state": "PENDING"}
		 ]}
	]`}
	runner := &fakeRunner{responses: responses}
	snapshot, err := NewWithRunner("/repos/op/internal", runner, allowAll).Load(context.Background())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	workspace := snapshot.Workspace
	if workspace.Directory != "/repos/op" || workspace.Branch != "feature" || !workspace.Dirty || workspace.Forge != ForgeGitHub || workspace.Repo != "moutansos/op" {
		t.Fatalf("workspace = %+v", workspace)
	}
	if snapshot.Current != 1 || len(snapshot.PullRequests) != 2 {
		t.Fatalf("current = %d, pulls = %d", snapshot.Current, len(snapshot.PullRequests))
	}
	pull := snapshot.PullRequests[1]
	if pull.State != "open" || !pull.Draft || pull.Mergeable != "conflicts" || pull.ReviewDecision != "changes requested" || pull.Author != "ben" {
		t.Fatalf("pull = %+v", pull)
	}
	if pull.Checks != (Checks{Passed: 2, Failed: 1, Pending: 2}) {
		t.Fatalf("checks = %+v", pull.Checks)
	}
	if pull.UpdatedAt.IsZero() {
		t.Fatal("updatedAt was not parsed")
	}
}

func TestLoadGiteaUsesTeaWithBranchRemote(t *testing.T) {
	responses := gitWorkspace("", cleanFeature)
	responses["git config --get branch.feature.remote"] = response{output: "upstream\n"}
	responses["git remote get-url upstream"] = response{output: "https://code.msyke.dev/mSyke/agents.git\n"}
	responses["tea pulls list --remote upstream --state open --limit 100 --output json --fields "+giteaFields] = response{output: `[
		{"index": 4, "state": "open", "author": "mSyke", "url": "https://code.msyke.dev/mSyke/agents/pulls/4", "title": "Add thing",
		 "body": "Body", "mergeable": "false", "base": "main", "head": "feature", "updated": "2026-11-25T00:13:36Z"}
	]`}
	runner := &fakeRunner{responses: responses}
	snapshot, err := NewWithRunner("/repos/op", runner, allowAll).Load(context.Background())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if snapshot.Workspace.Forge != ForgeGitea || snapshot.Workspace.Remote != "upstream" || snapshot.Current != 0 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	pull := snapshot.PullRequests[0]
	if pull.Number != 4 || pull.Mergeable != "not mergeable" || pull.HeadBranch != "feature" || pull.UpdatedAt.IsZero() {
		t.Fatalf("pull = %+v", pull)
	}
}

func TestLoadReportsMissingRepositoryAndCLI(t *testing.T) {
	runner := &fakeRunner{responses: map[string]response{
		"git rev-parse --show-toplevel": failed("fatal: not a git repository (or any of the parent directories): .git"),
	}}
	_, err := NewWithRunner("/tmp", runner, allowAll).Load(context.Background())
	if !domain.IsCode(err, domain.ErrorCodeNotFound) {
		t.Fatalf("err = %v, want not found", err)
	}

	runner = &fakeRunner{responses: gitWorkspace("https://github.com/moutansos/op", cleanFeature)}
	missing := func(name string) (string, error) { return "", errors.New(name + " not found") }
	_, err = NewWithRunner("/repos/op", runner, missing).Load(context.Background())
	if !domain.IsCode(err, domain.ErrorCodeDependency) || !strings.Contains(err.Error(), "gh") {
		t.Fatalf("err = %v, want missing gh", err)
	}
}

func mergeResponses() map[string]response {
	return map[string]response{
		"git show-ref --verify --quiet refs/heads/feature":                     {},
		"git rev-list --count refs/remotes/origin/feature..refs/heads/feature": {output: "0\n"},
		"gh pr merge 9 --repo github.com/moutansos/op --squash":                {},
		"gh pr merge 9 --repo github.com/moutansos/op --merge":                 {},
		"git push origin --delete feature":                                     {},
		"git switch main":                                                      {},
		"git pull --ff-only":                                                   {},
		"git branch -D feature":                                                {},
	}
}

var githubWorkspace = Workspace{Directory: "/repos/op", Branch: "feature", Remote: "origin", Host: "github.com", Repo: "moutansos/op", Forge: ForgeGitHub}

func TestMergeSquashDeletesBranchesAndReturnsToBase(t *testing.T) {
	runner := &fakeRunner{responses: mergeResponses()}
	result, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, MergeRequest{
		Number: 9, HeadBranch: "feature", BaseBranch: "main", Method: MergeMethodSquash, DeleteBranch: true,
	})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	want := []string{
		"git show-ref --verify --quiet refs/heads/feature",
		"git rev-list --count refs/remotes/origin/feature..refs/heads/feature",
		"gh pr merge 9 --repo github.com/moutansos/op --squash",
		"git push origin --delete feature",
		"git switch main",
		"git pull --ff-only",
		"git branch -D feature",
	}
	if !slices.Equal(runner.calls, want) {
		t.Fatalf("calls = %q\nwant %q", runner.calls, want)
	}
	if len(result.Warnings) != 0 || len(result.Steps) != 5 || !strings.HasPrefix(result.Steps[0], "Squash-merged #9 into main") {
		t.Fatalf("result = %+v", result)
	}
}

func TestMergeWithoutDeleteKeepsBranches(t *testing.T) {
	runner := &fakeRunner{responses: mergeResponses()}
	result, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, MergeRequest{
		Number: 9, HeadBranch: "feature", BaseBranch: "main", Method: MergeMethodMerge,
	})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if runner.called("git push origin --delete feature") || runner.called("git branch -D feature") {
		t.Fatalf("branches were deleted: %q", runner.calls)
	}
	if !runner.called("git switch main") || !runner.called("git pull --ff-only") || len(result.Warnings) != 0 {
		t.Fatalf("calls = %q, result = %+v", runner.calls, result)
	}
}

func TestMergeLeavesDirtyCheckoutAndUnpushedBranchAlone(t *testing.T) {
	responses := mergeResponses()
	responses["git rev-list --count refs/remotes/origin/feature..refs/heads/feature"] = response{output: "2\n"}
	responses["git push origin --delete feature"] = failed("error: unable to delete 'feature': remote ref does not exist")
	runner := &fakeRunner{responses: responses}
	workspace := githubWorkspace
	workspace.Dirty = true
	result, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), workspace, MergeRequest{
		Number: 9, HeadBranch: "feature", BaseBranch: "main", Method: MergeMethodMerge, DeleteBranch: true,
	})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if runner.called("git switch main") || runner.called("git branch -D feature") {
		t.Fatalf("dirty checkout was changed: %q", runner.calls)
	}
	if !strings.Contains(strings.Join(result.Steps, " "), "already deleted") {
		t.Fatalf("steps = %q", result.Steps)
	}
	if len(result.Warnings) != 2 || !strings.Contains(result.Warnings[0], "uncommitted") || !strings.Contains(result.Warnings[1], "still checked out") {
		t.Fatalf("warnings = %q", result.Warnings)
	}

	runner = &fakeRunner{responses: responses}
	result, err = NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, MergeRequest{
		Number: 9, HeadBranch: "feature", BaseBranch: "main", Method: MergeMethodMerge, DeleteBranch: true,
	})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if runner.called("git branch -D feature") || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "not pushed") {
		t.Fatalf("calls = %q, warnings = %q", runner.calls, result.Warnings)
	}
}

func TestMergeFailureStopsBeforeLocalChanges(t *testing.T) {
	responses := mergeResponses()
	responses["gh pr merge 9 --repo github.com/moutansos/op --merge"] = failed("X Pull request is not mergeable: the base branch policy prohibits the merge.")
	runner := &fakeRunner{responses: responses}
	_, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, MergeRequest{
		Number: 9, HeadBranch: "feature", BaseBranch: "main", Method: MergeMethodMerge, DeleteBranch: true,
	})
	if err == nil || !strings.Contains(err.Error(), "not mergeable") {
		t.Fatalf("err = %v", err)
	}
	if runner.called("git push origin --delete feature") || runner.called("git switch main") {
		t.Fatalf("local changes after failed merge: %q", runner.calls)
	}
}

func TestMergeGiteaFromBaseBranchPullsOnly(t *testing.T) {
	runner := &fakeRunner{responses: map[string]response{
		"git show-ref --verify --quiet refs/heads/feature": failed(""),
		"tea pulls merge --remote origin --style squash 4": {},
		"git pull --ff-only": {},
	}}
	workspace := Workspace{Directory: "/repos/agents", Branch: "main", Remote: "origin", Host: "code.msyke.dev", Repo: "mSyke/agents", Forge: ForgeGitea}
	result, err := NewWithRunner("/repos/agents", runner, allowAll).Merge(context.Background(), workspace, MergeRequest{
		Number: 4, HeadBranch: "feature", BaseBranch: "main", Method: MergeMethodSquash,
	})
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if runner.called("git switch main") || !runner.called("git pull --ff-only") || len(result.Warnings) != 0 {
		t.Fatalf("calls = %q, result = %+v", runner.calls, result)
	}
}

func TestMergeValidatesRequest(t *testing.T) {
	client := NewWithRunner("/repos/op", &fakeRunner{}, allowAll)
	for _, request := range []MergeRequest{
		{HeadBranch: "a", BaseBranch: "b", Method: MergeMethodMerge},
		{Number: 1, HeadBranch: "a", BaseBranch: "b", Method: "rebase"},
		{Number: 1, BaseBranch: "b", Method: MergeMethodMerge},
	} {
		if _, err := client.Merge(context.Background(), githubWorkspace, request); !domain.IsCode(err, domain.ErrorCodeInvalidArgument) {
			t.Errorf("Merge(%+v) err = %v, want invalid argument", request, err)
		}
	}
}
