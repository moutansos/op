//go:build linux

package tmux

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestIntegrationPrefixOOpensMenuOverFocusedPaneInManagedSessionOnly(t *testing.T) {
	if os.Getenv("OP_TMUX_INTEGRATION") != "1" {
		t.Skip("set OP_TMUX_INTEGRATION=1 to run isolated tmux integration tests")
	}
	executable, err := exec.LookPath("tmux")
	if err != nil {
		t.Skip("tmux is not installed")
	}
	script := attachedClientScript(t)

	root := t.TempDir()
	socket := integrationSocket(t, executable)
	raw := rawTmux{executable: executable, socket: socket}
	projectPath := filepath.Join(root, "a b'c $HOME")
	if err := os.Mkdir(projectPath, 0o755); err != nil {
		t.Fatal(err)
	}
	result := filepath.Join(root, "menu result")
	menu := writeExecutable(t, root, "menu it's #1 $HOME", "#!/bin/sh\n{ pwd; printf '%s\\n' \"$TMUX_PANE\"; } > \"$1\"\n")

	config := integrationConfig(root, socket)
	config.MenuCommand = shellQuote(menu) + " " + shellQuote(result)
	manager, err := New(context.Background(), config)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if _, err := manager.EnsureMainSession(context.Background()); err != nil {
		t.Fatalf("EnsureMainSession() error = %v", err)
	}
	installed, exists, err := manager.client.KeyBinding(context.Background(), "prefix", "O")
	if err != nil || !exists {
		t.Fatalf("prefix O binding = %q, %v, %v", installed, exists, err)
	}
	if _, err := manager.EnsureMainSession(context.Background()); err != nil {
		t.Fatalf("second EnsureMainSession() error = %v", err)
	}
	if again, _, _ := manager.client.KeyBinding(context.Background(), "prefix", "O"); again != installed {
		t.Fatalf("prefix O binding changed on a second ensure:\n%s\n%s", installed, again)
	}

	if _, err := raw.run(context.Background(), "new-window", "-t", "code:", "-c", projectPath); err != nil {
		t.Fatalf("new-window: %v", err)
	}
	paneID := strings.TrimSpace(waitForPaneExecID(t, raw, "code:"))
	startAttachedClient(t, script, executable, socket, "code")
	client := waitForClient(t, raw, "code")
	prefix, err := raw.run(context.Background(), "show-options", "-gv", "prefix")
	if err != nil {
		t.Fatalf("read prefix: %v", err)
	}
	pressPrefixO := func() {
		t.Helper()
		if _, err := raw.run(context.Background(), "send-keys", "-K", "-c", client, strings.TrimSpace(prefix), "O"); err != nil {
			t.Skipf("tmux cannot send keys to a client (send-keys -K needs tmux 3.4): %v", err)
		}
	}

	pressPrefixO()
	var output []byte
	for deadline := time.Now().Add(5 * time.Second); ; {
		if output, err = os.ReadFile(result); err == nil && strings.Count(string(output), "\n") == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("menu popup did not run: %q, %v\nbinding: %s", output, err, installed)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if want := projectPath + "\n" + paneID + "\n"; string(output) != want {
		t.Fatalf("menu popup ran with %q, want %q", output, want)
	}

	if err := os.Remove(result); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.run(context.Background(), "new-session", "-d", "-s", "other", "-c", root); err != nil {
		t.Fatalf("new-session: %v", err)
	}
	if _, err := raw.run(context.Background(), "switch-client", "-c", client, "-t", "other"); err != nil {
		t.Fatalf("switch-client: %v", err)
	}
	pressPrefixO()
	time.Sleep(500 * time.Millisecond)
	if _, err := os.Stat(result); !os.IsNotExist(err) {
		t.Fatalf("prefix O opened the menu outside the managed session: %v", err)
	}
}

func waitForPaneExecID(t *testing.T, raw rawTmux, target string) string {
	t.Helper()
	waitForPaneExec(t, raw, target)
	return integrationPaneID(t, raw, target)
}

func waitForClient(t *testing.T, raw rawTmux, session string) string {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		output, err := raw.run(context.Background(), "list-clients", "-t", session, "-F", "#{client_name}")
		if name := strings.TrimSpace(output); err == nil && name != "" {
			return strings.SplitN(name, "\n", 2)[0]
		}
		if time.Now().After(deadline) {
			t.Fatalf("no client attached to %s: %v", session, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
