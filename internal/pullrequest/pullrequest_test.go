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
	// queued responses are returned in order before falling back to responses.
	queued map[string][]response
	calls  []string
}

func (f *fakeRunner) Run(_ context.Context, command Command) ([]byte, error) {
	key := strings.Join(append([]string{command.Name}, command.Args...), " ")
	f.calls = append(f.calls, key)
	if queue := f.queued[key]; len(queue) > 0 {
		f.queued[key] = queue[1:]
		return []byte(queue[0].output), queue[0].err
	}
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

const (
	statusCmd      = "git --no-optional-locks status --porcelain=v2 --branch"
	ghResolvedCmd  = `git config --get-regexp ^remote\..*\.gh-resolved$`
	cleanFeature   = "# branch.oid abc\n# branch.head feature\n# branch.upstream origin/feature\n"
	cleanMain      = "# branch.oid abc\n# branch.head main\n# branch.upstream origin/main\n"
	dirtySuffix    = "1 .M N... 100644 100644 100644 a b file.go\n"
	githubListCmd  = "gh pr list --repo github.com/moutansos/op --state open --limit 100 --json " + githubFields
	githubStateCmd = "gh pr view 9 --repo github.com/moutansos/op --json state --jq .state"
)

func gitWorkspace(remoteURL, status string) map[string]response {
	return map[string]response{
		"git rev-parse --show-toplevel":          {output: "/repos/op\n"},
		statusCmd:                                {output: status},
		"git remote":                             {output: "origin\n"},
		ghResolvedCmd:                            failed(""),
		"git config --get branch.feature.remote": {output: "origin\n"},
		"git remote get-url origin":              {output: remoteURL + "\n"},
	}
}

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
	responses := gitWorkspace("git@github.com:moutansos/op.git", cleanFeature+dirtySuffix)
	responses[githubListCmd] = response{output: `[
		{"number": 13, "title": "Fork", "state": "OPEN", "headRefName": "feature", "isCrossRepository": true, "baseRefName": "main"},
		{"number": 12, "title": "Other", "state": "OPEN", "author": {"login": "ben"}, "headRefName": "other", "baseRefName": "main"},
		{"number": 9, "title": "PR \u001b]52;c;ZXZpbA==\u0007viewer", "state": "OPEN", "author": {"login": "ben"}, "url": "https://github.com/moutansos/op/pull/9",
		 "headRefName": "feature", "headRefOid": "abc123", "baseRefName": "main", "isDraft": true, "mergeable": "CONFLICTING", "reviewDecision": "CHANGES_REQUESTED",
		 "body": "line one\r\nline\u001b[2J two",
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
	if workspace.Directory != "/repos/op" || workspace.Branch != "feature" || workspace.UpstreamBranch != "feature" || !workspace.Dirty || workspace.Forge != ForgeGitHub || workspace.Repo != "moutansos/op" {
		t.Fatalf("workspace = %+v", workspace)
	}
	if snapshot.Current != 2 || len(snapshot.PullRequests) != 3 {
		t.Fatalf("current = %d, pulls = %d; the same-named fork PR must not match", snapshot.Current, len(snapshot.PullRequests))
	}
	pull := snapshot.PullRequests[2]
	if pull.State != "open" || !pull.Draft || pull.Mergeable != "conflicts" || pull.ReviewDecision != "changes requested" || pull.Author != "ben" || pull.HeadCommit != "abc123" {
		t.Fatalf("pull = %+v", pull)
	}
	if pull.Title != "PR ]52;c;ZXZpbA==viewer" || pull.Body != "line one\nline[2J two" {
		t.Fatalf("control characters were not removed: title=%q body=%q", pull.Title, pull.Body)
	}
	if pull.Checks != (Checks{Passed: 2, Failed: 1, Pending: 2}) {
		t.Fatalf("checks = %+v", pull.Checks)
	}
	if pull.UpdatedAt.IsZero() {
		t.Fatal("updatedAt was not parsed")
	}
}

func TestLoadMatchesUpstreamBranchName(t *testing.T) {
	responses := gitWorkspace("https://github.com/moutansos/op", "# branch.head feature\n# branch.upstream origin/ben/feature\n")
	responses[githubListCmd] = response{output: `[
		{"number": 1, "headRefName": "feature", "baseRefName": "main"},
		{"number": 2, "headRefName": "ben/feature", "baseRefName": "main"}
	]`}
	snapshot, err := NewWithRunner("/repos/op", &fakeRunner{responses: responses}, allowAll).Load(context.Background())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if snapshot.Current != 1 {
		t.Fatalf("current = %d, want the PR for the tracked branch", snapshot.Current)
	}
}

func TestLoadGiteaUsesTeaWithBranchRemote(t *testing.T) {
	responses := gitWorkspace("", cleanFeature)
	responses["git remote"] = response{output: "origin\nupstream\n"}
	responses["git config --get branch.feature.remote"] = response{output: "upstream\n"}
	responses["git remote get-url upstream"] = response{output: "https://code.msyke.dev/mSyke/agents.git\n"}
	responses["gh auth status --hostname code.msyke.dev"] = failed("not logged in")
	responses["tea pulls list --remote upstream --state open --limit 100 --output json --fields "+giteaFields] = response{output: `[
		{"index": 4, "state": "open", "author": "mSyke", "url": "https://code.msyke.dev/mSyke/agents/pulls/4", "title": "Add thing",
		 "body": "Body", "mergeable": "false", "base": "main", "head": "feature", "updated": "2026-11-25T00:13:36Z"}
	]`}
	runner := &fakeRunner{responses: responses}
	snapshot, err := NewWithRunner("/repos/op", runner, allowAll).Load(context.Background())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	// origin/feature is the upstream, but upstream is the forge remote, so
	// the tracked name does not apply and the local branch name is used.
	if snapshot.Workspace.Forge != ForgeGitea || snapshot.Workspace.Remote != "upstream" || snapshot.Current != 0 {
		t.Fatalf("snapshot = %+v", snapshot)
	}
	pull := snapshot.PullRequests[0]
	if pull.Number != 4 || pull.Mergeable != "not mergeable" || pull.HeadBranch != "feature" || pull.UpdatedAt.IsZero() {
		t.Fatalf("pull = %+v", pull)
	}
}

func TestLoadUsesGitHubForAuthenticatedEnterpriseHost(t *testing.T) {
	responses := gitWorkspace("https://git.example.com/team/app.git", cleanFeature)
	responses["gh auth status --hostname git.example.com"] = response{}
	responses["gh pr list --repo git.example.com/team/app --state open --limit 100 --json "+githubFields] = response{output: "[]"}
	snapshot, err := NewWithRunner("/repos/app", &fakeRunner{responses: responses}, allowAll).Load(context.Background())
	if err != nil || snapshot.Workspace.Forge != ForgeGitHub {
		t.Fatalf("snapshot = %+v, err = %v", snapshot, err)
	}
}

func TestForgeRemoteSelection(t *testing.T) {
	cases := []struct {
		name      string
		remotes   string
		resolved  response
		branchRem response
		branch    string
		want      string
	}{
		{"gh resolved base wins", "origin\nupstream\n", response{output: "remote.upstream.gh-resolved base\n"}, response{output: "origin\n"}, "feature", "upstream"},
		{"URL branch remote falls back to origin", "origin\n", failed(""), response{output: "https://github.com/someone/op.git\n"}, "feature", "origin"},
		{"detached HEAD with only upstream", "upstream\n", failed(""), response{}, "", "upstream"},
	}
	for _, tc := range cases {
		runner := &fakeRunner{responses: map[string]response{
			"git remote":                             {output: tc.remotes},
			ghResolvedCmd:                            tc.resolved,
			"git config --get branch.feature.remote": tc.branchRem,
		}}
		got, err := NewWithRunner("/repos/op", runner, allowAll).forgeRemote(context.Background(), "/repos/op", tc.branch)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.name, got, err, tc.want)
		}
	}
	runner := &fakeRunner{responses: map[string]response{"git remote": {}}}
	if _, err := NewWithRunner("/repos/op", runner, allowAll).forgeRemote(context.Background(), "/repos/op", "main"); !domain.IsCode(err, domain.ErrorCodeNotFound) {
		t.Fatalf("no remotes err = %v", err)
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
		statusCmd: {output: cleanFeature},
		"git show-ref --verify --quiet refs/heads/feature":                                 {},
		"git show-ref --verify --quiet refs/heads/main":                                    {},
		"git merge-base --is-ancestor refs/heads/feature abc123":                           {},
		"gh pr merge 9 --repo github.com/moutansos/op --squash --match-head-commit abc123": {},
		"gh pr merge 9 --repo github.com/moutansos/op --merge --match-head-commit abc123":  {},
		githubStateCmd: {output: "MERGED\n"},
		"git push origin --delete refs/heads/feature": {},
		"git switch main":       {},
		"git pull --ff-only":    {},
		"git branch -D feature": {},
	}
}

var githubWorkspace = Workspace{Directory: "/repos/op", Branch: "feature", Remote: "origin", Host: "github.com", Repo: "moutansos/op", Forge: ForgeGitHub}

func featureRequest(method MergeMethod, deleteBranch bool) MergeRequest {
	return MergeRequest{Number: 9, HeadBranch: "feature", BaseBranch: "main", Method: method, DeleteBranch: deleteBranch, HeadCommit: "abc123"}
}

func TestMergeSquashDeletesBranchesAndReturnsToBase(t *testing.T) {
	runner := &fakeRunner{responses: mergeResponses()}
	result, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, featureRequest(MergeMethodSquash, true))
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	want := []string{
		statusCmd,
		"git show-ref --verify --quiet refs/heads/feature",
		"git merge-base --is-ancestor refs/heads/feature abc123",
		"gh pr merge 9 --repo github.com/moutansos/op --squash --match-head-commit abc123",
		githubStateCmd,
		"git push origin --delete refs/heads/feature",
		statusCmd,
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
	result, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, featureRequest(MergeMethodMerge, false))
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if runner.called("git push origin --delete refs/heads/feature") || runner.called("git branch -D feature") {
		t.Fatalf("branches were deleted: %q", runner.calls)
	}
	if !runner.called("git switch main") || !runner.called("git pull --ff-only") || len(result.Warnings) != 0 {
		t.Fatalf("calls = %q, result = %+v", runner.calls, result)
	}
}

func TestMergeRereadsCheckoutThatBecameDirty(t *testing.T) {
	runner := &fakeRunner{responses: mergeResponses(), queued: map[string][]response{
		statusCmd: {{output: cleanFeature}, {output: cleanFeature + dirtySuffix}},
	}}
	// The workspace was clean when the viewer loaded it.
	result, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, featureRequest(MergeMethodMerge, true))
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if runner.called("git switch main") || runner.called("git branch -D feature") {
		t.Fatalf("dirty checkout was changed: %q", runner.calls)
	}
	if len(result.Warnings) != 2 || !strings.Contains(result.Warnings[0], "uncommitted") || !strings.Contains(result.Warnings[1], "still checked out") {
		t.Fatalf("warnings = %q", result.Warnings)
	}
}

func TestMergeKeepsUnpushedLocalBranchAndAcceptsAutoDeletedRemote(t *testing.T) {
	responses := mergeResponses()
	responses["git merge-base --is-ancestor refs/heads/feature abc123"] = failed("")
	responses["git push origin --delete refs/heads/feature"] = failed("error: unable to delete 'feature': remote ref does not exist")
	runner := &fakeRunner{responses: responses}
	result, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, featureRequest(MergeMethodMerge, true))
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if !strings.Contains(strings.Join(result.Steps, " "), "already deleted") {
		t.Fatalf("steps = %q", result.Steps)
	}
	if runner.called("git branch -D feature") || len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "not in the pull request") {
		t.Fatalf("calls = %q, warnings = %q", runner.calls, result.Warnings)
	}
}

func TestMergeFromUnrelatedBranchOnlyDeletesBranches(t *testing.T) {
	responses := mergeResponses()
	responses[statusCmd] = response{output: "# branch.head other\n# branch.upstream origin/other\n"}
	runner := &fakeRunner{responses: responses}
	workspace := githubWorkspace
	workspace.Branch = "other"
	result, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), workspace, featureRequest(MergeMethodSquash, true))
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if runner.called("git switch main") || runner.called("git pull --ff-only") || !runner.called("git branch -D feature") || len(result.Warnings) != 0 {
		t.Fatalf("calls = %q, result = %+v", runner.calls, result)
	}
}

func TestMergeSwitchFailureKeepsCheckedOutBranch(t *testing.T) {
	responses := mergeResponses()
	responses["git switch main"] = failed("fatal: 'main' is already used by worktree at '/repos/op-main'")
	runner := &fakeRunner{responses: responses}
	result, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, featureRequest(MergeMethodMerge, true))
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if runner.called("git pull --ff-only") || runner.called("git branch -D feature") {
		t.Fatalf("calls = %q", runner.calls)
	}
	if len(result.Warnings) != 2 || !strings.Contains(result.Warnings[0], "already used by worktree") || !strings.Contains(result.Warnings[1], "still checked out") {
		t.Fatalf("warnings = %q", result.Warnings)
	}
}

func TestMergeCreatesTrackingBaseWhenSwitchIsAmbiguous(t *testing.T) {
	responses := mergeResponses()
	responses["git switch main"] = failed("fatal: invalid reference: main")
	responses["git show-ref --verify --quiet refs/heads/main"] = failed("")
	responses["git switch -c main --track origin/main"] = response{}
	runner := &fakeRunner{responses: responses}
	result, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, featureRequest(MergeMethodMerge, false))
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if !runner.called("git switch -c main --track origin/main") || !runner.called("git pull --ff-only") || len(result.Warnings) != 0 {
		t.Fatalf("calls = %q, result = %+v", runner.calls, result)
	}
}

func TestMergeKeepsForkBranches(t *testing.T) {
	runner := &fakeRunner{responses: mergeResponses()}
	request := featureRequest(MergeMethodSquash, true)
	request.CrossRepository = true
	result, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, request)
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	for _, call := range []string{"git push origin --delete refs/heads/feature", "git branch -D feature", "git switch main"} {
		if runner.called(call) {
			t.Fatalf("fork PR ran %q: %q", call, runner.calls)
		}
	}
	if len(result.Warnings) != 1 || !strings.Contains(result.Warnings[0], "fork") {
		t.Fatalf("warnings = %q", result.Warnings)
	}
}

func TestMergeQueuedOnGitHubLeavesEverythingAlone(t *testing.T) {
	responses := mergeResponses()
	responses[githubStateCmd] = response{output: "OPEN\n"}
	runner := &fakeRunner{responses: responses}
	result, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, featureRequest(MergeMethodMerge, true))
	if err != nil {
		t.Fatalf("merge: %v", err)
	}
	if runner.called("git push origin --delete refs/heads/feature") || runner.called("git switch main") {
		t.Fatalf("queued merge changed branches: %q", runner.calls)
	}
	if !strings.Contains(strings.Join(result.Steps, " "), "not merged it yet") || len(result.Warnings) != 1 {
		t.Fatalf("result = %+v", result)
	}
}

func TestMergeFailureStopsBeforeLocalChanges(t *testing.T) {
	responses := mergeResponses()
	responses["gh pr merge 9 --repo github.com/moutansos/op --merge --match-head-commit abc123"] = failed("X Pull request is not mergeable: the base branch policy prohibits the merge.")
	runner := &fakeRunner{responses: responses}
	_, err := NewWithRunner("/repos/op", runner, allowAll).Merge(context.Background(), githubWorkspace, featureRequest(MergeMethodMerge, true))
	if err == nil || !strings.Contains(err.Error(), "not mergeable") {
		t.Fatalf("err = %v", err)
	}
	if runner.called("git push origin --delete refs/heads/feature") || runner.called("git switch main") {
		t.Fatalf("local changes after failed merge: %q", runner.calls)
	}
}

func TestMergeGiteaFromBaseBranchPullsOnly(t *testing.T) {
	runner := &fakeRunner{responses: map[string]response{
		statusCmd: {output: cleanMain},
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

func TestMergeGiteaChecksLocalBranchAgainstRemoteTracking(t *testing.T) {
	runner := &fakeRunner{responses: map[string]response{
		statusCmd: {output: cleanMain},
		"git show-ref --verify --quiet refs/heads/feature":                            {},
		"git merge-base --is-ancestor refs/heads/feature refs/remotes/origin/feature": {},
		"tea pulls merge --remote origin --style merge 4":                             {},
		"git push origin --delete refs/heads/feature":                                 {},
		"git pull --ff-only":    {},
		"git branch -D feature": {},
	}}
	workspace := Workspace{Directory: "/repos/agents", Branch: "main", Remote: "origin", Host: "code.msyke.dev", Repo: "mSyke/agents", Forge: ForgeGitea}
	result, err := NewWithRunner("/repos/agents", runner, allowAll).Merge(context.Background(), workspace, MergeRequest{
		Number: 4, HeadBranch: "feature", BaseBranch: "main", Method: MergeMethodMerge, DeleteBranch: true,
	})
	if err != nil || !runner.called("git branch -D feature") || len(result.Warnings) != 0 {
		t.Fatalf("err = %v, calls = %q, result = %+v", err, runner.calls, result)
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
