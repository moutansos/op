package rex

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/moutansos/op/internal/domain"
)

func TestInstallKeysLoadsThemOnce(t *testing.T) {
	directory := t.TempDir()
	config := filepath.Join(directory, "init.lua")
	writeFile(t, config, "-- mine\r\nrex.bind(\"a\", \"b\")")
	var calls []string
	reload := error(nil)
	client := Client{RunCommand: func(_ context.Context, args []string, _ string) ([]byte, []byte, error) {
		call := strings.Join(args, " ")
		calls = append(calls, call)
		if call == "config check" {
			return []byte("path: " + config + "\r\nexists: yes\r\n"), nil, errors.New("exit status 1")
		}
		if reload != nil {
			return nil, []byte(reload.Error()), errors.New("exit status 1")
		}
		return nil, nil, nil
	}}
	options := KeysOptions{Op: fakeOp(t)}

	result, err := InstallKeys(context.Background(), client, options)
	if err != nil || !result.Linked || !result.Reloaded || result.ConfigPath != config {
		t.Fatalf("InstallKeys() = %+v, %v", result, err)
	}
	if want := []string{"config check", "--autostart=false config reload"}; !equal(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
	linked := "-- mine\r\nrex.bind(\"a\", \"b\")\r\n\r\nrequire(\"op\")\r\n"
	if got := readFile(t, config); got != linked {
		t.Fatalf("init.lua = %q", got)
	}
	keys := readFile(t, filepath.Join(directory, "op.lua"))
	if !strings.HasPrefix(keys, keysMarker) || strings.Contains(keys, "@OP@") || !strings.Contains(keys, "op.exe\"\n") {
		t.Fatalf("op.lua = %s", keys)
	}

	reload = errors.New("Error: no Rex server is running at pipe, and autostart is disabled")
	result, err = InstallKeys(context.Background(), client, options)
	if err != nil || result.Linked || result.Reloaded || readFile(t, config) != linked {
		t.Fatalf("second InstallKeys() = %+v, %v", result, err)
	}

	reload = errors.New("Error: the configuration has errors")
	if result, err = InstallKeys(context.Background(), client, options); err == nil || result.KeysPath == "" {
		t.Fatalf("InstallKeys() with a broken configuration = %+v, %v", result, err)
	}
}

func TestInstallKeysInADirectory(t *testing.T) {
	client := Client{RunCommand: func(_ context.Context, args []string, _ string) ([]byte, []byte, error) {
		t.Fatalf("ran rex %v", args)
		return nil, nil, nil
	}}
	directory := filepath.Join(t.TempDir(), "rex")
	options := KeysOptions{Directory: directory, Op: fakeOp(t)}
	result, err := InstallKeys(context.Background(), client, options)
	if err != nil || !result.Linked || result.Reloaded {
		t.Fatalf("InstallKeys() = %+v, %v", result, err)
	}
	if got := readFile(t, filepath.Join(directory, "init.lua")); got != "require(\"op\")\n" {
		t.Fatalf("init.lua = %q", got)
	}

	writeFile(t, result.KeysPath, "-- my own op.lua\n")
	if _, err := InstallKeys(context.Background(), client, options); !domain.IsCode(err, domain.ErrorCodeConflict) {
		t.Fatalf("replacing another op.lua error = %v", err)
	}
	options.Force = true
	if _, err := InstallKeys(context.Background(), client, options); err != nil || !strings.HasPrefix(readFile(t, result.KeysPath), keysMarker) {
		t.Fatalf("forced InstallKeys() error = %v", err)
	}

	options.Op = filepath.Join(directory, "missing.exe")
	if _, err := InstallKeys(context.Background(), client, options); !domain.IsCode(err, domain.ErrorCodeNotFound) {
		t.Fatalf("missing op error = %v", err)
	}
}

func TestRequiresKeys(t *testing.T) {
	for config, want := range map[string]bool{
		"require(\"op\")\n":           true,
		"x()\n  require 'op'\n":       true,
		"local op = require(\"op\")":  true,
		"-- require(\"op\")\n":        false,
		"require(\"options\")\n":      false,
		"local op = os.getenv(\"X\")": false,
	} {
		if got := requiresKeys.MatchString(config); got != want {
			t.Errorf("requiresKeys(%q) = %v", config, got)
		}
	}
}

func fakeOp(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "op.exe")
	writeFile(t, path, "")
	return path
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}
