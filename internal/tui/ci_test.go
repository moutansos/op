package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/moutansos/op/internal/pullrequest"
)

type fakeCI struct {
	runs             []pullrequest.CIRun
	jobs             []pullrequest.Check
	readRun, readJob int64
	loads, requests  int
	workflow         string
	draft            pullrequest.Dispatch
	err              error
}

func (s *fakeCI) LoadCI(context.Context) (pullrequest.CISnapshot, error) {
	s.loads++
	w := pullrequest.Workspace{Repo: "org/repo", Branch: "local", UpstreamBranch: "release/v1"}
	return pullrequest.CISnapshot{Workspace: w, Runs: s.runs}, nil
}

func (s *fakeCI) Workflows(context.Context, pullrequest.Workspace) ([]pullrequest.Workflow, error) {
	return []pullrequest.Workflow{{ID: "ci.yml", Name: "CI"}, {ID: "deploy.yml", Name: "Deploy"}}, nil
}

func (s *fakeCI) Dispatch(_ context.Context, w pullrequest.Workspace, id string, d pullrequest.Dispatch) error {
	if w.Repo != "org/repo" {
		return errors.New("wrong repository")
	}
	s.requests++
	s.workflow, s.draft = id, d
	return s.err
}

func (s *fakeCI) RunJobs(_ context.Context, _ pullrequest.Workspace, run pullrequest.CIRun) ([]pullrequest.Check, error) {
	s.readRun = run.ID
	return s.jobs, nil
}

func (s *fakeCI) Job(_ context.Context, _ pullrequest.Workspace, check pullrequest.Check) (pullrequest.Job, error) {
	s.readJob = check.JobID
	return pullrequest.Job{Name: check.Name, State: pullrequest.CheckFail, Log: "##[error]tests failed", Steps: []pullrequest.Step{{Name: "Run tests"}}}, nil
}

func TestCIJobsRefreshAndLateReads(t *testing.T) {
	s := &fakeCI{runs: []pullrequest.CIRun{{ID: 31}, {ID: 30, Number: "15", Workflow: "Release", Branch: "main"}},
		jobs: []pullrequest.Check{{JobID: 11, Name: "Linux"}, {JobID: 12, Name: "Windows"}}}
	m := newCIModel(t.Context(), s)
	drain(t, m, m.Init())
	press(t, m, "j")
	s.runs = append([]pullrequest.CIRun{{ID: 32}}, s.runs...)
	press(t, m, "r", "enter")
	if s.readRun != 30 || !strings.Contains(plain(m), "#15  Release  main") || !strings.Contains(plain(m), "Linux") {
		t.Fatalf("lost selected run: %d\n%s", s.readRun, plain(m))
	}
	_, late := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	press(t, m, "esc", "j", "enter")
	drain(t, m, late)
	if !strings.Contains(plain(m), "Windows") || !strings.Contains(plain(m), "Run tests") || !strings.Contains(plain(m), "tests failed") {
		t.Fatalf("incorrect job log:\n%s", plain(m))
	}
	press(t, m, "r")
	if s.readJob != 12 {
		t.Fatalf("refreshed job %d", s.readJob)
	}
	press(t, m, "esc", "esc")
	s.jobs = s.jobs[:1]
	press(t, m, "enter")
	if m.screen != ciLog || s.readJob != 11 {
		t.Fatal("single job did not open directly")
	}
	press(t, m, "esc")
	if m.screen != ciRuns {
		t.Fatal("did not return to runs")
	}
}

func TestCIDispatchFromEmptyListAndRetry(t *testing.T) {
	s := &fakeCI{err: errors.New("missing parameter")}
	m := newCIModel(t.Context(), s)
	drain(t, m, m.Init())
	press(t, m, "n", "j", "enter", "tab", "stage=qa", "enter", "query=a=b c")
	save := tea.KeyMsg{Type: tea.KeyCtrlS}
	_, send := m.Update(save)
	if _, duplicate := m.Update(save); duplicate != nil || !strings.Contains(plain(m), "Requesting run") {
		t.Fatal("did not guard against double submission")
	}
	drain(t, m, send)
	if s.requests != 1 || s.workflow != "deploy.yml" || s.draft.Ref != "release/v1" || s.draft.Inputs["query"] != "a=b c" || s.draft.Inputs["stage"] != "qa" {
		t.Fatalf("sent %+v", s)
	}
	if !strings.Contains(plain(m), "missing parameter") || !strings.Contains(plain(m), "stage=qa") {
		t.Fatalf("lost draft or error:\n%s", plain(m))
	}
	s.err = nil
	press(t, m, "enter", "region=west")
	_, retry := m.Update(save)
	drain(t, m, retry)
	if s.draft.Inputs["region"] != "west" || s.requests != 2 || s.loads != 2 || !strings.Contains(plain(m), "Run requested") {
		t.Fatalf("retry failed: %+v\n%s", s, plain(m))
	}
}

func TestCIInvalidAndCancelledDispatch(t *testing.T) {
	s := &fakeCI{}
	m := newCIModel(t.Context(), s)
	drain(t, m, m.Init())
	press(t, m, "n")
	save := tea.KeyMsg{Type: tea.KeyCtrlS}
	for _, params := range []string{"bad", "=value", "x=1\nx=2"} {
		press(t, m, "enter", "tab")
		m.inputs.SetValue(params)
		if _, cmd := m.Update(save); cmd != nil || m.err == nil {
			t.Fatalf("accepted %q", params)
		}
		press(t, m, "esc")
	}
	press(t, m, "enter")
	m.ref.Reset()
	if _, cmd := m.Update(save); cmd != nil || m.err == nil {
		t.Fatal("accepted empty ref")
	}
	press(t, m, "feature")
	_, send := m.Update(save)
	drain(t, m, send)
	if s.requests != 1 || s.draft.Ref != "feature" || len(s.draft.Inputs) != 0 {
		t.Fatalf("unexpected dispatch after cancel: %+v", s)
	}
}
