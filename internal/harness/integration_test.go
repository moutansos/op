package harness

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestIntegrationTmuxRuns starts real runs on a disposable tmux server. The
// harness is a stub script, so no agent is needed.
func TestIntegrationTmuxRuns(t *testing.T) {
	if os.Getenv("OP_TMUX_INTEGRATION") != "1" {
		t.Skip("set OP_TMUX_INTEGRATION=1 to run against a real tmux")
	}
	tmuxPath, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux is not installed")
	}
	bin := t.TempDir()
	if err := os.Symlink(tmuxPath, filepath.Join(bin, "tmux")); err != nil {
		t.Fatal(err)
	}
	stub := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo '2.1.0 (Claude Code)'; exit 0; fi\nprintf 'cwd=%s\\n' \"$PWD\"\nfor a in \"$@\"; do printf 'arg=[%s]\\n' \"$a\"; done\nsleep \"${STUB_SLEEP:-1}\"\nexit 3\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(t.TempDir(), "tmux.sock")
	// A #( ) job runs in the tmux client's directory, which is this
	// process's, so a job that should never run would leave its marker here.
	serverDir := t.TempDir()
	t.Chdir(serverDir)
	tmuxCmd := func(args ...string) string {
		cmd := exec.Command(tmuxPath, append([]string{"-S", socket}, args...)...)
		cmd.Dir = serverDir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v %s", args, err, out)
		}
		return string(out)
	}
	tmuxCmd("-f", "/dev/null", "new-session", "-d", "-s", "code", "-x", "120", "-y", "40")
	t.Cleanup(func() { _ = exec.Command(tmuxPath, "-S", socket, "kill-server").Run() })

	inventory := NewDetector(ExecRunner{})
	inventory.dirs = func() []string { return []string{bin, "/usr/bin", "/bin"} }
	service, err := New(Options{Enabled: true, TmuxSocket: socket, TmuxSession: "code", Inventory: inventory, RunRoot: filepath.Join(t.TempDir(), "runs")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)

	waitFor := func(id string, want Status) Run {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			run, err := service.Get(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if run.Status == want {
				return run
			}
			if run.Status == StatusFailed {
				t.Fatalf("run failed: %s", run.Detail)
			}
			time.Sleep(100 * time.Millisecond)
		}
		run, _ := service.lookup(id)
		t.Fatalf("run never became %s: %+v", want, run)
		return Run{}
	}

	prompt := "Review it; then say \"done\" and it's over;"
	run, _, err := service.Start(context.Background(), StartRequest{Harness: Claude, Prompt: prompt, Model: "opus"}, "")
	if err != nil {
		t.Fatal(err)
	}
	run = waitFor(run.ID, StatusRunning)
	if run.Target.Kind != TargetTmuxSession {
		t.Fatalf("hidden run target: %+v", run.Target)
	}
	if !strings.Contains(tmuxCmd("list-sessions", "-F", "#{session_name}"), tmuxSessionName(run.ID)) {
		t.Errorf("a hidden run should have its own session")
	}
	if windows := tmuxCmd("list-windows", "-t", "=code:", "-F", "#{window_name}"); strings.Contains(windows, tmuxWindowName(run.ID)) {
		t.Errorf("a hidden run must stay out of op's session: %s", windows)
	}
	exited := waitFor(run.ID, StatusExited)
	if exited.ExitCode == nil || *exited.ExitCode != 3 {
		t.Errorf("exit code: %+v", exited)
	}
	output, err := service.Output(context.Background(), run.ID, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"cwd=" + run.Project.Path, "arg=[--model]", "arg=[opus]", "arg=[--session-id]", "arg=[" + prompt + "]"} {
		if !strings.Contains(output.Text, want) {
			t.Errorf("output should contain %q:\n%s", want, output.Text)
		}
	}
	if stopped, err := service.Stop(context.Background(), run.ID, nil); err != nil || stopped.Status != StatusStopped {
		t.Fatalf("stop: %+v %v", stopped, err)
	}
	if strings.Contains(tmuxCmd("list-sessions", "-F", "#{session_name}"), tmuxSessionName(run.ID)) {
		t.Errorf("stop should close the run's session")
	}

	// New panes take their environment from the server, not from this test.
	tmuxCmd("set-environment", "-g", "STUB_SLEEP", "30")
	// tmux expands formats in -c; this directory must be entered, not run.
	marker := filepath.Join(serverDir, "pwned")
	project := filepath.Join(t.TempDir(), "p#(touch pwned)")
	if err := os.Mkdir(project, 0o700); err != nil {
		t.Fatal(err)
	}
	visible, _, err := service.Start(context.Background(), StartRequest{Harness: Claude, Prompt: "x", Visibility: Visible, Project: &ProjectRequest{Path: project}}, "")
	if err != nil {
		t.Fatal(err)
	}
	visible = waitFor(visible.ID, StatusRunning)
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a #( ) in the project path ran a command")
	}
	if current := strings.TrimSpace(tmuxCmd("display-message", "-p", "-t", visible.Target.PaneID, "#{pane_current_path}")); current != project {
		t.Errorf("the run should start in %q, not %q", project, current)
	}
	if again, _ := service.Get(context.Background(), visible.ID); again.Status != StatusRunning {
		t.Errorf("the visible stub should still be running: %+v", again)
	}
	if visible.Target.Kind != TargetTmuxWindow || !strings.Contains(tmuxCmd("list-windows", "-t", "=code:", "-F", "#{window_name}"), tmuxWindowName(visible.ID)) {
		t.Errorf("a visible run should be a window in op's session: %+v", visible.Target)
	}
	if _, err := service.Stop(context.Background(), visible.ID, nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(tmuxCmd("list-windows", "-t", "=code:", "-F", "#{window_name}"), tmuxWindowName(visible.ID)) {
		t.Errorf("stop should close the visible window")
	}
	if _, err := os.Stat(project); err != nil {
		t.Errorf("an existing project is never removed: %v", err)
	}
}
