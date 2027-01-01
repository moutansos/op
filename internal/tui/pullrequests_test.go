package tui

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/moutansos/op/internal/pullrequest"
	"github.com/muesli/termenv"
)

type fakePullRequests struct {
	snapshots []pullrequest.Snapshot
	loadErrs  []error
	loads     int
	merges    []pullrequest.MergeRequest
	result    pullrequest.MergeResult
	mergeErr  error
	checks    []pullrequest.Check
	checksErr error
	// checksFor answers Checks when set, by pull request number.
	checksFor  map[int][]pullrequest.Check
	checkLoads int
	files      []pullrequest.DiffFile
	diffLoads  int
	job        pullrequest.Job
	jobLoads   []int64
}

func (f *fakePullRequests) Load(context.Context) (pullrequest.Snapshot, error) {
	snapshot := f.snapshots[min(f.loads, len(f.snapshots)-1)]
	var err error
	if f.loads < len(f.loadErrs) {
		err = f.loadErrs[f.loads]
	}
	f.loads++
	return snapshot, err
}

func (f *fakePullRequests) Merge(_ context.Context, _ pullrequest.Workspace, request pullrequest.MergeRequest) (pullrequest.MergeResult, error) {
	f.merges = append(f.merges, request)
	return f.result, f.mergeErr
}

func (f *fakePullRequests) Checks(_ context.Context, _ pullrequest.Workspace, pull pullrequest.PullRequest) ([]pullrequest.Check, error) {
	f.checkLoads++
	if f.checksFor != nil {
		return f.checksFor[pull.Number], f.checksErr
	}
	return f.checks, f.checksErr
}

func (f *fakePullRequests) Diff(context.Context, pullrequest.Workspace, pullrequest.PullRequest) ([]pullrequest.DiffFile, error) {
	f.diffLoads++
	return f.files, nil
}

func (f *fakePullRequests) Job(_ context.Context, _ pullrequest.Workspace, check pullrequest.Check) (pullrequest.Job, error) {
	f.jobLoads = append(f.jobLoads, check.JobID)
	return f.job, nil
}

func samplePullRequests(current int) pullrequest.Snapshot {
	return pullrequest.Snapshot{
		Workspace: pullrequest.Workspace{Branch: "feature", Repo: "moutansos/op"},
		PullRequests: []pullrequest.PullRequest{
			{Number: 12, Title: "Other change", HeadBranch: "other", BaseBranch: "main", State: "open"},
			{Number: 9, Title: "PR viewer", HeadBranch: "feature", BaseBranch: "main", State: "open",
				Body:   "## Summary\n- Adds the `viewer`.\n- [x] tested",
				Checks: pullrequest.Checks{Passed: 3, Failed: 1}},
		},
		Current: current,
	}
}

// drain executes a command, including batches, feeding every message back.
// Ticks are skipped so tests never wait on timers.
func drain(t *testing.T, model tea.Model, cmd tea.Cmd) tea.Model {
	t.Helper()
	if cmd == nil {
		return model
	}
	switch msg := cmd().(type) {
	case nil, prChecksTickMsg, ciLiveTick:
		return model
	case tea.BatchMsg:
		for _, inner := range msg {
			model = drain(t, model, inner)
		}
		return model
	default:
		var next tea.Cmd
		model, next = model.Update(msg)
		return drain(t, model, next)
	}
}

func press(t *testing.T, model tea.Model, keys ...string) tea.Model {
	t.Helper()
	for _, key := range keys {
		var msg tea.KeyMsg
		switch key {
		case "enter":
			msg = tea.KeyMsg{Type: tea.KeyEnter}
		case "esc":
			msg = tea.KeyMsg{Type: tea.KeyEsc}
		case "tab":
			msg = tea.KeyMsg{Type: tea.KeyTab}
		default:
			msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)}
		}
		var cmd tea.Cmd
		model, cmd = model.Update(msg)
		model = drain(t, model, cmd)
	}
	return model
}

func plain(model tea.Model) string { return ansi.Strip(model.View()) }

func loadedPullRequestModel(t *testing.T, service *fakePullRequests) tea.Model {
	t.Helper()
	model := newPullRequestModel(context.Background(), service)
	model.refreshInterval = 0
	var next tea.Model = model
	next, _ = next.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	return drain(t, next, model.Init())
}

func TestPullRequestViewerOpensCurrentBranchPullRequest(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(1)}}
	model := loadedPullRequestModel(t, service)
	view := plain(model)
	for _, want := range []string{"#9 PR viewer", "OPEN", "feature → main", "1 Overview", "Summary", "• Adds the viewer.", "✓ tested", "1 failed, 3 passed"} {
		if !strings.Contains(view, want) {
			t.Fatalf("detail view is missing %q:\n%s", want, view)
		}
	}
	if service.checkLoads != 1 {
		t.Fatalf("checks loads = %d, want the current PR's checks loaded on open", service.checkLoads)
	}

	model = press(t, model, "esc")
	view = plain(model)
	if !strings.Contains(view, "#12") || !strings.Contains(view, "● #9") {
		t.Fatalf("list view =\n%s", view)
	}
}

func TestPullRequestViewerListsWhenBranchHasNoPullRequest(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(-1)}}
	model := loadedPullRequestModel(t, service)
	view := plain(model)
	if !strings.Contains(view, "No open pull request for feature.") || strings.Contains(view, "Summary") {
		t.Fatalf("list view =\n%s", view)
	}
	model = press(t, model, "j", "enter")
	if view := plain(model); !strings.Contains(view, "Adds the viewer.") {
		t.Fatalf("enter did not open the selected pull request:\n%s", view)
	}
}

func TestPullRequestViewerConfirmsBeforeMerging(t *testing.T) {
	after := samplePullRequests(-1)
	after.PullRequests = after.PullRequests[:1]
	after.Workspace.Branch = "main"
	service := &fakePullRequests{
		snapshots: []pullrequest.Snapshot{samplePullRequests(1), after},
		result:    pullrequest.MergeResult{Steps: []string{"Squash-merged #9 into main."}, Warnings: []string{"Could not pull main: offline"}},
	}
	model := loadedPullRequestModel(t, service)

	model = press(t, model, "S")
	if view := plain(model); !strings.Contains(view, "Squash-merge #9 into main and delete feature? Then switch to main and pull. [y/N]") {
		t.Fatalf("confirmation view =\n%s", view)
	}
	model = press(t, model, "n")
	if len(service.merges) != 0 || strings.Contains(plain(model), "[y/N]") {
		t.Fatal("declining still merged or left the prompt open")
	}

	model = press(t, model, "S")
	model, cmd := model.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	if !strings.Contains(plain(model), "Merging…") {
		t.Fatalf("merging view =\n%s", plain(model))
	}
	model = drain(t, model, cmd)
	want := pullrequest.MergeRequest{Number: 9, HeadBranch: "feature", BaseBranch: "main", Method: pullrequest.MergeMethodSquash, DeleteBranch: true}
	if len(service.merges) != 1 || service.merges[0] != want {
		t.Fatalf("merges = %+v", service.merges)
	}
	view := plain(model)
	if !strings.Contains(view, "Squash-merged #9 into main.") || !strings.Contains(view, "Could not pull main: offline") || !strings.Contains(view, "on main") {
		t.Fatalf("result view =\n%s", view)
	}
	if service.loads != 2 {
		t.Fatalf("loads = %d, want a refresh after merging", service.loads)
	}
}

func TestPullRequestViewerShowsMergeErrors(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(1)}, mergeErr: errors.New("not mergeable")}
	model := loadedPullRequestModel(t, service)
	model = press(t, model, "m", "y")
	if view := plain(model); !strings.Contains(view, "not mergeable") || !strings.Contains(view, "#9 PR viewer") {
		t.Fatalf("error view =\n%s", view)
	}
	if service.loads != 1 {
		t.Fatalf("loads = %d, a failed merge should not refresh", service.loads)
	}
}

func TestPullRequestViewerIgnoresMergeKeysInList(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(-1)}}
	model := press(t, loadedPullRequestModel(t, service), "m")
	if strings.Contains(plain(model), "[y/N]") {
		t.Fatal("merge prompt opened from the list")
	}
}

func TestPullRequestViewerEnterDoesNotConfirm(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(1)}}
	model := press(t, loadedPullRequestModel(t, service), "m", "enter")
	if len(service.merges) != 0 || !strings.Contains(plain(model), "[y/N]") {
		t.Fatal("enter confirmed a [y/N] prompt")
	}
}

func TestPullRequestViewerKeepsMergeResultWhenRefreshFails(t *testing.T) {
	service := &fakePullRequests{
		snapshots: []pullrequest.Snapshot{samplePullRequests(1)},
		loadErrs:  []error{nil, errors.New("gh: network unreachable")},
		result:    pullrequest.MergeResult{Steps: []string{"Merged #9 into main."}, Warnings: []string{"Kept local branch feature."}},
	}
	model := press(t, loadedPullRequestModel(t, service), "m", "y")
	view := plain(model)
	for _, want := range []string{"Merged #9 into main.", "Kept local branch feature.", "network unreachable"} {
		if !strings.Contains(view, want) {
			t.Fatalf("view is missing %q:\n%s", want, view)
		}
	}
}

func TestPullRequestViewerDropsConfirmationWhenPullRequestDisappears(t *testing.T) {
	gone := samplePullRequests(-1)
	gone.PullRequests = gone.PullRequests[:1]
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(1), gone}}
	model := press(t, loadedPullRequestModel(t, service), "m")
	model = drain(t, model, model.(pullRequestModel).loadCmd())
	if view := plain(model); strings.Contains(view, "[y/N]") || strings.Contains(view, "#0") {
		t.Fatalf("stale confirmation survived the refresh:\n%s", view)
	}
}

func TestPullRequestViewerRefusesDraftMerge(t *testing.T) {
	snapshot := samplePullRequests(1)
	snapshot.PullRequests[1].Draft = true
	model := press(t, loadedPullRequestModel(t, &fakePullRequests{snapshots: []pullrequest.Snapshot{snapshot}}), "s")
	if view := plain(model); strings.Contains(view, "[y/N]") || !strings.Contains(view, "draft") || !strings.Contains(view, "DRAFT") {
		t.Fatalf("draft view =\n%s", view)
	}
}

func TestPullRequestViewerPromptReflectsDirtyCheckoutAndForks(t *testing.T) {
	snapshot := samplePullRequests(1)
	snapshot.Workspace.Dirty = true
	model := press(t, loadedPullRequestModel(t, &fakePullRequests{snapshots: []pullrequest.Snapshot{snapshot}}), "m")
	if view := plain(model); !strings.Contains(view, "feature has uncommitted changes and stays checked out") {
		t.Fatalf("dirty prompt =\n%s", view)
	}

	snapshot = samplePullRequests(-1)
	snapshot.PullRequests[1].CrossRepository = true
	model = press(t, loadedPullRequestModel(t, &fakePullRequests{snapshots: []pullrequest.Snapshot{snapshot}}), "j", "enter", "M")
	if view := plain(model); !strings.Contains(view, "in a fork and will be kept") || !strings.Contains(view, "FORK") {
		t.Fatalf("fork prompt =\n%s", view)
	}
}

func TestPullRequestViewerClampsOverviewScroll(t *testing.T) {
	snapshot := samplePullRequests(1)
	snapshot.PullRequests[1].Body = strings.Repeat("line\n", 100)
	model := press(t, loadedPullRequestModel(t, &fakePullRequests{snapshots: []pullrequest.Snapshot{snapshot}}), "G")
	bottom := model.(pullRequestModel).scroll
	if bottom <= 0 {
		t.Fatalf("scroll = %d", bottom)
	}
	if model = press(t, model, "j"); model.(pullRequestModel).scroll != bottom {
		t.Fatal("scrolled past the end")
	}
	model, _ = model.Update(tea.WindowSizeMsg{Width: 120, Height: 300})
	if model.(pullRequestModel).scroll != 0 {
		t.Fatalf("scroll = %d after growing past the content", model.(pullRequestModel).scroll)
	}
	if model = press(t, model, "k"); model.(pullRequestModel).scroll != 0 {
		t.Fatal("scrolled above the top")
	}
}

func sampleChecks() []pullrequest.Check {
	return []pullrequest.Check{
		{Name: "Integration", Workflow: "CI", State: pullrequest.CheckFail, HasJob: true, RunID: 1, JobID: 33, Description: "exit 1"},
		{Name: "codecov", State: pullrequest.CheckPending, Link: "https://codecov.io/x"},
		{Name: "Race tests", Workflow: "CI", State: pullrequest.CheckPass, HasJob: true, RunID: 1, JobID: 22},
	}
}

func TestPullRequestViewerChecksTabAndJobLog(t *testing.T) {
	log := "2026-11-29T05:46:54.98Z ##[group]Run go test\n" +
		"[command]/usr/bin/go test ./...\n" +
		"ok   pkg/a\n" +
		"##[endgroup]\n" +
		"--- FAIL: TestThing (0.2s)\n" +
		"##[error]Process completed with exit code 1.\n"
	service := &fakePullRequests{
		snapshots: []pullrequest.Snapshot{samplePullRequests(1)},
		checks:    sampleChecks(),
		job: pullrequest.Job{Name: "Integration", State: pullrequest.CheckFail, Log: log, Steps: []pullrequest.Step{
			{Name: "Set up job", State: pullrequest.CheckPass}, {Name: "Run tests", State: pullrequest.CheckFail},
		}},
	}
	model := loadedPullRequestModel(t, service)
	if view := plain(model); !strings.Contains(view, "2 Checks ✗1 ●1 ✓1") || !strings.Contains(view, "✗ Integration") {
		t.Fatalf("overview should summarize loaded checks:\n%s", view)
	}

	model = press(t, model, "2")
	view := plain(model)
	for _, want := range []string{"✗  Integration", "●  codecov", "running", "↗", "✓  Race tests", "enter log"} {
		if !strings.Contains(view, want) {
			t.Fatalf("checks tab is missing %q:\n%s", want, view)
		}
	}

	model = press(t, model, "j", "enter")
	if !strings.Contains(plain(model), "not an Actions job") || len(service.jobLoads) != 0 {
		t.Fatalf("external check opened a log:\n%s", plain(model))
	}

	model = press(t, model, "k", "enter")
	view = plain(model)
	for _, want := range []string{"Checks › ✗ Integration", "✓ Set up job", "✗ Run tests", "▸ Run go test", "$ /usr/bin/go test ./...", "--- FAIL: TestThing", "✗ Process completed with exit code 1."} {
		if !strings.Contains(view, want) {
			t.Fatalf("job view is missing %q:\n%s", want, view)
		}
	}
	if strings.Contains(view, "2026-11-29T") || strings.Contains(view, "##[") {
		t.Fatalf("log markers were not cleaned:\n%s", view)
	}
	if len(service.jobLoads) != 1 || service.jobLoads[0] != 33 {
		t.Fatalf("job loads = %v", service.jobLoads)
	}

	model = press(t, model, "esc")
	if view := plain(model); !strings.Contains(view, "✗  Integration") || model.(pullRequestModel).screen != prDetailScreen {
		t.Fatalf("esc did not return to the checks tab:\n%s", view)
	}
	model = press(t, model, "enter")
	if len(service.jobLoads) != 1 {
		t.Fatalf("reopening a loaded job fetched it again: %v", service.jobLoads)
	}
}

func TestPullRequestViewerChecksErrorAndEmpty(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(1)}, checksErr: errors.New("HTTP 502")}
	model := press(t, loadedPullRequestModel(t, service), "2")
	if view := plain(model); !strings.Contains(view, "HTTP 502") {
		t.Fatalf("checks error view =\n%s", view)
	}
	service = &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(1)}}
	model = press(t, loadedPullRequestModel(t, service), "2")
	if view := plain(model); !strings.Contains(view, "No checks reported") {
		t.Fatalf("empty checks view =\n%s", view)
	}
}

func TestPullRequestViewerRefreshesRunningChecks(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(1)}, checks: sampleChecks()}
	model := loadedPullRequestModel(t, service)
	clock := time.Unix(1000, 0)
	viewer := model.(pullRequestModel)
	viewer.refreshInterval, viewer.now = 10*time.Second, func() time.Time { return clock }
	model = drain(t, viewer, viewer.loadChecksCmd(true))
	loads := service.checkLoads

	// What a tick does, without waiting on its timer.
	tick := func() {
		model = drain(t, model, model.(pullRequestModel).refreshRunningCmd())
	}
	tick()
	if service.checkLoads != loads {
		t.Fatal("refreshed before the interval passed")
	}
	clock = clock.Add(10 * time.Second)
	tick()
	if service.checkLoads != loads+1 {
		t.Fatalf("check loads = %d, want a refresh while one is pending", service.checkLoads)
	}
	// Nothing changed, so the next refresh waits twice as long.
	clock = clock.Add(10 * time.Second)
	tick()
	if service.checkLoads != loads+1 {
		t.Fatal("unchanged checks did not back off")
	}
	clock = clock.Add(10 * time.Second)
	tick()
	if service.checkLoads != loads+2 {
		t.Fatalf("check loads = %d after the backoff", service.checkLoads)
	}
	service.checks = sampleChecks()[2:]
	model = drain(t, model, model.(pullRequestModel).loadChecksCmd(true))
	loads = service.checkLoads
	clock = clock.Add(time.Hour)
	tick()
	if service.checkLoads != loads {
		t.Fatal("finished checks kept refreshing")
	}
}

func sampleDiff() []pullrequest.DiffFile {
	return pullrequest.ParseDiff([]byte("diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,3 +1,3 @@ func a() {\n keep\n-old line\n+new line\n tail\n" +
		"diff --git a/docs/b.md b/docs/b.md\nnew file mode 100644\n--- /dev/null\n+++ b/docs/b.md\n@@ -0,0 +1,2 @@\n+# Title\n+text\n"))
}

func TestPullRequestViewerDiffTab(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(1)}, files: sampleDiff()}
	model := loadedPullRequestModel(t, service)
	if service.diffLoads != 0 {
		t.Fatal("diff loaded before its tab was opened")
	}
	model = press(t, model, "3")
	view := plain(model)
	for _, want := range []string{"Files (2)", "├─ M a.go", "└─ docs/", "    └─ A b.md", "3 Diff 2", "+3 −1 in 2 files", "⋯ func a() {", "    1    1   keep", "    2      - old line", "         2 + new line"} {
		if !strings.Contains(view, want) {
			t.Fatalf("diff view is missing %q:\n%s", want, view)
		}
	}

	model = press(t, model, "n")
	state := model.(pullRequestModel)
	if state.scroll != state.diffs[9].starts[1] {
		t.Fatalf("n scrolled to %d, want the second file", state.scroll)
	}
	model = press(t, model, "p")
	if model.(pullRequestModel).scroll != 0 {
		t.Fatal("p did not return to the first file")
	}

	// Narrow terminals drop the file tree and keep the file header pinned.
	model, _ = model.Update(tea.WindowSizeMsg{Width: 70, Height: 30})
	model = press(t, model, "j")
	view = plain(model)
	if strings.Contains(view, "Files (2)") || !strings.Contains(view, "M  a.go  +1 −1") {
		t.Fatalf("narrow diff view =\n%s", view)
	}

	model = press(t, model, "tab", "tab")
	if model.(pullRequestModel).tab != prChecksTab {
		t.Fatalf("tab = %d, want tab to cycle to Checks", model.(pullRequestModel).tab)
	}
	if service.diffLoads != 1 {
		t.Fatalf("diff loads = %d", service.diffLoads)
	}
}

func TestDiffTreeGroupsInterleavedPathsAndTracksFileJumps(t *testing.T) {
	defer lipgloss.SetColorProfile(lipgloss.ColorProfile())
	lipgloss.SetColorProfile(termenv.ANSI256)

	files := []pullrequest.DiffFile{
		{Path: "src/api/main.go"},
		{Path: "README.md", Status: pullrequest.DiffDeleted, Deletions: 3},
		{Path: "src/main.go"},
		{Path: "src/api/new.go", OldPath: "old.go", Status: pullrequest.DiffRenamed},
	}
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(1)}, files: files}
	model := press(t, loadedPullRequestModel(t, service), "d")
	state := model.(pullRequestModel).diffs[9]
	lines := renderDiffSidebar(state, 0, 33, 7)
	want := []string{
		" Files (4)",
		" ├─ src/",
		" │  ├─ api/",
		" │  │  ├─ M main.go +0 −0",
		" │  │  └─ R new.go +0 −0",
		" │  └─ M main.go +0 −0",
		" └─ D README.md +0 −3",
	}
	for i, line := range lines {
		if got := collapseSpaces(ansi.Strip(line)); got != collapseSpaces(want[i]) {
			t.Fatalf("sidebar row %d = %q, want %q", i, got, want[i])
		}
	}

	// The same row should be highlighted in the full tree and in a viewport
	// with space for just one entry, including across a file boundary.
	for _, step := range []struct {
		key string
		row int
	}{{"n", 6}, {"n", 5}, {"n", 4}, {"p", 5}, {"k", 6}, {"j", 5}} {
		model = press(t, model, step.key)
		viewer := model.(pullRequestModel)
		highlight := selectorSelectedStyle.Render(ansi.Strip(lines[step.row]))
		full := viewer.renderDiff(state, 100, 7)
		short := viewer.renderDiff(state, 100, 2)
		if !strings.HasPrefix(full[step.row], highlight) || !strings.HasPrefix(short[1], highlight) {
			t.Fatalf("after %s, want highlight on %q; full = %q, short = %q", step.key, want[step.row], full[step.row], short[1])
		}
	}
}

func TestDiffTreeAlignsSiblingsAndEscapesControlCharacters(t *testing.T) {
	files := []pullrequest.DiffFile{
		{Path: "a/b/c/d/x\ty", Additions: 1, Deletions: 1},
		{Path: "a/b/c/d/z", Additions: 100, Deletions: 100},
		{Path: "dir\nname/file\x1b"},
	}
	state := &prDiff{files: files, tree: buildDiffTree(files)}
	lines := renderDiffSidebar(state, 0, 33, 9)
	for i, line := range lines {
		lines[i] = ansi.Strip(line)
		if ansi.StringWidth(line) != 33 || strings.ContainsAny(lines[i], "\t\n\x1b") {
			t.Fatalf("invalid sidebar line: %q", line)
		}
	}
	if !strings.Contains(lines[5], `M x\ty`) || strings.Index(lines[5], "M ") != strings.Index(lines[6], "M ") {
		t.Fatalf("misaligned siblings: %q, %q", lines[5], lines[6])
	}
	if !strings.Contains(lines[7], `dir\nname/`) || !strings.Contains(lines[8], `file\x1b`) {
		t.Fatalf("missing escapes: %q, %q", lines[7], lines[8])
	}
}

func TestDiffTreeFitsDeepAndWideNames(t *testing.T) {
	files := []pullrequest.DiffFile{
		{Path: strings.Repeat("dir/", 20) + "資料資料資料資料.go", Additions: 12345, Deletions: 6789},
		{Path: "other.go"},
	}
	state := &prDiff{files: files, tree: buildDiffTree(files)}
	lines := renderDiffSidebar(state, 0, 33, 23)
	for _, line := range lines {
		if ansi.StringWidth(line) != 33 || strings.Contains(line, "\n") {
			t.Fatalf("sidebar row does not fit: %q", line)
		}
	}
	if got := collapseSpaces(ansi.Strip(lines[21])); !strings.Contains(got, "M …") || !strings.HasSuffix(got, "料.go +12345 −6789") {
		t.Fatalf("truncated file = %q", got)
	}
}

func TestParseLogMarks(t *testing.T) {
	lines, errs, groups := parseLog("::group::Run A\nx\n::endgroup::\n::add-matcher::/tmp/m.json\npanic: boom\n::group::Run B\n")
	if len(lines) != 5 || lines[0].text != "▸ Run A" || lines[2].kind != logDim || lines[3].kind != logError || lines[4].text != "▸ Run B" {
		t.Fatalf("lines = %+v", lines)
	}
	if len(errs) != 1 || errs[0] != 3 || len(groups) != 2 || groups[1] != 4 {
		t.Fatalf("errors = %v, groups = %v", errs, groups)
	}
	if got := nextMarkScroll([]int{10, 40}, 0, 3, true); got != 7 {
		t.Fatalf("next = %d", got)
	}
	if got := nextMarkScroll([]int{10, 40}, 37, 3, false); got != 7 {
		t.Fatalf("previous = %d", got)
	}
}

func TestMarkdownLines(t *testing.T) {
	lines := markdownLines("# Title\n- item with `code` and **bold**\n- [ ] todo\n> quoted\n```\nfmt.Println()\n```", 60)
	got := ansi.Strip(strings.Join(lines, "\n"))
	for _, want := range []string{"Title", "• item with code and bold", "☐ todo", "▎ quoted", "│ fmt.Println()"} {
		if !strings.Contains(got, want) {
			t.Fatalf("markdown is missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "```") || strings.Contains(got, "**") || strings.Contains(got, "#") {
		t.Fatalf("markdown syntax leaked:\n%s", got)
	}
}

func TestPullRequestViewerListShowsLoadedChecks(t *testing.T) {
	snapshot := samplePullRequests(1)
	snapshot.PullRequests[1].Checks = pullrequest.Checks{} // Gitea lists no checks
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{snapshot}, checks: sampleChecks()}
	model := press(t, loadedPullRequestModel(t, service), "esc")
	if view := plain(model); !strings.Contains(view, "✗1 ●1 ✓1") {
		t.Fatalf("list does not show loaded checks:\n%s", view)
	}
}

func TestPullRequestViewerReloadsChecksWhenHeadMoves(t *testing.T) {
	before := samplePullRequests(1)
	before.PullRequests[1].HeadCommit = "old"
	after := samplePullRequests(1)
	after.PullRequests[1].HeadCommit = "new"
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{before, after}, checks: sampleChecks()}
	model := loadedPullRequestModel(t, service)
	if service.checkLoads != 1 {
		t.Fatalf("check loads = %d", service.checkLoads)
	}
	// A result for the old head that arrives late is dropped.
	stale := prChecksLoadedMsg{number: 9, head: "old", checks: sampleChecks()[:1]}
	model = press(t, model, "r")
	if service.checkLoads != 3 {
		t.Fatalf("check loads = %d, want a forced refresh and a reload for the new head", service.checkLoads)
	}
	if got := model.(pullRequestModel).checks[9].head; got != "new" {
		t.Fatalf("checks head = %q", got)
	}
	model, _ = model.Update(stale)
	if got := len(model.(pullRequestModel).checks[9].checks); got != 3 {
		t.Fatalf("stale result replaced the checks: %d", got)
	}
}

func TestPullRequestViewerLateChecksForAnotherPullRequestKeepCursor(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(1)}, checksFor: map[int][]pullrequest.Check{9: sampleChecks()}}
	model := press(t, loadedPullRequestModel(t, service), "2", "j", "j")
	if model.(pullRequestModel).checkCursor != 2 {
		t.Fatalf("cursor = %d", model.(pullRequestModel).checkCursor)
	}
	viewer := model.(pullRequestModel)
	viewer.checks[12] = &prChecks{loading: true}
	model, _ = viewer.Update(prChecksLoadedMsg{number: 12, checks: nil})
	if model.(pullRequestModel).checkCursor != 2 {
		t.Fatal("a result for another pull request moved the cursor")
	}
	// A refresh that re-sorts the checks keeps the cursor on Race tests.
	service.checksFor[9] = []pullrequest.Check{sampleChecks()[2], sampleChecks()[0], sampleChecks()[1]}
	model = press(t, model, "r")
	viewer = model.(pullRequestModel)
	if got := viewer.checks[9].checks[viewer.checkCursor].Name; got != "Race tests" {
		t.Fatalf("cursor moved to %q", got)
	}
}

func TestPullRequestViewerStreamsWaitingJobLog(t *testing.T) {
	service := &fakePullRequests{
		snapshots: []pullrequest.Snapshot{samplePullRequests(1)},
		checks:    sampleChecks(),
		job:       pullrequest.Job{State: pullrequest.CheckPending, LogError: "The log is not available yet: HTTP 404: job not started"},
	}
	clock := time.Unix(1000, 0)
	viewer := loadedPullRequestModel(t, service).(pullRequestModel)
	viewer.now = func() time.Time { return clock }
	model := press(t, viewer, "2", "enter")
	if view := plain(model); !strings.Contains(view, "Waiting for the log") || !strings.Contains(view, "job not started") {
		t.Fatalf("waiting job view:\n%s", view)
	}
	tick := func(elapsed time.Duration) int {
		clock = clock.Add(elapsed)
		loads := len(service.jobLoads)
		model = drain(t, model, model.(pullRequestModel).refreshRunningCmd())
		return len(service.jobLoads) - loads
	}
	if tick(time.Second) != 0 || tick(time.Second) != 1 {
		t.Fatal("waiting job was not re-read after the live refresh interval")
	}
	// Nothing changed, so the next read waits twice as long.
	if tick(2*time.Second) != 0 || tick(2*time.Second) != 1 {
		t.Fatal("unchanged job did not back off")
	}
	service.job = pullrequest.Job{State: pullrequest.CheckPending, Log: "go test ./...\n"}
	if tick(4*time.Second) != 0 || tick(4*time.Second) != 1 || !strings.Contains(plain(model), "go test ./...") {
		t.Fatalf("started job's log did not appear:\n%s", plain(model))
	}
	if tick(liveLogRefresh) != 1 {
		t.Fatal("a changed log did not reset the backoff")
	}

	// A job that finishes before its log is served is read a few more times.
	service.job = pullrequest.Job{State: pullrequest.CheckPass, LogError: "The log is not available yet: HTTP 404: Not Found"}
	reads := 0
	for range 20 {
		reads += tick(maxLiveLogBackoff)
	}
	if reads != maxLateLogReads+1 {
		t.Fatalf("finished job without a log was read %d times", reads)
	}
	service.job.Log, service.job.LogError = "done\n", ""
	model = press(t, model, "r")
	if !strings.Contains(plain(model), "done") {
		t.Fatalf("r did not read the late log:\n%s", plain(model))
	}
}

func TestLiveFollowPacesReads(t *testing.T) {
	var f liveFollow
	waits := []time.Duration{f.record(liveProgressed, liveLogRefresh)}
	for range 5 {
		waits = append(waits, f.record(liveSame, liveLogRefresh))
	}
	waits = append(waits, f.record(liveGrew, liveLogRefresh), f.record(liveProgressed, azureLiveLogRefresh))
	want := []time.Duration{2 * time.Second, 4 * time.Second, 8 * time.Second, 15 * time.Second, 15 * time.Second, 15 * time.Second, 15 * time.Second, 6 * time.Second}
	if !slices.Equal(waits, want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}

	running := pullrequest.Job{State: pullrequest.CheckPending}
	f.recordJob(pullrequest.Job{}, running, liveLogRefresh)
	for range maxIdleLiveReads - 1 {
		f.recordJob(running, running, liveLogRefresh)
	}
	if !f.follows(running) {
		t.Fatal("stopped following before the idle limit")
	}
	f.recordJob(running, running, liveLogRefresh)
	if f.follows(running) {
		t.Fatal("kept following a job that never changes")
	}

	// A finished job without a log is only followed if it was seen running.
	late := pullrequest.Job{State: pullrequest.CheckPass, LogError: "not yet"}
	if (liveFollow{}).follows(late) || !(liveFollow{ran: true}).follows(late) || (liveFollow{ran: true}).follows(pullrequest.Job{State: pullrequest.CheckPass, Log: "x"}) {
		t.Fatal("wrong follow decision for a finished job")
	}

	// The same instant in a zone decoded twice is no change.
	at := time.Date(2026, 12, 16, 10, 0, 0, 0, time.FixedZone("", 5*3600+1800))
	again := at.In(time.FixedZone("", 5*3600+1800))
	shown := pullrequest.Job{Steps: []pullrequest.Step{{Name: "build", StartedAt: at}}}
	read := pullrequest.Job{Steps: []pullrequest.Step{{Name: "build", StartedAt: again}}}
	if at == again || compareJobs(shown, read) != liveSame || !sameCheck(pullrequest.Check{StartedAt: at}, pullrequest.Check{StartedAt: again}) {
		t.Fatal("equal instants compared as changed")
	}
}

func TestPullRequestViewerFollowsRunningJobLog(t *testing.T) {
	service := &fakePullRequests{
		snapshots: []pullrequest.Snapshot{samplePullRequests(1)},
		checks:    sampleChecks(),
		job:       pullrequest.Job{State: pullrequest.CheckPending, Log: strings.Repeat("step\n", 100)},
	}
	model := press(t, loadedPullRequestModel(t, service), "2", "enter")
	viewer := model.(pullRequestModel)
	if viewer.scroll != 100-viewer.bodyHeight() {
		t.Fatalf("running job opened at %d, want the end", viewer.scroll)
	}
	service.job.Log = strings.Repeat("step\n", 150)
	model = press(t, model, "r")
	viewer = model.(pullRequestModel)
	if viewer.scroll != 150-viewer.bodyHeight() {
		t.Fatalf("refresh left the log at %d, want it to follow the end", viewer.scroll)
	}
	service.job = pullrequest.Job{State: pullrequest.CheckFail, Log: strings.Repeat("step\n", 120) + "panic: boom\n" + strings.Repeat("after\n", 50)}
	model = press(t, model, "r")
	if got := model.(pullRequestModel).scroll; got != 117 {
		t.Fatalf("failed job at %d, want its first error", got)
	}
}

func TestPullRequestsOpenSessionPullRequestFirst(t *testing.T) {
	const base = "https://github.com/moutansos/op/pull/"
	for name, tc := range map[string]struct {
		current int
		session SessionPullRequests
		want    int // 0 stays on the list
	}{
		"created over the checked-out branch":   {current: 1, session: SessionPullRequests{Created: []string{base + "12"}}, want: 12},
		"newest created still open":             {current: -1, session: SessionPullRequests{Created: []string{base + "40", base + "9", base + "12"}}, want: 9},
		"host case differs":                     {current: 1, session: SessionPullRequests{Created: []string{"https://GitHub.com/moutansos/op/pull/12"}}, want: 12},
		"created ones closed":                   {current: 1, session: SessionPullRequests{Created: []string{base + "40"}}},
		"created ones closed, other mentioned":  {current: -1, session: SessionPullRequests{Created: []string{base + "40"}, Mentioned: []string{base + "12"}}},
		"created elsewhere, other mentioned":    {current: 1, session: SessionPullRequests{Created: []string{"https://github.com/other/repo/pull/3"}, Mentioned: []string{base + "12"}}, want: 12},
		"created in another repository":         {current: 1, session: SessionPullRequests{Created: []string{"https://github.com/other/repo/pull/12"}}, want: 9},
		"mentioned over the checked-out branch": {current: 1, session: SessionPullRequests{Mentioned: []string{base + "12"}}, want: 12},
		"checked-out branch also mentioned":     {current: 1, session: SessionPullRequests{Mentioned: []string{base + "12", base + "9"}}, want: 9},
		"mentioned one closed":                  {current: 1, session: SessionPullRequests{Mentioned: []string{base + "40"}}, want: 9},
		"none open and no branch":               {current: -1, session: SessionPullRequests{Mentioned: []string{base + "40"}}},
	} {
		t.Run(name, func(t *testing.T) {
			snapshot := samplePullRequests(tc.current)
			for index := range snapshot.PullRequests {
				snapshot.PullRequests[index].URL = base + strconv.Itoa(snapshot.PullRequests[index].Number)
			}
			lookups := 0
			model := newPullRequestModel(context.Background(), &fakePullRequests{snapshots: []pullrequest.Snapshot{snapshot}})
			defer model.cancel()
			model.session = func(context.Context) SessionPullRequests {
				lookups++
				return tc.session
			}
			opened := drain(t, model, model.Init()).(pullRequestModel)
			if opened.detail != tc.want || (opened.screen == prDetailScreen) != (tc.want != 0) {
				t.Fatalf("detail = %d, screen = %v, want %d", opened.detail, opened.screen, tc.want)
			}
			if drain(t, opened, opened.loadCmd()); lookups != 1 {
				t.Fatalf("session lookups = %d, want only the first load to look it up", lookups)
			}
		})
	}
}
