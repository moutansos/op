package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/moutansos/op/internal/pullrequest"
)

type fakePullRequests struct {
	snapshots []pullrequest.Snapshot
	loads     int
	merges    []pullrequest.MergeRequest
	result    pullrequest.MergeResult
	mergeErr  error
}

func (f *fakePullRequests) Load(context.Context) (pullrequest.Snapshot, error) {
	snapshot := f.snapshots[min(f.loads, len(f.snapshots)-1)]
	f.loads++
	return snapshot, nil
}

func (f *fakePullRequests) Merge(_ context.Context, _ pullrequest.Workspace, request pullrequest.MergeRequest) (pullrequest.MergeResult, error) {
	f.merges = append(f.merges, request)
	return f.result, f.mergeErr
}

func samplePullRequests(current int) pullrequest.Snapshot {
	return pullrequest.Snapshot{
		Workspace: pullrequest.Workspace{Branch: "feature", Repo: "moutansos/op"},
		PullRequests: []pullrequest.PullRequest{
			{Number: 12, Title: "Other change", HeadBranch: "other", BaseBranch: "main", State: "open"},
			{Number: 9, Title: "PR viewer", HeadBranch: "feature", BaseBranch: "main", State: "open", Body: "Adds the viewer.",
				Checks: pullrequest.Checks{Passed: 3, Failed: 1}},
		},
		Current: current,
	}
}

// drive runs a command and feeds its message back into the model.
func drive(t *testing.T, model tea.Model, cmd tea.Cmd) tea.Model {
	t.Helper()
	if cmd == nil {
		return model
	}
	model, _ = model.Update(cmd())
	return model
}

func press(model tea.Model, key string) (tea.Model, tea.Cmd) {
	var msg tea.KeyMsg
	switch key {
	case "enter":
		msg = tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		msg = tea.KeyMsg{Type: tea.KeyEsc}
	default:
		msg = tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(key)}
	}
	return model.Update(msg)
}

func loadedPullRequestModel(t *testing.T, service *fakePullRequests) tea.Model {
	t.Helper()
	model := newPullRequestModel(context.Background(), service)
	var next tea.Model = model
	next, _ = next.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	return drive(t, next, model.Init())
}

func TestPullRequestViewerOpensCurrentBranchPullRequest(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(1)}}
	model := loadedPullRequestModel(t, service)
	view := model.View()
	if !strings.Contains(view, "#9 PR viewer") || !strings.Contains(view, "Adds the viewer.") || !strings.Contains(view, "1 failed, 3 passed") {
		t.Fatalf("detail view =\n%s", view)
	}

	model, _ = press(model, "esc")
	view = model.View()
	if !strings.Contains(view, "#12") || !strings.Contains(view, "* #9") {
		t.Fatalf("list view =\n%s", view)
	}
}

func TestPullRequestViewerListsWhenBranchHasNoPullRequest(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(-1)}}
	model := loadedPullRequestModel(t, service)
	view := model.View()
	if !strings.Contains(view, "No open pull request for feature.") || strings.Contains(view, "Adds the viewer.") {
		t.Fatalf("list view =\n%s", view)
	}
	model, _ = press(model, "j")
	model, _ = press(model, "enter")
	if view := model.View(); !strings.Contains(view, "Adds the viewer.") {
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

	model, _ = press(model, "S")
	view := model.View()
	if !strings.Contains(view, "Squash-merge #9 into main and delete feature? Then switch to main and pull. [y/N]") {
		t.Fatalf("confirmation view =\n%s", view)
	}
	model, _ = press(model, "n")
	if len(service.merges) != 0 || strings.Contains(model.View(), "[y/N]") {
		t.Fatal("declining still merged or left the prompt open")
	}

	model, _ = press(model, "S")
	model, cmd := press(model, "y")
	if !strings.Contains(model.View(), "Merging...") {
		t.Fatalf("merging view =\n%s", model.View())
	}
	model, cmd = model.Update(cmd())
	want := pullrequest.MergeRequest{Number: 9, HeadBranch: "feature", BaseBranch: "main", Method: pullrequest.MergeMethodSquash, DeleteBranch: true}
	if len(service.merges) != 1 || service.merges[0] != want {
		t.Fatalf("merges = %+v", service.merges)
	}
	model = drive(t, model, cmd)
	view = model.View()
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
	model, _ = press(model, "m")
	model, cmd := press(model, "y")
	model = drive(t, model, cmd)
	if view := model.View(); !strings.Contains(view, "not mergeable") || !strings.Contains(view, "#9 PR viewer") {
		t.Fatalf("error view =\n%s", view)
	}
	if service.loads != 1 {
		t.Fatalf("loads = %d, a failed merge should not refresh", service.loads)
	}
}

func TestPullRequestViewerIgnoresMergeKeysInList(t *testing.T) {
	service := &fakePullRequests{snapshots: []pullrequest.Snapshot{samplePullRequests(-1)}}
	model := loadedPullRequestModel(t, service)
	model, _ = press(model, "m")
	if strings.Contains(model.View(), "[y/N]") {
		t.Fatal("merge prompt opened from the list")
	}
}
