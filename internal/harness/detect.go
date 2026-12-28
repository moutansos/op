// Package harness finds the coding-agent harnesses installed on this machine
// and starts, watches, and stops runs of them on request.
//
// A run is one agent working on one prompt in one directory. Claude Code and
// Codex run in a tmux pane; OpenCode runs in its V2 background service, with
// a tmux window attached only when the run is visible.
package harness

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Names of the harnesses op can start.
const (
	OpenCode = "opencode"
	Claude   = "claude"
	Codex    = "codex"
)

// Launchable lists the harnesses runs can use, in the order they are reported.
var Launchable = []string{OpenCode, Claude, Codex}

// detectOnly are agents op recognizes in tmux panes but does not start.
var detectOnly = []struct{ name, command string }{
	{"grok", "grok"},
	{"gemini", "gemini"},
	{"aider", "aider"},
	{"copilot", "copilot"},
	{"antigravity", "agy"},
}

const (
	ViaTmux            = "tmux"
	ViaOpenCodeService = "opencode-service"
)

// Tool is one program found (or looked for) on this machine.
type Tool struct {
	Name      string `json:"name"`
	Installed bool   `json:"installed"`
	Path      string `json:"path,omitempty"`
	Version   string `json:"version,omitempty"`
	// Launchable reports whether POST /v1/runs can start it now.
	Launchable bool `json:"launchable"`
	// Via says how a run of it is hosted: tmux or opencode-service.
	Via    string `json:"via,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// Inventory is what GET /v1/harnesses returns.
type Inventory struct {
	Harnesses []Tool    `json:"harnesses"`
	Tmux      Tool      `json:"tmux"`
	Runs      RunsInfo  `json:"runs"`
	CheckedAt time.Time `json:"checkedAt"`
}

// RunsInfo says whether this op accepts runs and how many are going.
type RunsInfo struct {
	Enabled   bool `json:"enabled"`
	Active    int  `json:"active"`
	MaxActive int  `json:"maxActive"`
}

// Find reports whether a harness is in the inventory and can be launched.
func (i Inventory) Find(name string) (Tool, bool) {
	for _, tool := range i.Harnesses {
		if tool.Name == name {
			return tool, true
		}
	}
	return Tool{}, false
}

// searchDirectories is where harnesses are looked for. A service manager
// often starts op with a short PATH, so the usual per-user install
// directories are searched after it.
func searchDirectories(path, home string) []string {
	var dirs []string
	seen := map[string]bool{}
	add := func(dir string) {
		if dir == "" || !filepath.IsAbs(dir) {
			return
		}
		dir = filepath.Clean(dir)
		if !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	for _, dir := range filepath.SplitList(path) {
		add(dir)
	}
	if home != "" {
		for _, dir := range []string{".local/bin", "bin", ".opencode/bin", ".bun/bin", ".npm-global/bin", "n/bin", "go/bin", ".cargo/bin"} {
			add(filepath.Join(home, dir))
		}
	}
	add("/usr/local/bin")
	add("/usr/bin")
	return dirs
}

// SearchPath is the PATH runs are started with, so a harness that starts
// helpers (node, git) finds them where it was found itself.
func SearchPath() string {
	home, _ := os.UserHomeDir()
	return strings.Join(searchDirectories(os.Getenv("PATH"), home), string(os.PathListSeparator))
}

func executableNames(name string) []string {
	if runtime.GOOS == "windows" {
		return []string{name + ".exe", name + ".cmd", name}
	}
	return []string{name}
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return runtime.GOOS == "windows" || info.Mode()&0o111 != 0
}

// candidates returns every executable named name in dirs, in search order.
func candidates(dirs []string, names ...string) []string {
	var found []string
	for _, dir := range dirs {
		for _, name := range names {
			for _, file := range executableNames(name) {
				path := filepath.Join(dir, file)
				if isExecutable(path) {
					found = append(found, path)
				}
			}
		}
	}
	return found
}

var versionPattern = regexp.MustCompile(`(\d+)\.(\d+)(?:\.(\d+))?`)

func parseVersion(output string) (string, int) {
	match := versionPattern.FindStringSubmatch(output)
	if match == nil {
		return "", 0
	}
	major, _ := strconv.Atoi(match[1])
	return match[0], major
}

const versionTimeout = 10 * time.Second

func (d *Detector) version(ctx context.Context, path string) (string, int) {
	ctx, cancel := context.WithTimeout(ctx, versionTimeout)
	defer cancel()
	result, err := d.runner.Run(ctx, Command{Path: path, Args: []string{"--version"}, Env: []string{"PATH=" + strings.Join(d.dirs(), string(os.PathListSeparator))}})
	if err != nil && result.Stdout == "" && result.Stderr == "" {
		return "", 0
	}
	return parseVersion(result.Stdout + "\n" + result.Stderr)
}

// Detector finds harnesses and caches what it found for a short while,
// since each check starts every harness once to read its version.
type Detector struct {
	runner Runner
	dirs   func() []string
	ttl    time.Duration
	now    func() time.Time

	mu      sync.Mutex
	cached  Inventory
	checked time.Time
}

const inventoryTTL = 30 * time.Second

func NewDetector(runner Runner) *Detector {
	if runner == nil {
		runner = ExecRunner{}
	}
	return &Detector{
		runner: runner,
		dirs: func() []string {
			home, _ := os.UserHomeDir()
			return searchDirectories(os.Getenv("PATH"), home)
		},
		ttl: inventoryTTL,
		now: time.Now,
	}
}

// Inventory returns the harnesses on this machine. refresh skips the cache.
// Runs fields are left for the caller to fill in.
//
// Detection does not stop when ctx does: the result is cached and shared, so
// one caller going away must not leave every harness looking broken for the
// next 30 seconds.
func (d *Detector) Inventory(ctx context.Context, refresh bool) Inventory {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !refresh && !d.checked.IsZero() && d.now().Sub(d.checked) < d.ttl {
		return cloneInventory(d.cached)
	}
	detectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*versionTimeout)
	defer cancel()
	d.cached = d.detect(detectCtx)
	d.checked = d.now()
	return cloneInventory(d.cached)
}

func cloneInventory(inventory Inventory) Inventory {
	inventory.Harnesses = append([]Tool(nil), inventory.Harnesses...)
	return inventory
}

// detect reads every version at once, since each one starts a program
// that may take a few seconds.
func (d *Detector) detect(ctx context.Context) Inventory {
	dirs := d.dirs()
	inventory := Inventory{CheckedAt: d.now().UTC()}
	inventory.Tmux = Tool{Name: "tmux"}
	if found := candidates(dirs, "tmux"); len(found) > 0 {
		inventory.Tmux.Installed, inventory.Tmux.Path = true, found[0]
	}
	tools := []Tool{{Name: OpenCode}}
	for _, name := range []string{Claude, Codex} {
		tool := Tool{Name: name, Via: ViaTmux}
		if found := candidates(dirs, name); len(found) > 0 {
			tool.Installed, tool.Path = true, found[0]
			tool.Launchable = inventory.Tmux.Installed
			if !tool.Launchable {
				tool.Detail = "runs of " + name + " need tmux, which was not found"
			}
		}
		tools = append(tools, tool)
	}
	for _, agent := range detectOnly {
		tool := Tool{Name: agent.name}
		if found := candidates(dirs, agent.command); len(found) > 0 {
			tool.Installed, tool.Path = true, found[0]
			tool.Detail = "op recognizes " + agent.name + " in tmux panes but does not start runs of it"
		}
		tools = append(tools, tool)
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); tools[0] = d.detectOpenCode(ctx, dirs) }()
	if inventory.Tmux.Installed {
		wg.Add(1)
		go func() { defer wg.Done(); inventory.Tmux.Version, _ = d.version(ctx, inventory.Tmux.Path) }()
	}
	for i := 1; i < len(tools); i++ {
		if !tools[i].Installed {
			continue
		}
		wg.Add(1)
		go func(tool *Tool) { defer wg.Done(); tool.Version, _ = d.version(ctx, tool.Path) }(&tools[i])
	}
	wg.Wait()
	inventory.Harnesses = tools
	return inventory
}

// detectOpenCode uses the first opencode or opencode2 that is V2 or newer.
// Runs talk to OpenCode's background service through `opencode api`, which
// V1 does not have, so a V1 earlier on PATH must not hide a V2 after it.
func (d *Detector) detectOpenCode(ctx context.Context, dirs []string) Tool {
	tool := Tool{Name: OpenCode, Via: ViaOpenCodeService}
	var old Tool
	for _, path := range candidates(dirs, "opencode", "opencode2") {
		version, major := d.version(ctx, path)
		if major >= 2 {
			tool.Installed, tool.Path, tool.Version, tool.Launchable = true, path, version, true
			return tool
		}
		if !old.Installed {
			old = Tool{Name: OpenCode, Via: ViaOpenCodeService, Installed: true, Path: path, Version: version}
		}
	}
	if old.Installed {
		old.Detail = "runs need OpenCode V2 (opencode api); the opencode found is older"
		if old.Version == "" {
			old.Detail = "runs need OpenCode V2 (opencode api); the opencode found did not report a version"
		}
		return old
	}
	return tool
}
