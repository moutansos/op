package tmux

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const integrationSocketDirectory = "/tmp"

func integrationSocket(t *testing.T, tmuxExecutable string) string {
	t.Helper()
	info, err := os.Stat(integrationSocketDirectory)
	if err != nil || !info.IsDir() || !filepath.IsAbs(integrationSocketDirectory) {
		t.Fatalf("short tmux socket directory is unavailable: %v", err)
	}
	file, err := os.CreateTemp(integrationSocketDirectory, "op-tmux-")
	if err != nil {
		t.Fatalf("reserve tmux socket path: %v", err)
	}
	path := file.Name()
	if err := file.Close(); err != nil {
		t.Fatalf("close tmux socket reservation: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatalf("release tmux socket reservation: %v", err)
	}
	if len(path) > 80 {
		t.Fatalf("tmux socket path is unexpectedly long: %q", path)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = exec.CommandContext(ctx, tmuxExecutable, "-S", path, "kill-server").Run()
		if ctx.Err() != nil {
			t.Errorf("kill tmux server at %q: %v", path, ctx.Err())
			return
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			t.Errorf("remove tmux socket %q: %v", path, err)
		}
	})
	return path
}

func integrationConfig(root, socket string) ManagerConfig {
	return ManagerConfig{
		Session: "code", DashboardWindow: "op", Socket: socket, StartDirectory: root,
		DashboardCommand: "sleep 300", EditorCommand: "sleep 300", PreferredShell: "sh",
		ShellPaneRows: 10, DefaultProfile: "integration",
	}
}

// waitForPaneExec waits until the process of pane target has exec'd its
// command. tmux forks the pane, then changes directory and replaces the
// environment in the child before exec. Reading /proc before that sees the
// server's own directory and environment.
func waitForPaneExec(t *testing.T, raw rawTmux, target string) string {
	t.Helper()
	paneID, err := raw.run(context.Background(), "display-message", "-p", "-t", target, "#{pane_id}")
	if err != nil {
		t.Fatalf("pane id for %s: %v", target, err)
	}
	pid, err := raw.run(context.Background(), "display-message", "-p", "-t", target, "#{pane_pid}")
	if err != nil {
		t.Fatalf("pane pid for %s: %v", target, err)
	}
	pid = strings.TrimSpace(pid)
	want := "TMUX_PANE=" + strings.TrimSpace(paneID)
	deadline := time.Now().Add(5 * time.Second)
	for {
		environ, err := os.ReadFile("/proc/" + pid + "/environ")
		if err == nil && slices.Contains(strings.Split(string(environ), "\x00"), want) {
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("pane %s (pid %s) did not exec within 5s: %v", target, pid, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
