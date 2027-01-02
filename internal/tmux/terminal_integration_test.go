//go:build linux

package tmux

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/moutansos/op/internal/ptyclient"
)

// readUntil collects what the terminal draws until it contains want.
func readUntil(t *testing.T, terminal *ptyclient.Terminal, want string) {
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

func TestIntegrationTerminalPassesEarlyInputUnchanged(t *testing.T) {
	manager, raw, _ := newDashboardIntegration(t)
	ctx := context.Background()
	// Print each key's code, as a program that reads raw keys sees it.
	if _, err := raw.run(ctx, "new-window", "-d", "-t", "code", "-n", "keys", "stty raw -echo; echo waiting; dd bs=1 count=2 2>/dev/null | od -An -tu1; sleep 300"); err != nil {
		t.Fatal(err)
	}
	windowID, err := raw.field(ctx, "code:keys", "window_id")
	if err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		screen, err := raw.run(ctx, "capture-pane", "-p", "-t", windowID)
		if err == nil && strings.Contains(screen, "waiting") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("pane is not ready: %q, %v", screen, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	terminal, err := Attach(ctx, manager.config, windowID, 100, 30)
	if err != nil {
		t.Fatal(err)
	}
	defer terminal.Close()
	// Enter and Ctrl-C, before tmux has set up the terminal.
	if _, err := terminal.Write([]byte("\r\x03")); err != nil {
		t.Fatal(err)
	}
	go func() { _, _ = io.Copy(io.Discard, terminal) }()
	deadline = time.Now().Add(5 * time.Second)
	for {
		screen, err := raw.run(ctx, "capture-pane", "-p", "-t", windowID)
		if err != nil {
			t.Fatal(err)
		}
		keys := strings.Fields(strings.TrimPrefix(strings.TrimSpace(screen), "waiting"))
		if len(keys) >= 2 {
			if keys[0] != "13" || keys[1] != "3" {
				t.Fatalf("the program read %v, want 13 3", keys)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the program read only %v", keys)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// The race detector checks this one.
func TestIntegrationTerminalResizeDuringClose(t *testing.T) {
	manager, _, dashboard := newDashboardIntegration(t)
	for range 10 {
		terminal, err := Attach(context.Background(), manager.config, dashboard.ID, 80, 24)
		if err != nil {
			t.Fatal(err)
		}
		var users sync.WaitGroup
		users.Add(2)
		go func() { defer users.Done(); _, _ = io.Copy(io.Discard, terminal) }()
		go func() {
			defer users.Done()
			for cols := 80; !errors.Is(terminal.Resize(cols, 24), os.ErrClosed); cols = 161 - cols {
			}
		}()
		time.Sleep(20 * time.Millisecond)
		if err := terminal.Close(); err != nil {
			t.Fatal(err)
		}
		users.Wait()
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
	if _, err := second.Wait(); err != nil {
		t.Fatalf("detached client: %v", err)
	}
}
