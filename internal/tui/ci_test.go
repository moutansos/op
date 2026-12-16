package tui

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/moutansos/op/internal/pullrequest"
)

type fakeCI struct {
	runs             []pullrequest.CIRun
	jobs             []pullrequest.Check
	readRun, readJob int64
	loads, requests  int
	workflow         string
	filter, ref      string
	params           []pullrequest.CIParameter
	paramErr         error
	forge            pullrequest.Forge
	draft            pullrequest.Dispatch
	err              error
	// job answers Job when set.
	job                *pullrequest.Job
	jobReads, runReads int
	jobErr             error
}

func (s *fakeCI) LoadCI(context.Context) (pullrequest.CISnapshot, error) {
	s.loads++
	w := pullrequest.Workspace{Repo: "org/repo", Branch: "local", UpstreamBranch: "release/v1", Forge: s.forge}
	return pullrequest.CISnapshot{Workspace: w, Runs: s.runs}, nil
}

func (s *fakeCI) Workflows(context.Context, pullrequest.Workspace) ([]pullrequest.Workflow, error) {
	return []pullrequest.Workflow{{ID: "ci.yml", Name: "CI"}, {ID: "deploy.yml", Name: "Deploy"}}, nil
}

func (s *fakeCI) WorkflowRuns(_ context.Context, _ pullrequest.Workspace, id string) ([]pullrequest.CIRun, error) {
	s.filter = id
	return []pullrequest.CIRun{{ID: 42, Number: "17", Title: "Rare release"}}, nil
}

func (s *fakeCI) Parameters(_ context.Context, _ pullrequest.Workspace, workflow pullrequest.Workflow, ref string) ([]pullrequest.CIParameter, error) {
	s.ref, s.workflow = ref, workflow.ID
	return s.params, s.paramErr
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
	s.runReads++
	return s.jobs, nil
}

func (s *fakeCI) Job(_ context.Context, _ pullrequest.Workspace, check pullrequest.Check) (pullrequest.Job, error) {
	s.readJob = check.JobID
	s.jobReads++
	if s.jobErr != nil {
		return pullrequest.Job{}, s.jobErr
	}
	if s.job != nil {
		return *s.job, nil
	}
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

// liveCIModel records the waits of live refreshes instead of sleeping; fire
// stands in for the timer of the latest one.
func liveCIModel(t *testing.T, s *fakeCI) (m *ciModel, waits *[]time.Duration, fire func()) {
	m = newCIModel(t.Context(), s)
	waits = new([]time.Duration)
	m.tick = func(wait time.Duration, msg func(time.Time) tea.Msg) tea.Cmd {
		*waits = append(*waits, wait)
		return func() tea.Msg { return msg(time.Time{}) }
	}
	fire = func() {
		_, read := m.Update(ciLiveTick{live: m.live})
		drain(t, m, read)
	}
	return m, waits, fire
}

func TestCILogStreamsOnceAWaitingJobStarts(t *testing.T) {
	pending := pullrequest.CheckPending
	s := &fakeCI{
		runs: []pullrequest.CIRun{{ID: 139, Number: "139", State: pending}},
		jobs: []pullrequest.Check{{JobID: 5, Name: "deploy", State: pending}},
		job:  &pullrequest.Job{State: pending, LogError: "The log is not available yet: HTTP 404: job not started"},
	}
	m, waits, fire := liveCIModel(t, s)
	drain(t, m, m.Init())
	press(t, m, "enter")
	view := plain(m)
	if m.screen != ciLog || !strings.Contains(view, "Waiting for the log") || !strings.Contains(view, "job not started") || !strings.Contains(view, "Live:") {
		t.Fatalf("waiting job view:\n%s", view)
	}
	if len(*waits) != 1 || (*waits)[0] != liveLogRefresh {
		t.Fatalf("waits = %v, want one live refresh", *waits)
	}

	// Nothing changed: the next read waits twice as long.
	fire()
	if s.jobReads != 2 || (*waits)[1] != 2*liveLogRefresh {
		t.Fatalf("reads = %d, waits = %v", s.jobReads, *waits)
	}

	// The job starts and its log streams in, following the end.
	s.job = &pullrequest.Job{State: pending, Steps: []pullrequest.Step{{Name: "Set up job", State: pending}}, Log: strings.Repeat("step\n", 100)}
	fire()
	if !strings.Contains(plain(m), "Set up job") || m.scroll != 100-m.logHeight() || (*waits)[2] != liveLogRefresh {
		t.Fatalf("scroll = %d, waits = %v\n%s", m.scroll, *waits, plain(m))
	}
	s.job.Log = strings.Repeat("step\n", 150)
	fire()
	if m.scroll != 150-m.logHeight() {
		t.Fatalf("log at %d, want it to follow the end", m.scroll)
	}

	// Scrolling stays responsive, and a scrolled-up log stays put.
	press(t, m, "g")
	s.job.Log = strings.Repeat("step\n", 160)
	fire()
	if m.scroll != 0 {
		t.Fatalf("scrolled-up log moved to %d", m.scroll)
	}

	// A failed read keeps the log and tries again later.
	s.jobErr = errors.New("HTTP 502")
	fire()
	if !strings.Contains(plain(m), "HTTP 502") || !strings.Contains(plain(m), "step") || len(*waits) != 6 {
		t.Fatalf("failed read, waits = %v:\n%s", *waits, plain(m))
	}
	s.jobErr = nil

	// The job fails: jump to its error and stop following.
	s.job = &pullrequest.Job{State: pullrequest.CheckFail, Log: strings.Repeat("step\n", 120) + "panic: boom\n" + strings.Repeat("after\n", 50)}
	fire()
	if m.scroll != 117 || len(*waits) != 6 || strings.Contains(plain(m), "Live:") || m.jobs[0].State != pullrequest.CheckFail {
		t.Fatalf("finished job: scroll = %d, waits = %v\n%s", m.scroll, *waits, plain(m))
	}
}

func TestCILiveReadsStopWhenLeavingTheScreen(t *testing.T) {
	pending := pullrequest.CheckPending
	s := &fakeCI{
		runs: []pullrequest.CIRun{{ID: 1, Number: "1", State: pending}},
		jobs: []pullrequest.Check{{JobID: 1, Name: "Lint", State: pullrequest.CheckPass}, {JobID: 2, Name: "Test", State: pending}},
		job:  &pullrequest.Job{State: pending},
	}
	m, waits, fire := liveCIModel(t, s)
	drain(t, m, m.Init())
	press(t, m, "enter", "j")
	if len(*waits) != 1 || !strings.Contains(plain(m), "Live:") {
		t.Fatalf("running jobs are not followed: %v", *waits)
	}

	// Job states refresh in place and keep the selected job.
	s.jobs = []pullrequest.Check{{JobID: 2, Name: "Test", State: pullrequest.CheckFail}, {JobID: 1, Name: "Lint", State: pullrequest.CheckPass}}
	fire()
	if s.runReads != 2 || m.jobs[m.job].JobID != 2 || len(*waits) != 1 {
		t.Fatalf("reads = %d, selected = %+v, waits = %v", s.runReads, m.jobs[m.job], *waits)
	}

	s.jobs[0].State = pending
	press(t, m, "r", "enter")
	stale, scheduled := m.live, len(*waits)
	press(t, m, "esc")
	reads := s.jobReads
	if _, read := m.Update(ciLiveTick{live: stale}); read != nil || s.jobReads != reads || m.screen != ciJobs {
		t.Fatal("a live read continued after leaving the log")
	}
	// A read that was in flight when the log closed is dropped too.
	if _, next := m.Update(ciLiveRead{live: stale, err: errors.New("late")}); next != nil || m.err != nil || m.screen != ciJobs {
		t.Fatal("a stale live read was applied")
	}
	// The running jobs are followed again.
	runReads := s.runReads
	fire()
	if len(*waits) != scheduled+2 || s.runReads != runReads+1 {
		t.Fatalf("jobs not followed after leaving the log: waits = %v", *waits)
	}
}

func TestCIRunWithoutJobsOpensItsOnlyJobOnceItAppears(t *testing.T) {
	s := &fakeCI{
		runs: []pullrequest.CIRun{{ID: 7, Number: "7", State: pullrequest.CheckPending}},
		job:  &pullrequest.Job{State: pullrequest.CheckPending, Log: "starting\n"},
	}
	m, _, fire := liveCIModel(t, s)
	drain(t, m, m.Init())
	press(t, m, "enter")
	if m.screen != ciJobs || !strings.Contains(plain(m), "No jobs yet.") {
		t.Fatalf("queued run:\n%s", plain(m))
	}
	s.jobs = []pullrequest.Check{{JobID: 9, Name: "build", State: pullrequest.CheckPending}}
	fire()
	if m.screen != ciLog || s.readJob != 9 || !strings.Contains(plain(m), "starting") {
		t.Fatalf("did not open the new job:\n%s", plain(m))
	}
	// More jobs may have appeared since, so esc shows the jobs list.
	s.jobs = append(s.jobs, pullrequest.Check{JobID: 10, Name: "test", State: pullrequest.CheckPending})
	press(t, m, "esc")
	if m.screen != ciJobs || len(m.jobs) != 2 {
		t.Fatalf("esc after a job opened on its own:\n%s", plain(m))
	}
}

func TestCILiveReadsPauseAndFinishedJobsWaitForTheirLog(t *testing.T) {
	pending := pullrequest.CheckPending
	s := &fakeCI{
		runs: []pullrequest.CIRun{{ID: 3, Number: "3", State: pending}},
		jobs: []pullrequest.Check{{JobID: 4, Name: "build", State: pending}},
		job:  &pullrequest.Job{State: pending, LogError: "not started"},
	}
	m, waits, fire := liveCIModel(t, s)
	drain(t, m, m.Init())
	press(t, m, "enter")
	for len(*waits) < 100 && m.following() {
		fire()
	}
	if s.jobReads != maxIdleLiveReads+1 || !strings.Contains(plain(m), "paused") {
		t.Fatalf("reads = %d\n%s", s.jobReads, plain(m))
	}
	press(t, m, "r")
	if !m.following() {
		t.Fatal("r did not resume live reads")
	}

	// The job finishes before its log is served: keep reading a little.
	s.job = &pullrequest.Job{State: pullrequest.CheckPass, LogError: "HTTP 404: Not Found"}
	reads := s.jobReads
	for len(*waits) < 200 && m.following() {
		fire()
	}
	if s.jobReads-reads != maxLateLogReads+1 {
		t.Fatalf("finished job read %d times", s.jobReads-reads)
	}
	s.job = &pullrequest.Job{State: pullrequest.CheckPass, Log: "built\n"}
	press(t, m, "r")
	if !strings.Contains(plain(m), "built") {
		t.Fatalf("late log:\n%s", plain(m))
	}
}

func TestCIDispatchFromEmptyListAndRetry(t *testing.T) {
	s := &fakeCI{err: errors.New("missing parameter"), params: []pullrequest.CIParameter{
		{Name: "stage", Type: "choice", Description: "Target environment", Options: []string{"dev", "qa", "prod"}, Default: "dev", HasDefault: true},
		{Name: "query", Type: "string"}, {Name: "region", Type: "string"},
	}}
	m := newCIModel(t.Context(), s)
	drain(t, m, m.Init())
	press(t, m, "n", "j", "enter", "tab")
	if !strings.Contains(plain(m), "Target environment") || !strings.Contains(plain(m), "dev") {
		t.Fatalf("missing definition: %s", plain(m))
	}
	press(t, m, "enter")
	if !strings.Contains(plain(m), "prod") {
		t.Fatalf("missing options: %s", plain(m))
	}
	press(t, m, "j", "enter", "enter", "j", "esc", "tab", "a=b c")
	save := tea.KeyMsg{Type: tea.KeyCtrlS}
	_, send := m.Update(save)
	if _, duplicate := m.Update(save); duplicate != nil || !strings.Contains(plain(m), "Requesting run") {
		t.Fatal("did not guard against double submission")
	}
	drain(t, m, send)
	if s.requests != 1 || s.workflow != "deploy.yml" || s.draft.Ref != "release/v1" || s.draft.Inputs["query"] != "a=b c" || s.draft.Inputs["stage"] != "qa" {
		t.Fatalf("sent %+v", s)
	}
	if !strings.Contains(plain(m), "missing parameter") || !strings.Contains(plain(m), "qa") {
		t.Fatalf("lost draft or error:\n%s", plain(m))
	}
	s.err = nil
	press(t, m, "tab", "west")
	_, retry := m.Update(save)
	drain(t, m, retry)
	if s.draft.Inputs["region"] != "west" || s.requests != 2 || s.loads != 2 || !strings.Contains(plain(m), "Run requested") {
		t.Fatalf("retry failed: %+v\n%s", s, plain(m))
	}
}

func TestCIRefChangeReloadsBeforeDispatch(t *testing.T) {
	s := &fakeCI{params: []pullrequest.CIParameter{{Name: "version", Required: true}}}
	m := newCIModel(t.Context(), s)
	drain(t, m, m.Init())
	press(t, m, "n", "enter")
	save := tea.KeyMsg{Type: tea.KeyCtrlS}
	if _, cmd := m.Update(save); cmd != nil || !strings.Contains(plain(m), "version: a value is required") {
		t.Fatalf("missing required validation: %s", plain(m))
	}
	press(t, m, "1.0", "tab")
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	if _, cmd := m.Update(save); cmd != nil || m.err == nil {
		t.Fatal("accepted empty ref")
	}
	press(t, m, "feature")
	s.params = nil
	_, reload := m.Update(save)
	drain(t, m, reload)
	if s.requests != 0 || s.ref != "feature" || strings.Contains(plain(m), "version") {
		t.Fatalf("stale definition: %+v\n%s", s, plain(m))
	}
	_, send := m.Update(save)
	drain(t, m, send)
	if s.requests != 1 || s.draft.Ref != "feature" || len(s.draft.Inputs) != 0 {
		t.Fatalf("unexpected dispatch after cancel: %+v", s)
	}
}

func TestCIWorkflowSidebar(t *testing.T) {
	s := &fakeCI{runs: []pullrequest.CIRun{{Number: "50", Title: "Recent build"}}}
	m := newCIModel(t.Context(), s)
	drain(t, m, m.Init())
	if !strings.Contains(plain(m), "Workflows") || !strings.Contains(plain(m), "Deploy") || !strings.Contains(plain(m), "Recent build") {
		t.Fatalf("missing sidebar: %s", plain(m))
	}
	press(t, m, "tab", "j", "j", "enter", "r")
	if s.filter != "deploy.yml" || !strings.Contains(plain(m), "Rare release") || strings.Contains(plain(m), "Recent build") {
		t.Fatalf("wrong history: %s", plain(m))
	}
	press(t, m, "n")
	if m.screen != ciForm || s.workflow != "deploy.yml" || s.ref != "release/v1" {
		t.Fatalf("wrong form: %s", plain(m))
	}
	press(t, m, "esc", "enter")
	if s.readRun != 42 {
		t.Fatalf("wrong run: %d", s.readRun)
	}
	press(t, m, "esc")
	m.Update(tea.WindowSizeMsg{Width: 38, Height: 8})
	press(t, m, "tab", "g")
	if !strings.Contains(plain(m), "All runs") || strings.Contains(plain(m), "Rare release") {
		t.Fatalf("narrow sidebar: %s", plain(m))
	}
	press(t, m, "enter")
	if !strings.Contains(plain(m), "Recent build") {
		t.Fatalf("did not clear filter: %s", plain(m))
	}
}

func TestCISwitchWorkflowAndClearReleaseDefault(t *testing.T) {
	s := &fakeCI{params: []pullrequest.CIParameter{
		{Name: "suffix", Type: "string", HasDefault: true, Default: "-rc"},
		{Name: "notes", Type: "string"},
	}}
	m := newCIModel(t.Context(), s)
	drain(t, m, m.Init())
	press(t, m, "tab", "j", "enter", "tab", "g", "n", "j", "enter", "tab")
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlU})
	_, send := m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	drain(t, m, send)
	if s.filter != "deploy.yml" || len(s.draft.Inputs) != 1 || s.draft.Inputs["suffix"] != "" {
		t.Fatalf("filter: %s, inputs: %#v", s.filter, s.draft.Inputs)
	}
}

func TestCIFormRejectsStaleOrFailedParameterReads(t *testing.T) {
	s := &fakeCI{params: []pullrequest.CIParameter{{Name: "old"}}}
	m := newCIModel(t.Context(), s)
	drain(t, m, m.Init())
	press(t, m, "n")
	_, pending := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	late := pending()
	press(t, m, "-new")
	s.paramErr = errors.New("no workflow at ref")
	press(t, m, "enter")
	m.Update(late)
	if !strings.Contains(plain(m), "no workflow at ref") || strings.Contains(plain(m), "old") {
		t.Fatal(plain(m))
	}
	_, retry := m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	drain(t, m, retry)
	if s.requests != 0 {
		t.Fatal("dispatched without the current definition")
	}
}

func TestCIAzureChoiceAndListDispatch(t *testing.T) {
	s := &fakeCI{forge: pullrequest.ForgeAzureDevOps, params: []pullrequest.CIParameter{
		{Name: "regions", Type: "stringList", Label: "Destinations", Options: []string{"west", "east"}, Default: `["west"]`, HasDefault: true},
		{Name: "dryRun", Type: "boolean", Options: []string{"false", "true"}, Default: "false", HasDefault: true},
		{Name: "count", Type: "number", Default: "3", HasDefault: true},
	}}
	m := newCIModel(t.Context(), s)
	drain(t, m, m.Init())
	press(t, m, "n", "enter", "tab", "enter", "j", " ", "enter", "tab", "enter", "j", "enter")
	_, send := m.Update(tea.KeyMsg{Type: tea.KeyCtrlS})
	drain(t, m, send)
	data, _ := json.Marshal(s.draft.Inputs)
	if string(data) != `{"count":3,"dryRun":true,"regions":["west","east"]}` {
		t.Fatalf("wrong parameter types: %s", data)
	}
}
