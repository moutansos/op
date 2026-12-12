package harness

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moutansos/op/internal/domain"
)

func TestTmuxFormatsInDirectoriesAreLiteral(t *testing.T) {
	runner := &fakeRunner{}
	service := newFakeService(t, runner, Options{Enabled: true})
	project := filepath.Join(t.TempDir(), "p#(touch pwned)")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	run, _, err := service.Start(context.Background(), StartRequest{Harness: Claude, Prompt: "x", Project: &ProjectRequest{Path: project}}, "")
	if err != nil {
		t.Fatal(err)
	}
	waitStarted(t, service, run.ID)
	args := runner.find("tmux", "new-session")[0].Args
	for i, arg := range args {
		if arg == "-c" && args[i+1] != strings.ReplaceAll(project, "#", "##") {
			t.Errorf("-c must double #: %q", args[i+1])
		}
	}
}

func TestTmuxSequenceEscapesCallerArguments(t *testing.T) {
	got := tmuxSequence([]string{"new-window", "-c", "/a;", "-n", ";"}, []string{"set-option", `semi\;`})
	want := []string{"new-window", "-c", `/a\;`, "-n", `\;`, ";", "set-option", `semi\\;`}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Errorf("tmuxSequence = %q, want %q", got, want)
	}
}

func TestConcurrentStartsRespectLimitsAndKeys(t *testing.T) {
	runner := &fakeRunner{}
	project := t.TempDir()
	service := newFakeService(t, runner, Options{
		Enabled: true, MaxActive: 1,
		Projects: func(context.Context) ([]domain.Project, error) {
			time.Sleep(30 * time.Millisecond)
			return []domain.Project{{ID: "app", Path: project}}, nil
		},
	})
	start := func(key, prompt string) (Run, bool, error) {
		return service.Start(context.Background(), StartRequest{Harness: Claude, Prompt: prompt, Project: &ProjectRequest{ID: "app"}}, key)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	ids := map[string]bool{}
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if run, _, err := start("same-key", "x"); err == nil {
				mu.Lock()
				ids[run.ID] = true
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if len(ids) != 1 {
		t.Errorf("one idempotency key should make one run, got %d", len(ids))
	}
	accepted := 0
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if _, _, err := start("", strings.Repeat("y", i+1)); err == nil {
				mu.Lock()
				accepted++
				mu.Unlock()
			}
		}(i)
	}
	wg.Wait()
	if accepted != 0 || len(service.List()) != 1 {
		t.Errorf("maxActive 1 should refuse every further start: accepted %d, runs %d", accepted, len(service.List()))
	}
}

func TestCloseWhileStarting(t *testing.T) {
	runner := &fakeRunner{}
	service := newFakeService(t, runner, Options{Enabled: true, MaxActive: 64})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, _ = service.Start(context.Background(), StartRequest{Harness: Claude, Prompt: strings.Repeat("z", i+1)}, "")
		}(i)
	}
	service.Close()
	wg.Wait()
	for _, run := range service.List() {
		if run.Status == StatusStarting {
			t.Errorf("Close should wait for every start it let through: %+v", run)
		}
	}
}

func TestSignalTrustPromptAndQuietChecks(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "runs.json")
	runner := &fakeRunner{screen: "Do you trust the contents of this directory?\n› 1. Yes, continue\n"}
	service := newFakeService(t, runner, Options{Enabled: true, StatePath: statePath})
	run, _, _ := service.Start(context.Background(), StartRequest{Harness: Codex, Prompt: "x"}, "")
	waitStarted(t, service, run.ID)
	checked, _ := service.Get(context.Background(), run.ID)
	if checked.Status != StatusBlocked || !strings.HasPrefix(checked.Detail, "trust prompt: codex") {
		t.Errorf("trust prompt: %+v", checked)
	}

	before, _ := os.Stat(statePath)
	for i := 0; i < 3; i++ {
		_, _ = service.Get(context.Background(), run.ID)
	}
	if after, _ := os.Stat(statePath); !os.SameFile(before, after) {
		t.Errorf("a check that changes nothing should not rewrite runs.json")
	}

	runner.mu.Lock()
	runner.paneDead, runner.signal = true, 9
	runner.mu.Unlock()
	checked, _ = service.Get(context.Background(), run.ID)
	if checked.Status != StatusExited || checked.Detail != "killed by signal 9" || checked.ExitCode == nil || *checked.ExitCode != 137 {
		t.Errorf("signal: %+v", checked)
	}
}

func TestCancelledCallerDoesNotPoisonTheInventory(t *testing.T) {
	bin := installFakes(t, "opencode", "tmux")
	runner := &fakeRunner{versions: map[string]string{"opencode": "2.0.1", "tmux": "tmux 3.4"}}
	detector := NewDetector(ctxRunner{runner})
	detector.dirs = func() []string { return []string{bin} }
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	inventory := detector.Inventory(ctx, false)
	if tool, _ := inventory.Find(OpenCode); !tool.Launchable {
		t.Errorf("a cancelled caller must not cache a broken inventory: %+v", tool)
	}
}

// ctxRunner fails like a real process would once its context is done.
type ctxRunner struct{ *fakeRunner }

func (c ctxRunner) Run(ctx context.Context, command Command) (Result, error) {
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	return c.fakeRunner.Run(ctx, command)
}

func TestCredentialsStayOutOfRuns(t *testing.T) {
	_, err := normalize(StartRequest{Harness: Claude, Prompt: "x", Project: &ProjectRequest{Ephemeral: true, Repo: "https://me:s3cret@code.example.net/me/app"}})
	if !domain.IsCode(err, domain.ErrorCodeInvalidArgument) || !strings.Contains(err.Error(), "password") {
		t.Errorf("a repo URL with a password: %v", err)
	}
	if _, err := normalize(StartRequest{Harness: Claude, Prompt: "x", Project: &ProjectRequest{Ephemeral: true, Repo: "https://bot@code.example.net/me/app"}}); err != nil {
		t.Errorf("a user name alone is fine: %v", err)
	}
	script := launcher("/w", "/bin", []string{"/bin/claude"})
	if !strings.Contains(script, "unset OP_API_TOKEN OP_PARENT_TOKEN") {
		t.Errorf("the launcher should drop op's tokens:\n%s", script)
	}
	t.Setenv("OP_API_TOKEN", "secret")
	for _, entry := range environment(nil) {
		if strings.HasPrefix(entry, "OP_API_TOKEN=") {
			t.Errorf("commands op starts must not inherit its token")
		}
	}
}

func TestRunRootIsNotChmodded(t *testing.T) {
	root := filepath.Join(t.TempDir(), "shared")
	if err := os.Mkdir(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o755); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{}
	service := newFakeService(t, runner, Options{Enabled: true, RunRoot: root})
	run, _, _ := service.Start(context.Background(), StartRequest{Harness: Claude, Prompt: "x"}, "")
	run = waitStarted(t, service, run.ID)
	if run.Status != StatusFailed || !strings.Contains(run.Detail, "can be read by other users") {
		t.Errorf("a readable root should be refused: %+v", run)
	}
	if info, _ := os.Stat(root); info.Mode().Perm() != 0o755 {
		t.Errorf("op must not change a directory it did not create: %v", info.Mode())
	}
}

func TestCorruptRunsFileIsMovedOnlyWhenSaving(t *testing.T) {
	statePath := filepath.Join(t.TempDir(), "runs.json")
	if err := os.WriteFile(statePath, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{}
	checkOnly := newFakeService(t, runner, Options{Enabled: true, StatePath: statePath})
	checkOnly.Close()
	if _, err := os.Stat(statePath + ".bad"); !os.IsNotExist(err) {
		t.Errorf("loading alone (op serve --check) must not move the file")
	}
	service := newFakeService(t, runner, Options{Enabled: true, StatePath: statePath})
	run, _, _ := service.Start(context.Background(), StartRequest{Harness: Claude, Prompt: "x"}, "")
	waitStarted(t, service, run.ID)
	if data, err := os.ReadFile(statePath + ".bad"); err != nil || string(data) != "{not json" {
		t.Errorf("the unreadable file should be kept aside: %q %v", data, err)
	}
}

func TestCheckedAtIsOmittedBeforeTheFirstCheck(t *testing.T) {
	data, err := marshalNoEscape(Run{ID: "run_aaaaaaaaaaaaaaaa"}.public())
	if err != nil || strings.Contains(string(data), "checkedAt") {
		t.Errorf("checkedAt: %s %v", data, err)
	}
}
