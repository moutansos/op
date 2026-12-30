package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// openCodeLookupTimeout bounds the OpenCode lookups so a stuck service delays
// the popup instead of hanging it; the viewer then uses the pane checkout.
const openCodeLookupTimeout = 3 * time.Second

// The OpenCode TUI titles its terminal "OC | <session title>", shortening
// titles over 40 runes to 37 followed by an ellipsis.
const (
	openCodeTitlePrefix = "OC | "
	openCodeTitleLimit  = 40
)

var openCodeSessionIDPattern = regexp.MustCompile(`^ses[A-Za-z0-9_]{1,100}$`)

type openCodeSession struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Location struct {
		Directory string `json:"directory"`
	} `json:"location"`
	Time struct {
		Updated float64 `json:"updated"`
	} `json:"time"`

	// binary is the CLI that found the session.
	binary string
	// focused reports that the pane title names this session and no other. An
	// untitled tab or a shared title still gives a likely directory, but does
	// not say whose pull requests to open.
	focused bool
}

type openCodePane struct {
	command, title, path string
	args                 []string
}

// shownOpenCodeSession is the OpenCode session shown in the pane a checkout
// popup was opened from, which is the focused tab's when the TUI has several.
// A session can be moved to another checkout, such as a worktree, while the
// TUI process stays in the directory it started in, so the pane path alone
// names the wrong checkout. It returns a session without an ID when the pane
// is not showing one that can be found.
func (r *runner) shownOpenCodeSession(ctx context.Context, panePath string) openCodeSession {
	paneID := strings.TrimSpace(r.options.LookupEnv("TMUX_PANE"))
	if paneID == "" {
		return openCodeSession{}
	}
	ctx, cancel := context.WithTimeout(ctx, openCodeLookupTimeout)
	defer cancel()
	pane, ok := r.readOpenCodePane(ctx, paneID)
	if !ok {
		return openCodeSession{}
	}
	if pane.path == "" {
		pane.path = panePath
	}
	binary := r.openCodeBinary(pane.command)
	if binary == "" {
		return openCodeSession{}
	}
	// op's harness starts sessions with --session, which names the session
	// exactly as long as the TUI has not switched to another one since.
	if id := openCodeSessionFlag(pane.args); id != "" {
		if session, ok := r.getOpenCodeSession(ctx, binary, id); ok && openCodeTitleMatches(pane.title, session.Title) {
			session.binary = binary
			session.focused = strings.HasPrefix(pane.title, openCodeTitlePrefix)
			return session
		}
	}
	session := r.findOpenCodeSessionByTitle(ctx, binary, pane)
	session.binary = binary
	return session
}

func (r *runner) readOpenCodePane(ctx context.Context, paneID string) (openCodePane, bool) {
	var stdout, stderr bytes.Buffer
	format := "#{pane_current_command}\t#{pane_pid}\t#{pane_current_path}\t#{pane_title}"
	if err := r.options.RunCommand(ctx, "tmux", []string{"display-message", "-p", "-t", paneID, format}, &stdout, &stderr); err != nil {
		return openCodePane{}, false
	}
	fields := strings.SplitN(strings.TrimRight(stdout.String(), "\r\n"), "\t", 4)
	if len(fields) != 4 {
		return openCodePane{}, false
	}
	pane := openCodePane{command: fields[0], path: fields[2], title: fields[3]}
	if pid, err := strconv.ParseInt(fields[1], 10, 32); err == nil && pid > 0 {
		foreground := r.options.ForegroundProcess(int32(pid))
		if foreground.Valid && isOpenCodeCommand(foreground.Command, foreground.Args) {
			pane.args = foreground.Args
			if !isOpenCodeCommand(pane.command, nil) {
				pane.command = foreground.Command
			}
		}
	}
	if !isOpenCodeCommand(pane.command, nil) && !strings.HasPrefix(pane.title, openCodeTitlePrefix) {
		return openCodePane{}, false
	}
	return pane, true
}

// openCodeBinary picks the CLI whose api command reaches the pane's service,
// preferring the executable the pane runs.
func (r *runner) openCodeBinary(command string) string {
	candidates := []string{"opencode", "opencode2"}
	if name := openCodeCommandName(command); name != "" {
		candidates = append([]string{name}, candidates...)
	}
	for _, candidate := range candidates {
		if _, err := r.options.LookPath(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

func (r *runner) getOpenCodeSession(ctx context.Context, binary, id string) (openCodeSession, bool) {
	var payload struct {
		Data openCodeSession `json:"data"`
	}
	if !r.openCodeAPI(ctx, binary, "/api/session/"+url.PathEscape(id), &payload) || payload.Data.Location.Directory == "" {
		return openCodeSession{}, false
	}
	return payload.Data, true
}

// findOpenCodeSessionByTitle matches the pane title against session titles.
// Titles are not unique, so only sessions in the pane's checkout or another
// worktree of its repository count, and the most recently updated one wins.
func (r *runner) findOpenCodeSessionByTitle(ctx context.Context, binary string, pane openCodePane) openCodeSession {
	title, ok := strings.CutPrefix(pane.title, openCodeTitlePrefix)
	if !ok || title == "" {
		return openCodeSession{}
	}
	query := url.Values{}
	query.Set("search", strings.TrimSuffix(title, "…"))
	query.Set("limit", "50")
	var payload struct {
		Data []openCodeSession `json:"data"`
	}
	if !r.openCodeAPI(ctx, binary, "/api/session?"+query.Encode(), &payload) {
		return openCodeSession{}
	}
	paneRepository := ""
	var best openCodeSession
	matches := 0
	for _, session := range payload.Data {
		directory := session.Location.Directory
		if directory == "" || !openCodeTitleMatches(pane.title, session.Title) {
			continue
		}
		if filepath.Clean(directory) != filepath.Clean(pane.path) {
			if paneRepository == "" {
				if paneRepository = r.gitCommonDirectory(ctx, pane.path); paneRepository == "" {
					continue
				}
			}
			if r.gitCommonDirectory(ctx, directory) != paneRepository {
				continue
			}
		}
		matches++
		if best.ID == "" || session.Time.Updated > best.Time.Updated {
			best = session
		}
	}
	best.focused = matches == 1
	return best
}

func (r *runner) openCodeAPI(ctx context.Context, binary, path string, target any) bool {
	var stdout, stderr bytes.Buffer
	if err := r.options.RunCommand(ctx, binary, []string{"api", "get", path}, &stdout, &stderr); err != nil {
		return false
	}
	return json.Unmarshal(stdout.Bytes(), target) == nil
}

func (r *runner) gitCommonDirectory(ctx context.Context, directory string) string {
	if directory == "" {
		return ""
	}
	var stdout, stderr bytes.Buffer
	if err := r.options.RunCommand(ctx, "git", []string{"-C", directory, "rev-parse", "--path-format=absolute", "--git-common-dir"}, &stdout, &stderr); err != nil {
		return ""
	}
	return filepath.Clean(strings.TrimSpace(stdout.String()))
}

// openCodeTitleMatches reports whether a pane title is the one the OpenCode
// TUI sets for a session title. A pane without a session title, such as one
// still titled "OpenCode", cannot contradict the session.
func openCodeTitleMatches(paneTitle, sessionTitle string) bool {
	shown, ok := strings.CutPrefix(paneTitle, openCodeTitlePrefix)
	if !ok {
		return true
	}
	if runes := []rune(sessionTitle); len(runes) > openCodeTitleLimit {
		return shown == string(runes[:openCodeTitleLimit-3])+"…"
	}
	return shown == sessionTitle
}

// openCodeSessionFlag reads --session or -s from an OpenCode command line.
func openCodeSessionFlag(args []string) string {
	for index, arg := range args {
		value := ""
		switch {
		case arg == "--session" || arg == "-s":
			if index+1 < len(args) {
				value = args[index+1]
			}
		case strings.HasPrefix(arg, "--session="):
			value = strings.TrimPrefix(arg, "--session=")
		}
		if openCodeSessionIDPattern.MatchString(value) {
			return value
		}
	}
	return ""
}

func isOpenCodeCommand(command string, args []string) bool {
	if openCodeCommandName(command) != "" {
		return true
	}
	// A TUI started through its runtime is bun or node running the OpenCode
	// script.
	if len(args) < 2 {
		return false
	}
	if runtime := strings.ToLower(filepath.Base(args[0])); runtime != "bun" && runtime != "node" {
		return false
	}
	for _, arg := range args[1:] {
		if strings.Contains(strings.ToLower(arg), "opencode") {
			return true
		}
	}
	return false
}

// openCodeCommandName normalizes an OpenCode executable name, so opencode.exe
// started through WSL interop is opencode.
func openCodeCommandName(command string) string {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(strings.TrimSpace(command))), ".exe")
	if name == "opencode" || name == "opencode2" {
		return name
	}
	return ""
}
