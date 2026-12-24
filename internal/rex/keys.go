package rex

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"

	"github.com/moutansos/op/internal/domain"
	"github.com/moutansos/op/internal/workspace"
)

const (
	keysFile   = "op.lua"
	keysMarker = `-- Written by "op rex install-keys"`
)

//go:embed keys.lua
var keysScript string

var requiresKeys = regexp.MustCompile(`(?m)^[ \t]*(local[ \t]+\w+[ \t]*=[ \t]*)?require[ \t]*\(?[ \t]*["']op["']`)

// KeysOptions configures InstallKeys.
type KeysOptions struct {
	// Directory holds init.lua. When empty, Rex is asked where its
	// configuration is, and reloads it afterwards.
	Directory string
	// Op is the executable the keys run. When empty, it is op.exe where
	// build.ps1 installs it, or the running op outside Windows.
	Op string
	// Force replaces an op.lua that op did not write.
	Force bool
}

// KeysResult reports what InstallKeys did.
type KeysResult struct {
	KeysPath   string
	ConfigPath string
	// Linked reports whether init.lua had to be changed to load the keys.
	Linked bool
	// Reloaded is false when Rex is not running or was not asked to.
	Reloaded bool
}

// InstallKeys writes op's key bindings to a file of their own beside Rex's
// init.lua, which it makes load them. Rex takes bindings only from its
// configuration, so they cannot be set at runtime the way tmux's are.
func InstallKeys(ctx context.Context, client Client, options KeysOptions) (KeysResult, error) {
	const op = "rex.install_keys"
	program, err := keysProgram(ctx, options.Op)
	if err != nil {
		return KeysResult{}, err
	}
	var configPath string
	if options.Directory != "" {
		configPath = filepath.Join(options.Directory, "init.lua")
	} else if configPath, err = client.configPath(ctx); err != nil {
		return KeysResult{}, dependencyError(op, "locate rex configuration", err)
	}
	result := KeysResult{KeysPath: filepath.Join(filepath.Dir(configPath), keysFile), ConfigPath: configPath}

	existing, err := os.ReadFile(result.KeysPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return KeysResult{}, domain.ResourceError(domain.ErrorCodeConfig, op, result.KeysPath, "read rex key bindings", err)
	}
	if err == nil && !options.Force && !strings.HasPrefix(string(existing), keysMarker) {
		return KeysResult{}, domain.ResourceError(domain.ErrorCodeConflict, op, result.KeysPath, "file was not written by op; use --force to replace it", nil)
	}
	config, err := os.ReadFile(configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return KeysResult{}, domain.ResourceError(domain.ErrorCodeConfig, op, configPath, "read rex configuration", err)
	}
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		return KeysResult{}, domain.ResourceError(domain.ErrorCodeConfig, op, configPath, "create rex configuration directory", err)
	}
	if err := os.WriteFile(result.KeysPath, []byte(strings.Replace(keysScript, "@OP@", program, 1)), 0o644); err != nil {
		return KeysResult{}, domain.ResourceError(domain.ErrorCodeConfig, op, result.KeysPath, "write rex key bindings", err)
	}
	if !requiresKeys.Match(config) {
		if err := appendRequire(configPath, string(config)); err != nil {
			return KeysResult{}, domain.ResourceError(domain.ErrorCodeConfig, op, configPath, "load key bindings from rex configuration", err)
		}
		result.Linked = true
	}
	if options.Directory != "" {
		return result, nil
	}
	if err := client.call(ctx, nil, "", "--autostart=false", "config", "reload"); err != nil {
		if notRunning(err) {
			return result, nil
		}
		return result, dependencyError(op, "reload rex configuration", err)
	}
	result.Reloaded = true
	return result, nil
}

// appendRequire leaves the rest of the file as it is, including its line
// endings.
func appendRequire(path, config string) error {
	newline := "\n"
	if strings.Contains(config, "\r\n") {
		newline = "\r\n"
	}
	line := `require("op")` + newline
	if config != "" {
		line = newline + line
		if !strings.HasSuffix(config, "\n") {
			line = newline + line
		}
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = file.WriteString(line)
	return errors.Join(err, file.Close())
}

// configPath asks Rex for its configuration file. Rex reports the path even
// when the file has mistakes in it, which make the command fail.
func (c Client) configPath(ctx context.Context) (string, error) {
	run := c.RunCommand
	if run == nil {
		run = runExecutable
	}
	stdout, _, err := run(ctx, []string{"config", "check"}, "")
	for line := range strings.Lines(string(stdout)) {
		if path, found := strings.CutPrefix(line, "path: "); found {
			return workspace.LocalPath(ctx, strings.TrimSpace(path))
		}
	}
	if err == nil {
		err = errors.New("rex did not report its configuration path")
	}
	return "", err
}

// keysProgram returns the Lua expression for the op executable.
func keysProgram(ctx context.Context, path string) (string, error) {
	const op = "rex.install_keys"
	windows := runtime.GOOS == "windows" || workspace.WSL()
	expression := ""
	if path == "" && windows {
		path = filepath.Join(localAppData(ctx), "Programs", "op", "op.exe")
		expression = `os.getenv("LOCALAPPDATA") .. "\\Programs\\op\\op.exe"`
	} else if path == "" {
		executable, err := os.Executable()
		if err != nil {
			return "", domain.NewError(domain.ErrorCodeDependency, op, "locate current executable", err)
		}
		path = executable
	}
	local, err := workspace.LocalPath(ctx, path)
	if err == nil {
		local, err = filepath.Abs(local)
	}
	if err != nil {
		return "", domain.ResourceError(domain.ErrorCodeInvalidArgument, op, path, "resolve op executable", err)
	}
	if info, err := os.Stat(local); err != nil || info.IsDir() {
		return "", domain.ResourceError(domain.ErrorCodeNotFound, op, local, "op executable was not found; choose it with --op", err)
	}
	if windows && !strings.EqualFold(filepath.Ext(local), ".exe") {
		return "", domain.ResourceError(domain.ErrorCodeInvalidArgument, op, local, "rex runs on Windows and needs the path of op.exe", nil)
	}
	if expression != "" {
		return expression, nil
	}
	native, err := workspace.WindowsPath(ctx, local)
	if err != nil {
		return "", domain.ResourceError(domain.ErrorCodeInvalidArgument, op, local, "convert op path for rex", err)
	}
	return fmt.Sprintf(`"%s"`, strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(native)), nil
}
