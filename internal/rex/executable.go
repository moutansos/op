package rex

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/moutansos/op/internal/workspace"
)

var installed struct {
	mu           sync.Mutex
	path         string
	localAppData string
}

// findExecutable returns the Rex CLI. The Windows installer does not add it to
// PATH, so its install directory is checked too.
func findExecutable(ctx context.Context) (string, error) {
	installed.mu.Lock()
	defer installed.mu.Unlock()
	if installed.path != "" {
		return installed.path, nil
	}
	windows := runtime.GOOS == "windows" || workspace.WSL()
	name := "rex"
	if windows {
		name = "rex.exe"
	}
	if path, err := exec.LookPath(name); err == nil {
		installed.path = path
		return path, nil
	}
	if !windows {
		return "", errNotInstalled
	}
	if installed.localAppData == "" {
		installed.localAppData = localAppData(ctx)
	}
	if installed.localAppData == "" {
		return "", errNotInstalled
	}
	path := filepath.Join(installed.localAppData, "Superlogical", "Rex", "bin", name)
	if info, err := os.Stat(path); err != nil || info.IsDir() {
		return "", errNotInstalled
	}
	installed.path = path
	return path, nil
}

// localAppData returns the Windows user's local application data directory as
// a path this process can open.
func localAppData(ctx context.Context) string {
	if runtime.GOOS == "windows" {
		return os.Getenv("LOCALAPPDATA")
	}
	output, err := exec.CommandContext(ctx, "cmd.exe", "/d", "/c", "echo %LOCALAPPDATA%").Output()
	directory := strings.TrimSpace(string(output))
	if err != nil || directory == "" || strings.HasPrefix(directory, "%") {
		return ""
	}
	path, err := workspace.LocalPath(ctx, directory)
	if err != nil {
		return ""
	}
	return path
}
