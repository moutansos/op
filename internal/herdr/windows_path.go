package herdr

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"sync"
)

// windowsPath converts a Linux path to the Windows path the Herdr server
// should use. Paths that are already Windows paths pass through. Under WSL,
// conversion goes through wslpath so /mnt/c and the automount point stay
// accurate; elsewhere the path is returned unchanged.
func windowsPath(ctx context.Context, path string) (string, error) {
	if path == "" || isWindowsPath(path) || !wsl() {
		return path, nil
	}
	command := exec.CommandContext(ctx, "wslpath", "-w", path)
	output, err := command.Output()
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", err
	}
	converted := strings.TrimSpace(string(output))
	if converted == "" {
		return "", errEmptyConversion
	}
	return converted, nil
}

type emptyConversionError struct{}

func (emptyConversionError) Error() string { return "wslpath returned an empty path" }

var errEmptyConversion = emptyConversionError{}

func isWindowsPath(path string) bool {
	if len(path) >= 3 && path[1] == ':' && (path[2] == '\\' || path[2] == '/') {
		return true
	}
	return strings.HasPrefix(path, `\\`)
}

var (
	wslOnce   sync.Once
	wslResult bool
)

func wsl() bool {
	wslOnce.Do(func() {
		_, err := os.Stat("/proc/sys/fs/binfmt_misc/WSLInterop")
		wslResult = err == nil
	})
	return wslResult
}
