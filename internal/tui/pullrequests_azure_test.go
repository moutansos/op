package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/moutansos/op/internal/pullrequest"
)

func azurePullRequests() pullrequest.Snapshot {
	return pullrequest.Snapshot{
		Workspace: pullrequest.Workspace{Branch: "feature", Repo: "acme/Web/web", Forge: pullrequest.ForgeAzureDevOps},
		PullRequests: []pullrequest.PullRequest{{
			Number: 9, Title: "Add search", HeadBranch: "feature", BaseBranch: "main", State: "active", HeadCommit: "abc123",
			URL: "https://dev.azure.com/acme/Web/_git/web/pullrequest/9", RequiredChecks: true, ReviewDecision: "waiting for author",
		}},
		Current: 0,
	}
}

func azureChecks(build pullrequest.CheckState) []pullrequest.Check {
	return []pullrequest.Check{
		{Name: "web-ci", Workflow: "Required", State: build, Required: true, HasJob: true, RunID: 77},
		{Name: "Comment requirements", Workflow: "Optional", State: pullrequest.CheckFail},
		{Name: "Approval from Ann", Workflow: "Required", State: pullrequest.CheckPass, Required: true, Description: "approved"},
		{Name: "No merge conflicts", Workflow: "Required", State: pullrequest.CheckPass, Required: true},
	}
}

func TestPullRequestViewerRefusesAzureMergeUntilRequiredChecksPass(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{azurePullRequests()}, checks: azureChecks(pullrequest.CheckFail)}
	model := loadedPullRequestModel(t, service)
	view := plain(model)
	for _, want := range []string{"!9 Add search", "Azure DevOps", "ACTIVE", "1 of 3 not passing; can't be completed yet", "web-ci (failed)", "waiting for author"} {
		if !strings.Contains(view, want) {
			t.Fatalf("overview is missing %q:\n%s", want, view)
		}
	}

	for _, key := range []string{"m", "s", "M", "S"} {
		model = press(t, model, key)
		if view := plain(model); strings.Contains(view, "[y/N]") || !strings.Contains(view, "!9 can't be completed yet: web-ci (failed)") {
			t.Fatalf("%s with a failing required check =\n%s", key, view)
		}
	}
	if len(service.merges) != 0 {
		t.Fatalf("merges = %+v", service.merges)
	}

	service.checks = azureChecks(pullrequest.CheckPass)
	model = press(t, model, "r", "S")
	if view := plain(model); !strings.Contains(view, "Complete !9 into main with Squash commit and delete feature? Then switch to main and pull. [y/N]") {
		t.Fatalf("confirmation =\n%s", view)
	}
	model = press(t, model, "y")
	if len(service.merges) != 1 || service.merges[0].Method != pullrequest.MergeMethodSquash || service.merges[0].HeadCommit != "abc123" {
		t.Fatalf("merges = %+v", service.merges)
	}
}

func TestPullRequestViewerRechecksAzureGatesWhenConfirming(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{azurePullRequests()}, checks: azureChecks(pullrequest.CheckPass)}
	model := press(t, loadedPullRequestModel(t, service), "m")
	if !strings.Contains(plain(model), "with Merge (no fast forward)? ") {
		t.Fatalf("confirmation =\n%s", plain(model))
	}
	// A refresh while the prompt is open finds the build running again.
	model, _ = model.Update(prChecksLoadedMsg{number: 9, head: "abc123", checks: azureChecks(pullrequest.CheckPending)})
	model = press(t, model, "y")
	if len(service.merges) != 0 || !strings.Contains(plain(model), "web-ci (pending)") {
		t.Fatalf("merges = %+v, view =\n%s", service.merges, plain(model))
	}
}

func TestPullRequestViewerRefusesAzureMergeWithoutChecks(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{azurePullRequests()}, checksErr: errors.New("HTTP 403: no access to policies")}
	model := press(t, loadedPullRequestModel(t, service), "m")
	if view := plain(model); strings.Contains(view, "[y/N]") || !strings.Contains(view, "Could not read the required checks of !9") {
		t.Fatalf("view =\n%s", view)
	}

	model = newPullRequestModel(context.Background(), &fakePullRequests{})
	viewer := model.(pullRequestModel)
	viewer.snapshot, viewer.loaded = azurePullRequests(), true
	if reason := viewer.mergeBlocker(viewer.snapshot.PullRequests[0]); !strings.Contains(reason, "still loading") {
		t.Fatalf("blocker before checks load = %q", reason)
	}
}

func TestPullRequestViewerChecksWithoutLogsOnAzure(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{azurePullRequests()}, checks: azureChecks(pullrequest.CheckPass)}
	model := press(t, loadedPullRequestModel(t, service), "2")
	viewer := model.(pullRequestModel)
	for index, check := range service.checks {
		if check.Name == "Approval from Ann" {
			viewer.checkCursor = index
		}
	}
	model = press(t, viewer, "enter")
	if view := plain(model); !strings.Contains(view, "Approval from Ann has no log to show") {
		t.Fatalf("view =\n%s", view)
	}
}

func linkModel(t *testing.T, service *fakePullRequests, opened *[]string, copied *[]string) tea.Model {
	t.Helper()
	model := newPullRequestModel(context.Background(), service)
	model.refreshInterval = 0
	model.openURL = func(link string) error {
		*opened = append(*opened, link)
		return nil
	}
	model.copyText = func(text string) (string, error) {
		*copied = append(*copied, text)
		return "the clipboard", nil
	}
	var next tea.Model = model
	next, _ = next.Update(tea.WindowSizeMsg{Width: 120, Height: 30})
	return drain(t, next, model.Init())
}

func TestPullRequestViewerOpensAndCopiesTheLink(t *testing.T) {
	var opened, copied []string
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{azurePullRequests()}, checks: azureChecks(pullrequest.CheckPass)}
	model := press(t, linkModel(t, service, &opened, &copied), "w")
	link := "https://dev.azure.com/acme/Web/_git/web/pullrequest/9"
	if len(opened) != 1 || opened[0] != link || !strings.Contains(plain(model), "Opened !9 in the browser.") {
		t.Fatalf("opened = %q, view =\n%s", opened, plain(model))
	}
	model = press(t, model, "y")
	if len(copied) != 1 || copied[0] != link || !strings.Contains(plain(model), "Copied "+link+" to the clipboard.") {
		t.Fatalf("copied = %q, view =\n%s", copied, plain(model))
	}
	if strings.Contains(plain(press(t, model, "j")), "Copied") {
		t.Fatal("the notice outlived the next key")
	}

	// From the list, the keys act on the selected pull request.
	snapshot := samplePullRequests(-1)
	snapshot.PullRequests[1].URL = "https://github.com/moutansos/op/pull/9"
	opened = nil
	model = press(t, linkModel(t, &fakePullRequests{snapshots: []pullrequest.Snapshot{snapshot}}, &opened, &copied), "j", "w")
	if len(opened) != 1 || opened[0] != "https://github.com/moutansos/op/pull/9" {
		t.Fatalf("opened from the list = %q", opened)
	}
}

func TestPullRequestViewerReportsLinkFailures(t *testing.T) {
	var opened, copied []string
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{azurePullRequests()}, checks: azureChecks(pullrequest.CheckPass)}
	model := linkModel(t, service, &opened, &copied).(pullRequestModel)
	model.copyText = func(string) (string, error) { return "", errors.New("could not find a clipboard tool") }
	if view := plain(press(t, model, "y")); !strings.Contains(view, "could not find a clipboard tool") {
		t.Fatalf("view =\n%s", view)
	}
}

func TestParseLogReadsAzurePipelinesMarkers(t *testing.T) {
	lines, _, groups := parseLog("2026-11-30T10:00:00.1234567Z ##[section]Starting: Build\n" +
		"##[command]dotnet build\n" +
		"##[section]Finishing: Build\n" +
		"##[section]Async Command Start: Upload\n")
	if len(lines) != 3 || len(groups) != 1 {
		t.Fatalf("lines = %+v, groups = %v", lines, groups)
	}
	if lines[0].kind != logGroup || lines[0].text != "▸ Build" || lines[1].kind != logCommand || lines[1].text != "$ dotnet build" || lines[2].kind != logDim {
		t.Fatalf("lines = %+v", lines)
	}
}
