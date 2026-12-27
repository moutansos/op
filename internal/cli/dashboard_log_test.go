package cli

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestLoggerUsesStderrUntilTheDashboardSilencesIt(t *testing.T) {
	runtime := t.TempDir()
	var stderr strings.Builder
	r := &runner{options: Options{
		Stderr: &stderr,
		LookupEnv: func(name string) string {
			if name == "XDG_RUNTIME_DIR" {
				return runtime
			}
			return ""
		},
	}}

	r.logger().Info("visible on the terminal")
	if !strings.Contains(stderr.String(), "visible on the terminal") {
		t.Fatalf("stderr = %q", stderr.String())
	}

	stop := r.silenceDashboardLogs()
	r.logger().Info("idle chatter")
	r.logger().Warn("kept problem")
	if strings.Contains(stderr.String(), "idle chatter") || strings.Contains(stderr.String(), "kept problem") {
		t.Fatalf("dashboard log leaked onto stderr: %s", stderr.String())
	}
	path := filepath.Join(runtime, "op", "dashboard.log")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "idle chatter") || !strings.Contains(string(body), "kept problem") {
		t.Fatalf("dashboard.log = %q", body)
	}

	stop()
	r.logger().Info("visible again")
	if !strings.Contains(stderr.String(), "visible again") {
		t.Fatalf("stderr after restore = %q", stderr.String())
	}
}

func TestCappedLogTruncatesAndIgnoresWritesAfterClose(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dashboard.log")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	log := &cappedLog{file: file, max: 16}
	if _, err := log.Write([]byte("0123456789")); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Write([]byte("abcdefghij")); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "abcdefghij" {
		t.Fatalf("after truncate = %q", body)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := log.Write([]byte("zzzz")); err != nil {
		t.Fatal(err)
	}
	body, err = os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "abcdefghij" {
		t.Fatalf("write after close changed the file: %q", body)
	}
}

func TestCappedLogCloseDuringWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dashboard.log")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_APPEND, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	log := &cappedLog{file: file, max: 64}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 40 {
				_, _ = log.Write([]byte("scheduled idle notification\n"))
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		_ = log.Close()
	}()
	wg.Wait()
}
