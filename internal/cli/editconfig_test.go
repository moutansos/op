package cli

import (
	"context"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/moutansos/op/internal/config"
	"github.com/moutansos/op/internal/domain"
)

type editorCall struct {
	name string
	args []string
}

func configEditOptions(t *testing.T, editor string, calls *[]editorCall) Options {
	t.Helper()
	runtime := newTestRuntime()
	options := runtime.options()
	cfg := config.Defaults()
	cfg.SourcePath = "/config/config.json"
	if editor != "" {
		cfg.Editor = editor
	}
	options.LoadConfig = func(string) (config.LoadResult, error) {
		return config.LoadResult{Config: cfg}, nil
	}
	options.RunEditor = func(_ context.Context, name string, args []string) error {
		*calls = append(*calls, editorCall{name: name, args: slices.Clone(args)})
		return nil
	}
	options.LocateConfig = func(string) (string, error) {
		t.Fatal("op config located the file even though the config loaded")
		return "", nil
	}
	options.LookPath = func(string) (string, error) {
		t.Fatal("op config checked service dependencies")
		return "", nil
	}
	return options
}

func TestConfigOpensConfigurationInNvimByDefault(t *testing.T) {
	var calls []editorCall
	options := configEditOptions(t, "", &calls)
	if code := Run(context.Background(), []string{"config"}, options); code != 0 {
		t.Fatalf("Run(config) exit = %d", code)
	}
	want := []editorCall{{name: "nvim", args: []string{"/config/config.json"}}}
	if len(calls) != 1 || calls[0].name != want[0].name || !slices.Equal(calls[0].args, want[0].args) {
		t.Fatalf("editor calls = %#v, want %#v", calls, want)
	}
}

func TestConfigUsesConfiguredEditorCommandWithArguments(t *testing.T) {
	var calls []editorCall
	options := configEditOptions(t, `code --wait "--profile=op config"`, &calls)
	if code := Run(context.Background(), []string{"config"}, options); code != 0 {
		t.Fatalf("Run(config) exit = %d", code)
	}
	if len(calls) != 1 || calls[0].name != "code" || !slices.Equal(calls[0].args, []string{"--wait", "--profile=op config", "/config/config.json"}) {
		t.Fatalf("editor calls = %#v", calls)
	}
}

func TestConfigPassesExplicitConfigPath(t *testing.T) {
	var calls []editorCall
	var loaded []string
	options := configEditOptions(t, "", &calls)
	options.LoadConfig = func(path string) (config.LoadResult, error) {
		loaded = append(loaded, path)
		cfg := config.Defaults()
		cfg.SourcePath = "/elsewhere/op.json"
		return config.LoadResult{Config: cfg}, nil
	}
	if code := Run(context.Background(), []string{"--config", "/elsewhere/op.json", "config"}, options); code != 0 {
		t.Fatalf("Run(config) exit = %d", code)
	}
	if !slices.Equal(loaded, []string{"/elsewhere/op.json", "/elsewhere/op.json"}) {
		t.Fatalf("loaded paths = %v, want the explicit path before and after editing", loaded)
	}
	if len(calls) != 1 || !slices.Equal(calls[0].args, []string{"/elsewhere/op.json"}) {
		t.Fatalf("editor calls = %#v", calls)
	}
}

func TestConfigOpensBrokenConfigurationWithDefaultEditor(t *testing.T) {
	var calls []editorCall
	options := configEditOptions(t, "", &calls)
	var stderr strings.Builder
	options.Stderr = &stderr
	broken := domain.NewError(domain.ErrorCodeConfig, "config.decode", "decode configuration JSON", nil)
	options.LoadConfig = func(string) (config.LoadResult, error) { return config.LoadResult{}, broken }
	options.LocateConfig = func(string) (string, error) { return "/config/config.json", nil }
	code := Run(context.Background(), []string{"config"}, options)
	if code != 3 {
		t.Fatalf("Run(config) exit = %d, want the still-broken config reported", code)
	}
	if len(calls) != 1 || calls[0].name != "nvim" || !slices.Equal(calls[0].args, []string{"/config/config.json"}) {
		t.Fatalf("editor calls = %#v", calls)
	}
	if !strings.Contains(stderr.String(), "opening the configuration with nvim") || !strings.Contains(stderr.String(), "saved configuration does not load") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestConfigReportsMissingConfiguration(t *testing.T) {
	var calls []editorCall
	options := configEditOptions(t, "", &calls)
	options.LoadConfig = func(string) (config.LoadResult, error) {
		return config.LoadResult{}, domain.ResourceError(domain.ErrorCodeNotFound, "config.locate", "config.json", "configuration file not found", nil)
	}
	if code := Run(context.Background(), []string{"config"}, options); code != 4 {
		t.Fatalf("Run(config) exit = %d, want 4", code)
	}
	if len(calls) != 0 {
		t.Fatalf("editor ran for a missing config: %#v", calls)
	}
}

func TestConfigRejectsEditorWithShellOperators(t *testing.T) {
	var calls []editorCall
	options := configEditOptions(t, "nvim | tee", &calls)
	if code := Run(context.Background(), []string{"config"}, options); code != 3 {
		t.Fatalf("Run(config) exit = %d, want 3", code)
	}
	if len(calls) != 0 {
		t.Fatalf("editor ran: %#v", calls)
	}
}

func TestConfigReportsMissingEditor(t *testing.T) {
	var calls []editorCall
	options := configEditOptions(t, "", &calls)
	options.RunEditor = func(context.Context, string, []string) error {
		return &exec.Error{Name: "nvim", Err: exec.ErrNotFound}
	}
	if code := Run(context.Background(), []string{"config"}, options); code != 7 {
		t.Fatalf("Run(config) exit = %d, want 7", code)
	}
}

func TestConfigRejectsArguments(t *testing.T) {
	var calls []editorCall
	options := configEditOptions(t, "", &calls)
	if code := Run(context.Background(), []string{"config", "extra"}, options); code != 2 {
		t.Fatalf("Run(config extra) exit = %d, want 2", code)
	}
	if len(calls) != 0 {
		t.Fatalf("editor ran: %#v", calls)
	}
}
