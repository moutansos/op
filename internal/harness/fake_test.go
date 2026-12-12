package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRunner plays tmux and opencode. git goes to the real binary.
type fakeRunner struct {
	mu         sync.Mutex
	calls      []Command
	versions   map[string]string
	paneDead   bool
	exitCode   int
	signal     int
	paneGone   bool
	noSession  bool
	failOpen   error
	permission string
	active     bool
	screen     string
}

func (f *fakeRunner) Run(ctx context.Context, command Command) (Result, error) {
	name := filepath.Base(command.Path)
	if name == "git" {
		return ExecRunner{}.Run(ctx, command)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, command)
	args := command.Args
	if len(args) == 1 && args[0] == "--version" {
		return Result{Stdout: f.versions[name]}, nil
	}
	switch name {
	case "tmux":
		if len(args) > 1 && args[0] == "-S" {
			args = args[2:]
		}
		return f.tmux(args)
	case "opencode", "opencode2":
		return f.openCode(args)
	}
	return Result{}, fmt.Errorf("unexpected command %s", command.Path)
}

func (f *fakeRunner) tmux(args []string) (Result, error) {
	switch args[0] {
	case "new-session", "new-window":
		if f.failOpen != nil {
			return Result{}, f.failOpen
		}
		return Result{Stdout: "$1 @2 %3\n"}, nil
	case "has-session":
		if f.noSession {
			return Result{}, errors.New("can't find session")
		}
		return Result{}, nil
	case "display-message":
		if f.paneGone {
			return Result{}, errors.New("can't find pane: %3")
		}
		dead, status, signal := "0", "", ""
		if f.paneDead {
			dead = "1"
			if f.signal > 0 {
				signal = fmt.Sprint(f.signal)
			} else {
				status = fmt.Sprint(f.exitCode)
			}
		}
		return Result{Stdout: dead + "\t" + status + "\t" + signal + "\t4242\tclaude\t" + f.runTag() + "\top\trun\n"}, nil
	case "capture-pane":
		return Result{Stdout: f.screen}, nil
	case "list-windows":
		return Result{Stdout: "@2\t" + f.runTag() + "\n@9\tother\n"}, nil
	case "kill-window":
		return Result{}, nil
	}
	return Result{}, fmt.Errorf("unexpected tmux %v", args)
}

// runTag answers with the id of the run that opened the window.
func (f *fakeRunner) runTag() string {
	for i := len(f.calls) - 1; i >= 0; i-- {
		args := f.calls[i].Args
		for j, arg := range args {
			if arg == runOption && j+1 < len(args) {
				return args[j+1]
			}
		}
	}
	return ""
}

func (f *fakeRunner) openCode(args []string) (Result, error) {
	if len(args) < 3 || args[0] != "api" {
		return Result{}, fmt.Errorf("unexpected opencode %v", args)
	}
	method, path := args[1], args[2]
	switch {
	case method == "post" && path == "/api/session":
		return Result{Stdout: `{"data":{"id":"ses_abc12345"}}`}, nil
	case method == "get" && path == "/api/session/active":
		if f.active {
			return Result{Stdout: `{"data":{"ses_abc12345":{}}}`}, nil
		}
		return Result{Stdout: `{"data":{}}`}, nil
	case method == "get" && strings.HasSuffix(path, "/permission"):
		if f.permission != "" {
			return Result{Stdout: `{"data":[{"message":"` + f.permission + `"}]}`}, nil
		}
		return Result{Stdout: `{"data":[]}`}, nil
	case method == "get" && strings.HasSuffix(path, "/form"):
		return Result{Stdout: `{"data":[]}`}, nil
	case method == "get" && strings.Contains(path, "/message"):
		return Result{Stdout: `{"data":[{"role":"assistant"}]}`}, nil
	}
	return Result{Stdout: `{"data":{}}`}, nil
}

func (f *fakeRunner) find(name, first string) []Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	var found []Command
	for _, call := range f.calls {
		args := call.Args
		if len(args) > 1 && args[0] == "-S" {
			args = args[2:]
		}
		if filepath.Base(call.Path) == name && len(args) > 0 && args[0] == first {
			found = append(found, call)
		}
	}
	return found
}

// installFakes puts executable stubs on a fake PATH so detection finds them.
func installFakes(t *testing.T, names ...string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("stub executables are shell scripts")
	}
	dir := t.TempDir()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\necho stub\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func newFakeService(t *testing.T, runner *fakeRunner, opts Options, tools ...string) *Service {
	t.Helper()
	if len(tools) == 0 {
		tools = []string{"tmux", "claude", "codex", "opencode"}
	}
	bin := installFakes(t, tools...)
	if runner.versions == nil {
		runner.versions = map[string]string{"tmux": "tmux 3.4", "claude": "2.1.0 (Claude Code)", "codex": "codex-cli 0.50.0", "opencode": "2.0.3"}
	}
	inventory := NewDetector(runner)
	inventory.dirs = func() []string { return []string{bin} }
	opts.Runner, opts.Inventory = runner, inventory
	if opts.RunRoot == "" {
		opts.RunRoot = filepath.Join(t.TempDir(), "runs")
	}
	service, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(service.Close)
	return service
}

func waitStarted(t *testing.T, service *Service, id string) Run {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		run, err := service.lookup(id)
		if err != nil {
			t.Fatal(err)
		}
		if run.Status != StatusStarting {
			return run
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("run %s never left starting", id)
	return Run{}
}
