package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/moutansos/op/internal/agents"
	"github.com/moutansos/op/internal/domain"
)

func TestInventoryFindsHarnessesAndPrefersOpenCodeV2(t *testing.T) {
	old := installFakes(t, "opencode", "tmux", "claude")
	newer := installFakes(t, "opencode2", "grok")
	runner := &fakeRunner{versions: map[string]string{"opencode": "1.4.2", "opencode2": "opencode 2.0.7", "tmux": "tmux 3.4", "claude": "2.1.0 (Claude Code)", "grok": "0.1.0"}}
	detector := NewDetector(runner)
	detector.dirs = func() []string { return []string{old, newer} }
	inventory := detector.Inventory(context.Background(), false)

	openCode, _ := inventory.Find(OpenCode)
	if !openCode.Launchable || openCode.Path != filepath.Join(newer, "opencode2") || openCode.Version != "2.0.7" || openCode.Via != ViaOpenCodeService {
		t.Errorf("a V1 earlier on PATH must not hide V2: %+v", openCode)
	}
	claude, _ := inventory.Find(Claude)
	if !claude.Launchable || claude.Version != "2.1.0" || claude.Via != ViaTmux {
		t.Errorf("claude: %+v", claude)
	}
	if codex, _ := inventory.Find(Codex); codex.Installed || codex.Launchable {
		t.Errorf("codex is not installed: %+v", codex)
	}
	if grok, _ := inventory.Find("grok"); !grok.Installed || grok.Launchable || !strings.Contains(grok.Detail, "does not start") {
		t.Errorf("grok is detected but not launchable: %+v", grok)
	}
	if !inventory.Tmux.Installed || inventory.Tmux.Version != "3.4" {
		t.Errorf("tmux: %+v", inventory.Tmux)
	}

	runner.versions["claude"] = "9.9.9"
	if again := detector.Inventory(context.Background(), false); again.Harnesses[1].Version != "2.1.0" {
		t.Errorf("inventory should be cached")
	}
	if fresh := detector.Inventory(context.Background(), true); fresh.Harnesses[1].Version != "9.9.9" {
		t.Errorf("refresh should skip the cache")
	}
}

func TestInventoryDetectsAntigravityCLI(t *testing.T) {
	bin := installFakes(t, "agy")
	detector := NewDetector(&fakeRunner{versions: map[string]string{"agy": "1.6.4"}})
	detector.dirs = func() []string { return []string{bin} }
	tool, ok := detector.Inventory(context.Background(), false).Find("antigravity")
	if !ok || !tool.Installed || tool.Launchable || tool.Path != filepath.Join(bin, "agy") || tool.Version != "1.6.4" {
		t.Fatalf("Antigravity CLI inventory = %+v", tool)
	}
}

func TestInventoryExplainsWhatCannotRun(t *testing.T) {
	bin := installFakes(t, "opencode", "claude")
	runner := &fakeRunner{versions: map[string]string{"opencode": "1.4.2", "claude": "2.1.0"}}
	detector := NewDetector(runner)
	detector.dirs = func() []string { return []string{bin} }
	inventory := detector.Inventory(context.Background(), false)
	if openCode, _ := inventory.Find(OpenCode); !openCode.Installed || openCode.Launchable || !strings.Contains(openCode.Detail, "V2") {
		t.Errorf("only V1: %+v", openCode)
	}
	if claude, _ := inventory.Find(Claude); claude.Launchable || !strings.Contains(claude.Detail, "tmux") {
		t.Errorf("claude without tmux: %+v", claude)
	}
}

func TestNormalizeRequest(t *testing.T) {
	cases := []struct {
		request StartRequest
		field   string
	}{
		{StartRequest{Harness: "claude"}, "prompt"},
		{StartRequest{Harness: "vim", Prompt: "x"}, "harness"},
		{StartRequest{Harness: "opencode", Prompt: "x", Model: "gpt"}, "model"},
		{StartRequest{Harness: "claude", Prompt: "x", Visibility: "loud"}, "visibility"},
		{StartRequest{Harness: "codex", Prompt: "x", SessionID: "00000000-0000-4000-8000-000000000000"}, "sessionId"},
		{StartRequest{Harness: "claude", Prompt: "x", Title: "t"}, "title"},
		{StartRequest{Harness: "codex", Prompt: "x", AddDirs: []string{"/tmp"}}, "addDirs"},
		{StartRequest{Harness: "claude", Prompt: "x", AddDirs: []string{"relative"}}, "addDirs"},
		{StartRequest{Harness: "claude", Prompt: "x", Project: &ProjectRequest{ID: "a", Path: "/a"}}, "project"},
		{StartRequest{Harness: "claude", Prompt: "x", Project: &ProjectRequest{Path: "a"}}, "project.path"},
		{StartRequest{Harness: "claude", Prompt: "x", Project: &ProjectRequest{}}, "project"},
		{StartRequest{Harness: "claude", Prompt: "x", Project: &ProjectRequest{Path: "/a", Ref: "main"}}, "project"},
		{StartRequest{Harness: "claude", Prompt: "x", Project: &ProjectRequest{Ephemeral: true, Ref: "main"}}, "project.ref"},
		{StartRequest{Harness: "claude", Prompt: "x", Project: &ProjectRequest{Ephemeral: true, Repo: "file:///etc"}}, "project.repo"},
		{StartRequest{Harness: "claude", Prompt: "x", Project: &ProjectRequest{Ephemeral: true, Repo: "ext::sh -c x"}}, "project.repo"},
		{StartRequest{Harness: "claude", Prompt: "x", Project: &ProjectRequest{Ephemeral: true, Repo: "https://h/r", Ref: "-x"}}, "project.ref"},
		{StartRequest{Harness: "opencode", Prompt: "x", Metadata: map[string]string{"bad key": "v"}}, "metadata"},
	}
	for _, tc := range cases {
		_, err := normalize(tc.request)
		var typed *domain.Error
		if !errors.As(err, &typed) || typed.Code != domain.ErrorCodeInvalidArgument || typed.Field != tc.field {
			t.Errorf("%+v: got %v, want invalid %s", tc.request, err, tc.field)
		}
	}
	out, err := normalize(StartRequest{Harness: " Claude ", Prompt: "x"})
	if err != nil || out.Harness != Claude || out.Visibility != Hidden || !uuidPattern.MatchString(out.SessionID) || !out.Project.Ephemeral {
		t.Errorf("defaults: %+v %v", out, err)
	}
	for _, repo := range []string{"https://code.example.net/me/app.git", "ssh://git@h/me/app", "git@github.com:me/app.git"} {
		if _, err := normalize(StartRequest{Harness: "codex", Prompt: "x", Project: &ProjectRequest{Ephemeral: true, Repo: repo, Ref: "refs/pull/1/head"}}); err != nil {
			t.Errorf("%s should be allowed: %v", repo, err)
		}
	}
}

func TestClaudeRunLifecycle(t *testing.T) {
	runner := &fakeRunner{screen: "line one\nline two\n"}
	service := newFakeService(t, runner, Options{Enabled: true, TmuxSocket: "/tmp/op.sock"})
	run, replayed, err := service.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "Review it; carefully", Model: "claude-opus-4-6"}, "")
	if err != nil || replayed {
		t.Fatalf("start: %v", err)
	}
	if run.Status != StatusStarting || !ValidID(run.ID) || run.Visibility != Hidden {
		t.Fatalf("start should answer at once with a starting run: %+v", run)
	}
	run = waitStarted(t, service, run.ID)
	if run.Status != StatusRunning || run.Target.Kind != TargetTmuxSession || run.Target.PaneID != "%3" || run.StartedAt == nil {
		t.Fatalf("unexpected run: %+v", run)
	}
	if !strings.HasPrefix(run.Project.Path, service.opts.RunRoot) || run.Project.Kind != ProjectEphemeral {
		t.Errorf("an omitted project is an empty scratch directory: %+v", run.Project)
	}
	if info, err := os.Stat(run.Project.Path); err != nil || !info.IsDir() {
		t.Fatalf("scratch directory: %v", err)
	}

	opened := runner.find("tmux", "new-session")
	if len(opened) != 1 {
		t.Fatalf("new-session calls: %+v", runner.calls)
	}
	args := opened[0].Args
	if args[0] != "-S" || args[1] != "/tmp/op.sock" {
		t.Errorf("runs should use op's tmux socket: %v", args)
	}
	joined := strings.Join(args, " ")
	for _, want := range []string{"-s op-" + strings.ReplaceAll(run.ID, "_", "-"), "-c " + run.Project.Path, "remain-on-exit on", runOption + " " + run.ID} {
		if !strings.Contains(joined, want) {
			t.Errorf("new-session should include %q: %v", want, args)
		}
	}
	script, err := os.ReadFile(filepath.Join(service.opts.RunRoot, run.ID, "launch.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"exec ", "'--model' 'claude-opus-4-6'", "'--session-id' '" + run.Target.SessionID + "'", "'--' 'Review it; carefully'"} {
		if !strings.Contains(string(script), want) {
			t.Errorf("launcher should contain %q:\n%s", want, script)
		}
	}

	if checked, err := service.Get(context.Background(), run.ID); err != nil || checked.Status != StatusRunning {
		t.Errorf("live pane: %+v %v", checked, err)
	}
	output, err := service.Output(context.Background(), run.ID, 50)
	if err != nil || output.Kind != "pane" || output.Text != "line one\nline two\n" {
		t.Errorf("output: %+v %v", output, err)
	}

	runner.mu.Lock()
	runner.paneDead, runner.exitCode = true, 3
	runner.mu.Unlock()
	checked, _ := service.Get(context.Background(), run.ID)
	if checked.Status != StatusExited || checked.ExitCode == nil || *checked.ExitCode != 3 {
		t.Errorf("dead pane: %+v", checked)
	}

	stopped, err := service.Stop(context.Background(), run.ID, nil)
	if err != nil || stopped.Status != StatusStopped || !stopped.Project.Removed {
		t.Fatalf("stop: %+v %v", stopped, err)
	}
	if kills := runner.find("tmux", "kill-window"); len(kills) != 1 || kills[0].Args[len(kills[0].Args)-1] != "@2" {
		t.Errorf("stop should close only the run's window: %+v", kills)
	}
	if _, err := os.Stat(filepath.Join(service.opts.RunRoot, run.ID)); !os.IsNotExist(err) {
		t.Errorf("stop should remove the run directory: %v", err)
	}
}

func TestOpenCodeRunInExistingProject(t *testing.T) {
	project := t.TempDir()
	runner := &fakeRunner{active: true}
	service := newFakeService(t, runner, Options{
		Enabled: true,
		Projects: func(context.Context) ([]domain.Project, error) {
			return []domain.Project{{ID: "app", Path: project}}, nil
		},
	})
	run, _, err := service.Start(context.Background(), StartRequest{Harness: "opencode", Prompt: "Fix it", Model: "cliproxyapi/gpt-5.5#high", Project: &ProjectRequest{ID: "app"}, Metadata: map[string]string{"muxplaneRun": "run_x"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	run = waitStarted(t, service, run.ID)
	if run.Status != StatusRunning || run.Target.Kind != TargetOpenCode || run.Target.SessionID != "ses_abc12345" || run.Project.Path != project || run.Project.Kind != ProjectExisting {
		t.Fatalf("unexpected run: %+v", run)
	}
	created := runner.find("opencode", "api")
	var create, archive, bell, prompt bool
	for _, call := range created {
		method, path := call.Args[1], call.Args[2]
		body := ""
		if len(call.Args) > 4 {
			body = call.Args[4]
		}
		switch {
		case method == "post" && path == "/api/session":
			create = strings.Contains(body, `"opRun":"`+run.ID+`"`) && strings.Contains(body, `"muxplaneRun":"run_x"`) && strings.Contains(body, `"providerID":"cliproxyapi"`) && strings.Contains(body, `"variant":"high"`) && strings.Contains(body, project)
		case method == "patch":
			archive = body == `{"archived":true}`
		case method == "put" && strings.Contains(path, "/push/session/"):
			bell = body == `{"level":"none"}`
		case method == "post" && strings.HasSuffix(path, "/prompt"):
			prompt = body == `{"text":"Fix it"}`
		}
	}
	if !create || !archive || !bell || !prompt {
		t.Errorf("create %t archive %t bell %t prompt %t: %+v", create, archive, bell, prompt, created)
	}
	if opened := runner.find("tmux", "new-session"); len(opened) != 0 {
		t.Errorf("a hidden OpenCode run has no tmux window")
	}

	runner.mu.Lock()
	runner.permission = "edit outside the project"
	runner.mu.Unlock()
	if checked, _ := service.Get(context.Background(), run.ID); checked.Status != StatusBlocked || checked.Detail != "permission: edit outside the project" {
		t.Errorf("permission: %+v", checked)
	}
	runner.mu.Lock()
	runner.permission, runner.active = "", false
	runner.mu.Unlock()
	if checked, _ := service.Get(context.Background(), run.ID); checked.Status != StatusIdle {
		t.Errorf("idle: %+v", checked)
	}
	output, err := service.Output(context.Background(), run.ID, 0)
	if err != nil || output.Kind != "opencode-messages" || string(output.Messages) != `[{"role":"assistant"}]` {
		t.Errorf("output: %+v %v", output, err)
	}
	if _, err := service.Stop(context.Background(), run.ID, nil); err != nil {
		t.Fatal(err)
	}
	if interrupts := runner.find("opencode", "api"); !slices.ContainsFunc(interrupts, func(c Command) bool { return strings.HasSuffix(c.Args[2], "/interrupt") }) {
		t.Errorf("stop should interrupt the session")
	}
	if _, err := os.Stat(project); err != nil {
		t.Errorf("an existing project must never be removed: %v", err)
	}
}

func TestStartRefusals(t *testing.T) {
	runner := &fakeRunner{noSession: true}
	disabled := newFakeService(t, runner, Options{})
	if _, _, err := disabled.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "x"}, ""); !domain.IsCode(err, domain.ErrorCodeForbidden) {
		t.Errorf("disabled: %v", err)
	}
	service := newFakeService(t, runner, Options{Enabled: true, MaxActive: 1, TmuxSession: "code"}, "tmux", "claude")
	if _, _, err := service.Start(context.Background(), StartRequest{Harness: "codex", Prompt: "x"}, ""); !domain.IsCode(err, domain.ErrorCodeDependency) || !strings.Contains(err.Error(), "not installed") {
		t.Errorf("missing harness: %v", err)
	}
	if _, _, err := service.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "x", Visibility: Visible}, ""); !domain.IsCode(err, domain.ErrorCodeDependency) || !strings.Contains(err.Error(), `"code" is not running`) {
		t.Errorf("visible without op's session: %v", err)
	}
	if _, _, err := service.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "x", Project: &ProjectRequest{Path: "/does/not/exist"}}, ""); !domain.IsCode(err, domain.ErrorCodeNotFound) {
		t.Errorf("missing directory: %v", err)
	}
	if _, _, err := service.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "x", Project: &ProjectRequest{ID: "app"}}, ""); !domain.IsCode(err, domain.ErrorCodeDependency) {
		t.Errorf("no catalog: %v", err)
	}

	first, _, err := service.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "x"}, "key-1")
	if err != nil {
		t.Fatal(err)
	}
	waitStarted(t, service, first.ID)
	replay, replayed, err := service.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "x"}, "key-1")
	if err != nil || !replayed || replay.ID != first.ID {
		t.Errorf("same key and request should replay: %+v %t %v", replay, replayed, err)
	}
	if _, _, err := service.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "y"}, "key-1"); !domain.IsCode(err, domain.ErrorCodeConflict) {
		t.Errorf("same key, different request: %v", err)
	}
	if _, _, err := service.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "z"}, ""); !domain.IsCode(err, domain.ErrorCodeConflict) || !strings.Contains(err.Error(), "1 runs are active") {
		t.Errorf("max active: %v", err)
	}
	if listed := service.Harnesses(context.Background(), false); !listed.Runs.Enabled || listed.Runs.Active != 1 || listed.Runs.MaxActive != 1 {
		t.Errorf("inventory runs info: %+v", listed.Runs)
	}
}

func TestFailedStartCleansUp(t *testing.T) {
	runner := &fakeRunner{failOpen: errors.New("tmux exploded")}
	service := newFakeService(t, runner, Options{Enabled: true})
	run, _, err := service.Start(context.Background(), StartRequest{Harness: "codex", Prompt: "x"}, "")
	if err != nil {
		t.Fatal(err)
	}
	run = waitStarted(t, service, run.ID)
	if run.Status != StatusFailed || !strings.Contains(run.Detail, "tmux exploded") || !run.Project.Removed {
		t.Errorf("failed start: %+v", run)
	}
	if _, err := os.Stat(filepath.Join(service.opts.RunRoot, run.ID)); !os.IsNotExist(err) {
		t.Errorf("a failed start should remove its directory: %v", err)
	}
	if listed := service.Harnesses(context.Background(), false); listed.Runs.Active != 0 {
		t.Errorf("a failed run is not active")
	}
}

func TestEphemeralWorktreeFromProject(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	source := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.email=t@t", "-c", "user.name=t", "commit", "-q", "--allow-empty", "-m", "first"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = source
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	runner := &fakeRunner{}
	service := newFakeService(t, runner, Options{Enabled: true})
	run, _, err := service.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "x", Project: &ProjectRequest{Ephemeral: true, Path: source, Ref: "HEAD"}}, "")
	if err != nil {
		t.Fatal(err)
	}
	run = waitStarted(t, service, run.ID)
	if run.Status != StatusRunning || run.Project.Source != source {
		t.Fatalf("worktree run: %+v", run)
	}
	if _, err := os.Stat(filepath.Join(run.Project.Path, ".git")); err != nil {
		t.Fatalf("the run should work in a git worktree: %v", err)
	}
	kept := true
	if stopped, err := service.Stop(context.Background(), run.ID, &kept); err != nil || stopped.Project.Removed {
		t.Fatalf("keep: %+v %v", stopped, err)
	}
	if _, err := os.Stat(run.Project.Path); err != nil {
		t.Fatalf("a kept worktree stays: %v", err)
	}
	remove := false
	if stopped, err := service.Stop(context.Background(), run.ID, &remove); err != nil || !stopped.Project.Removed {
		t.Fatalf("remove later: %+v %v", stopped, err)
	}
	cmd := exec.Command("git", "worktree", "list")
	cmd.Dir = source
	if out, _ := cmd.Output(); strings.Contains(string(out), run.ID) {
		t.Errorf("the worktree should be pruned from its source: %s", out)
	}
}

func TestAgentDetectorReportsWhatTheAgentIsDoing(t *testing.T) {
	now := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
	runner := &fakeRunner{screen: "Reading files…\n✻ Thinking (esc to interrupt)\n"}
	service := newFakeService(t, runner, Options{
		Enabled: true,
		Now:     func() time.Time { return now },
		NewAgentDetector: func() (*agents.Detector, error) {
			return agents.New(agents.Options{QuietAfter: time.Second, IdleAfter: time.Minute})
		},
		Foreground: func(int32) agents.Foreground {
			return agents.Foreground{PID: 4243, Command: "claude", Args: []string{"claude"}, Valid: true}
		},
	})
	run, _, _ := service.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "x"}, "")
	waitStarted(t, service, run.ID)
	set := func(screen string, advance time.Duration) Run {
		runner.mu.Lock()
		runner.screen = screen
		runner.mu.Unlock()
		now = now.Add(advance)
		checked, err := service.Get(context.Background(), run.ID)
		if err != nil {
			t.Fatal(err)
		}
		return checked
	}
	if checked := set(runner.screen, 0); checked.Status != StatusRunning {
		t.Errorf("working: %+v", checked)
	}
	if checked := set("Edit src/app.go\nDo you want to make this edit to app.go?\n❯ 1. Yes\n  2. No\n", 2*time.Second); checked.Status != StatusBlocked || !strings.HasPrefix(checked.Detail, "approval: ") {
		t.Errorf("an approval dialog should read as blocked: %+v", checked)
	}
	idle := "Done. The tests pass.\n\n>\n? for shortcuts\n"
	set(idle, 2*time.Second)
	if checked := set(idle, 5*time.Second); checked.Status != StatusIdle {
		t.Errorf("a quiet prompt after the turn should read as idle: %+v", checked)
	}
}

func TestRunsSurviveARestart(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "runs.json")
	runner := &fakeRunner{}
	service := newFakeService(t, runner, Options{Enabled: true, StatePath: statePath})
	run, _, _ := service.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "x"}, "")
	waitStarted(t, service, run.ID)
	service.Close()

	data, _ := os.ReadFile(statePath)
	var file runFile
	_ = json.Unmarshal(data, &file)
	file.Runs = append(file.Runs, Run{ID: "run_aaaaaaaaaaaaaaaa", Status: StatusStarting, Harness: Claude, CreatedAt: time.Now()})
	data, _ = json.Marshal(file)
	_ = os.WriteFile(statePath, data, 0o600)

	restarted := newFakeService(t, runner, Options{Enabled: true, StatePath: statePath})
	if again, err := restarted.lookup(run.ID); err != nil || again.Status != StatusRunning || again.Target.PaneID != "%3" {
		t.Errorf("run after restart: %+v %v", again, err)
	}
	if interrupted, _ := restarted.lookup("run_aaaaaaaaaaaaaaaa"); interrupted.Status != StatusUnknown || !strings.HasSuffix(interrupted.Detail, needsStopDetail) {
		t.Errorf("a start cut off by a restart: %+v", interrupted)
	}
	if info, err := os.Stat(statePath); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("runs file should be private: %v", err)
	}
	if public := restarted.List(); len(public) != 2 || public[0].IdempotencyKey != "" {
		t.Errorf("list: %+v", public)
	}
}

func TestPaneGoneAndRecycledPane(t *testing.T) {
	runner := &fakeRunner{}
	service := newFakeService(t, runner, Options{Enabled: true})
	run, _, _ := service.Start(context.Background(), StartRequest{Harness: "claude", Prompt: "x"}, "")
	waitStarted(t, service, run.ID)
	runner.mu.Lock()
	runner.paneGone = true
	runner.mu.Unlock()
	if checked, _ := service.Get(context.Background(), run.ID); checked.Status != StatusUnknown || checked.Detail != errPaneGone.Error() {
		t.Errorf("gone pane: %+v", checked)
	}
	if _, err := service.Output(context.Background(), run.ID, 0); !domain.IsCode(err, domain.ErrorCodeNotFound) {
		t.Errorf("output of a gone pane: %v", err)
	}
}

func TestTmuxLiteralAndLauncher(t *testing.T) {
	if got := tmuxLiteral("/srv/odd;"); got != `/srv/odd\;` {
		t.Errorf("tmuxLiteral = %q", got)
	}
	script := launcher("/work dir", "/bin:/usr/bin", []string{"/bin/claude", "--", "it's done"})
	if !strings.Contains(script, `cd '/work dir'`) || !strings.Contains(script, `exec '/bin/claude' '--' 'it'"'"'s done'`) {
		t.Errorf("launcher:\n%s", script)
	}
}
