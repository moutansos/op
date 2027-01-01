//go:build linux

package tmux

import (
	"context"
	"strings"
	"testing"
	"time"
)

// readUntil collects what the terminal draws until it contains want.
func readUntil(t *testing.T, terminal *Terminal, want string) {
	t.Helper()
	found := make(chan bool, 1)
	go func() {
		var output strings.Builder
		buffer := make([]byte, 4<<10)
		for !strings.Contains(output.String(), want) {
			n, err := terminal.Read(buffer)
			output.Write(buffer[:n])
			if err != nil {
				found <- false
				return
			}
		}
		found <- true
	}()
	select {
	case ok := <-found:
		if !ok {
			t.Fatalf("terminal ended before drawing %q", want)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("terminal never drew %q", want)
	}
}

func TestIntegrationAttachTerminal(t *testing.T) {
	manager, raw, dashboard := newDashboardIntegration(t)
	ctx := context.Background()
	if _, err := raw.run(ctx, "new-window", "-d", "-t", "code", "-n", "work", "sh"); err != nil {
		t.Fatal(err)
	}
	windowID, err := raw.field(ctx, "code:work", "window_id")
	if err != nil {
		t.Fatal(err)
	}
	// op itself often runs inside tmux.
	t.Setenv("TMUX", raw.socket+",1,0")
	config := manager.config
	terminal, err := Attach(ctx, config, windowID, 100, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	waitForClient(t, raw, "code")
	if _, err := terminal.Write([]byte("echo got-$((40+2))\r")); err != nil {
		t.Fatal(err)
	}
	readUntil(t, terminal, "got-42")
	if active, err := raw.field(ctx, "code", "window_id"); err != nil || active != windowID {
		t.Fatalf("current window = %q, %v; want %s", active, err, windowID)
	}
	if err := terminal.Resize(90, 20); err != nil {
		t.Fatal(err)
	}
	waitForSize := func(want string) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			size, err := raw.run(ctx, "list-clients", "-t", "code", "-F", "#{client_width}x#{client_height}")
			if err == nil && strings.TrimSpace(size) == want {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("client size = %q, %v; want %s", size, err, want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitForSize("90x20")

	// Closing ends only the client.
	if err := terminal.Close(); err != nil {
		t.Fatal(err)
	}
	waitForSize("")
	if exists, err := manager.client.WindowExists(ctx, windowID); err != nil || !exists {
		t.Fatalf("window after close: %v, %v", exists, err)
	}

	// Without a configured socket, TMUX names the server.
	config.Socket = ""
	second, err := Attach(ctx, config, dashboard.ID, 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	client := waitForClient(t, raw, "code")
	go func() {
		buffer := make([]byte, 4<<10)
		for {
			if _, err := second.Read(buffer); err != nil {
				return
			}
		}
	}()
	if _, err := raw.run(ctx, "detach-client", "-t", client); err != nil {
		t.Fatal(err)
	}
	if err := second.Wait(); err != nil {
		t.Fatalf("detached client: %v", err)
	}
}
