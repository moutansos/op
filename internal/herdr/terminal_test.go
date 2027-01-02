package herdr

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/moutansos/op/internal/domain"
)

// TestMain lets the test binary stand in for herdr.exe.
func TestMain(m *testing.M) {
	if mode := os.Getenv("OP_FAKE_HERDR"); mode != "" {
		fakeHerdr(mode, os.Args[1:])
		return
	}
	os.Exit(m.Run())
}

func fakeHerdr(mode string, args []string) {
	output := json.NewEncoder(os.Stdout)
	frame := func(text string) {
		_ = output.Encode(map[string]any{"type": "terminal.frame", "seq": 1, "bytes": []byte(text)})
	}
	closed := func(reason string) {
		_ = output.Encode(map[string]string{"type": "terminal.closed", "reason": reason})
	}
	switch mode {
	case "missing":
		closed("terminal session control failed: terminal target w1:p9 not found")
		return
	case "replaced":
		closed("terminal attach taken over")
		return
	case "old":
		fmt.Fprintln(os.Stderr, "error: unrecognized subcommand 'session'")
		os.Exit(2)
	case "silent":
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	frame("args " + strings.Join(args, " "))
	if mode == "deaf" {
		time.Sleep(time.Minute)
	}
	input := bufio.NewScanner(os.Stdin)
	input.Buffer(nil, 1<<20)
	for input.Scan() {
		var command terminalCommand
		if err := json.Unmarshal(input.Bytes(), &command); err != nil {
			frame("bad command " + input.Text())
			continue
		}
		switch command.Type {
		case "terminal.resize":
			frame(fmt.Sprintf("size %dx%d", command.Cols, command.Rows))
		case "terminal.release":
			// Shows that op asked, rather than killing the process.
			_ = os.WriteFile(os.Getenv("OP_FAKE_RELEASED"), nil, 0o600)
			closed("detached")
			return
		case "terminal.input":
			switch text := string(command.Bytes); text {
			case "takeover":
				closed("terminal attach taken over")
				return
			case "shutdown":
				closed("server is shutting down")
				return
			case "update":
				closed("live update in progress; reconnect after handoff completes")
				return
			case "garbage":
				fmt.Println("warning: not JSON")
				continue
			case "linger":
				closed("detached")
				time.Sleep(time.Minute)
			case "crash":
				os.Exit(3)
			default:
				frame(text)
			}
		}
	}
}

func attachFake(t *testing.T, mode string, cols, rows int) (*Terminal, string, error) {
	t.Helper()
	released := t.TempDir() + "/released"
	t.Setenv("OP_FAKE_HERDR", mode)
	t.Setenv("OP_FAKE_RELEASED", released)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	terminal, err := Client{Executable: os.Args[0], Session: "work"}.Attach(ctx, "w1:p1", cols, rows)
	if err == nil {
		t.Cleanup(func() { terminal.Close() })
	}
	return terminal, released, err
}

func expectOutput(t *testing.T, terminal *Terminal, want string) {
	t.Helper()
	got := make([]byte, len(want))
	if _, err := io.ReadFull(terminal, got); err != nil || string(got) != want {
		t.Fatalf("read %q, %v; want %q", got, err, want)
	}
}

func TestTerminalExchangesInputOutputAndSizes(t *testing.T) {
	terminal, released, err := attachFake(t, "echo", 100, 30)
	if err != nil {
		t.Fatal(err)
	}
	expectOutput(t, terminal, "args --session work terminal session control w1:p1 --takeover --cols 100 --rows 30")
	for _, input := range []string{"\r\x03\x1b[A\xff\x00", strings.Repeat("x", 64<<10)} {
		if _, err := terminal.Write([]byte(input)); err != nil {
			t.Fatal(err)
		}
		expectOutput(t, terminal, input)
	}
	if err := terminal.Resize(80, 24); err != nil {
		t.Fatal(err)
	}
	expectOutput(t, terminal, "size 80x24")
	// Herdr sends nothing for a frame this large.
	if err := terminal.Resize(600, 300); err != nil {
		t.Fatal(err)
	}
	expectOutput(t, terminal, "size 600x66")
	if err := terminal.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(released); err != nil {
		t.Fatalf("the pane was not released: %v", err)
	}
	if _, err := terminal.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("read after close: %v", err)
	}
}

func TestTerminalReportsWhyItEnded(t *testing.T) {
	for input, want := range map[string]struct {
		reason string
		fails  bool
	}{
		"takeover": {reason: "terminal attach taken over"},
		"shutdown": {fails: true},
		"update":   {fails: true},
		"crash":    {fails: true},
		"garbage":  {fails: true},
		"linger":   {reason: "detached"},
	} {
		t.Run(input, func(t *testing.T) {
			terminal, released, err := attachFake(t, "echo", 80, 24)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := terminal.Write([]byte(input)); err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(io.Discard, terminal); err != nil {
				t.Fatal(err)
			}
			if reason, err := terminal.Wait(); reason != want.reason || (err != nil) != want.fails {
				t.Fatalf("ended with %q, %v; want %+v", reason, err, want)
			}
			if input == "garbage" {
				if _, err := os.Stat(released); err != nil {
					t.Fatalf("the pane was not released: %v", err)
				}
			}
		})
	}
}

func TestAttachFailures(t *testing.T) {
	for mode, want := range map[string]domain.ErrorCode{
		"missing":  domain.ErrorCodeNotFound,
		"replaced": domain.ErrorCodeConflict,
		"old":      domain.ErrorCodeDependency,
	} {
		if _, _, err := attachFake(t, mode, 80, 24); domain.CodeOf(err) != want {
			t.Errorf("%s: %v, want code %s", mode, err, want)
		}
	}
	if _, _, err := attachFake(t, "replaced", 80, 24); !errors.Is(err, ErrReplaced) {
		t.Errorf("replaced: %v", err)
	}
	_, _, err := attachFake(t, "old", 80, 24)
	var failure *domain.Error
	if !errors.As(err, &failure) || !strings.Contains(fmt.Sprint(errors.Unwrap(failure)), "unrecognized subcommand") {
		t.Errorf("error hides what herdr said: %v", err)
	}

	t.Setenv("OP_FAKE_HERDR", "silent")
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	if _, err := (Client{Executable: os.Args[0]}).Attach(ctx, "w1:p1", 80, 24); err == nil {
		t.Error("attached without a frame")
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Errorf("giving up took %s", elapsed)
	}
}

func TestClosingATerminalHerdrIgnores(t *testing.T) {
	terminal, _, err := attachFake(t, "deaf", 80, 24)
	if err != nil {
		t.Fatal(err)
	}
	// Fill the pipe, so that a write is stuck when the terminal closes.
	stuck := make(chan error, 1)
	go func() {
		for {
			if _, err := terminal.Write(make([]byte, 64<<10)); err != nil {
				stuck <- err
				return
			}
		}
	}()
	time.Sleep(100 * time.Millisecond)
	started := time.Now()
	terminal.Close()
	if elapsed := time.Since(started); elapsed > 2*time.Second {
		t.Fatalf("closing took %s", elapsed)
	}
	select {
	case <-stuck:
	case <-time.After(time.Second):
		t.Fatal("a write is still stuck")
	}
}

func TestSelectPaneRejectsAMissingPane(t *testing.T) {
	for response, want := range map[string]domain.ErrorCode{
		`{"error":{"code":"pane_not_found","message":"pane w1:p9 not found"}}`: domain.ErrorCodeNotFound,
		`{"error":{"code":"server_not_running","message":"no server"}}`:        domain.ErrorCodeDependency,
		`{"result":{"pane":{"pane_id":"w1:p1"}}}`:                              domain.ErrorCodeNotFound,
	} {
		var calls []string
		session := Session{Client: Client{RunCommand: func(_ context.Context, _ string, args []string) ([]byte, []byte, error) {
			calls = append(calls, strings.Join(args, " "))
			if strings.Contains(response, "error") {
				return nil, []byte(response + "\n"), errors.New("exit status 1")
			}
			return []byte(response), nil, nil
		}}}
		_, err := session.SelectPane(t.Context(), "w1:p9")
		if domain.CodeOf(err) != want || len(calls) != 1 || calls[0] != "pane get w1:p9" {
			t.Errorf("%s: %v after %q", response, err, calls)
		}
	}
}
