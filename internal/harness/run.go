package harness

import (
	"crypto/rand"
	"encoding/base32"
	"fmt"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/moutansos/op/internal/domain"
)

type Status string

const (
	StatusStarting Status = "starting"
	StatusRunning  Status = "running"
	StatusIdle     Status = "idle"
	StatusBlocked  Status = "blocked"
	StatusExited   Status = "exited"
	StatusStopped  Status = "stopped"
	StatusFailed   Status = "failed"
	StatusUnknown  Status = "unknown"
)

// Active reports a run that may still have an agent, a window, or a
// directory to clean up.
func (s Status) Active() bool {
	return s != StatusStopped && s != StatusFailed
}

const (
	Hidden  = "hidden"
	Visible = "visible"
)

// ProjectRequest says where the agent works. An existing project is used in
// place; an ephemeral one is a scratch directory op creates and removes.
type ProjectRequest struct {
	ID        string `json:"id,omitempty"`
	Path      string `json:"path,omitempty"`
	Ephemeral bool   `json:"ephemeral,omitempty"`
	Repo      string `json:"repo,omitempty"`
	Ref       string `json:"ref,omitempty"`
	Keep      bool   `json:"keep,omitempty"`
}

type StartRequest struct {
	Harness    string          `json:"harness"`
	Prompt     string          `json:"prompt"`
	Model      string          `json:"model,omitempty"`
	Visibility string          `json:"visibility,omitempty"`
	Project    *ProjectRequest `json:"project,omitempty"`
	// SessionID is Claude's --session-id. op makes one when it is empty.
	SessionID string `json:"sessionId,omitempty"`
	// Title and Metadata label an OpenCode session.
	Title    string            `json:"title,omitempty"`
	Metadata map[string]string `json:"metadata,omitempty"`
	// AddDirs are extra directories Claude may read without asking.
	AddDirs []string `json:"addDirs,omitempty"`
}

const (
	ProjectExisting  = "existing"
	ProjectEphemeral = "ephemeral"
)

type Project struct {
	Kind    string `json:"kind"`
	ID      string `json:"id,omitempty"`
	Path    string `json:"path"`
	Source  string `json:"source,omitempty"`
	Repo    string `json:"repo,omitempty"`
	Ref     string `json:"ref,omitempty"`
	Keep    bool   `json:"keep,omitempty"`
	Removed bool   `json:"removed,omitempty"`
}

const (
	TargetTmuxSession = "tmux-session"
	TargetTmuxWindow  = "tmux-window"
	TargetOpenCode    = "opencode-session"
)

type Target struct {
	Kind        string `json:"kind,omitempty"`
	SessionID   string `json:"sessionId,omitempty"`
	TmuxSession string `json:"tmuxSession,omitempty"`
	WindowID    string `json:"windowId,omitempty"`
	PaneID      string `json:"paneId,omitempty"`
}

type Run struct {
	ID          string     `json:"id"`
	Status      Status     `json:"status"`
	Detail      string     `json:"detail,omitempty"`
	Harness     string     `json:"harness"`
	HarnessPath string     `json:"harnessPath,omitempty"`
	Model       string     `json:"model,omitempty"`
	Visibility  string     `json:"visibility"`
	Project     Project    `json:"project"`
	Target      Target     `json:"target"`
	ExitCode    *int       `json:"exitCode,omitempty"`
	CreatedAt   time.Time  `json:"createdAt"`
	StartedAt   *time.Time `json:"startedAt,omitempty"`
	CheckedAt   *time.Time `json:"checkedAt,omitempty"`
	StoppedAt   *time.Time `json:"stoppedAt,omitempty"`

	// Fields kept for op itself.
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	Fingerprint    string `json:"fingerprint,omitempty"`
}

func (r Run) clone() Run {
	if r.ExitCode != nil {
		code := *r.ExitCode
		r.ExitCode = &code
	}
	if r.StartedAt != nil {
		at := *r.StartedAt
		r.StartedAt = &at
	}
	if r.StoppedAt != nil {
		at := *r.StoppedAt
		r.StoppedAt = &at
	}
	if r.CheckedAt != nil {
		at := *r.CheckedAt
		r.CheckedAt = &at
	}
	return r
}

// public drops the fields only op uses.
func (r Run) public() Run {
	r = r.clone()
	r.IdempotencyKey, r.Fingerprint = "", ""
	return r
}

var (
	idPattern       = regexp.MustCompile(`^run_[a-z2-7]{16}$`)
	modelPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+#-]{0,199}$`)
	uuidPattern     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	metadataPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_.-]{0,63}$`)
)

func ValidID(id string) bool { return idPattern.MatchString(id) }

func newRunID() string {
	var raw [10]byte
	_, _ = rand.Read(raw[:])
	return "run_" + strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw[:]))
}

func newUUID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	raw[6] = raw[6]&0x0f | 0x40
	raw[8] = raw[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:])
}

const (
	maxPromptBytes = 64 << 10
	maxAddDirs     = 8
	maxMetadata    = 16
)

const opValidate = "harness.validate"

func invalid(field, message string) error {
	return domain.FieldError(domain.ErrorCodeInvalidArgument, opValidate, field, message)
}

func hasControl(value string) bool { return strings.IndexFunc(value, unicode.IsControl) >= 0 }

// normalize checks a start request and fills defaults.
func normalize(in StartRequest) (StartRequest, error) {
	out := in
	if strings.TrimSpace(out.Prompt) == "" {
		return out, invalid("prompt", "is required")
	}
	if len(out.Prompt) > maxPromptBytes || strings.ContainsRune(out.Prompt, 0) {
		return out, invalid("prompt", "must be at most 64 KiB of text")
	}
	out.Harness = strings.ToLower(strings.TrimSpace(out.Harness))
	if !slices.Contains(Launchable, out.Harness) {
		return out, invalid("harness", "must be one of "+strings.Join(Launchable, ", "))
	}
	out.Model = strings.TrimSpace(out.Model)
	if out.Model != "" && !modelPattern.MatchString(out.Model) {
		return out, invalid("model", "is not a valid model id")
	}
	if out.Harness == OpenCode && out.Model != "" {
		if _, err := parseOpenCodeModel(out.Model); err != nil {
			return out, err
		}
	}
	switch out.Visibility {
	case "":
		out.Visibility = Hidden
	case Hidden, Visible:
	default:
		return out, invalid("visibility", "must be hidden or visible")
	}
	out.SessionID = strings.TrimSpace(out.SessionID)
	if out.SessionID != "" && (out.Harness != Claude || !uuidPattern.MatchString(out.SessionID)) {
		return out, invalid("sessionId", "is a lowercase UUID, and only Claude takes one")
	}
	if out.Harness == Claude && out.SessionID == "" {
		out.SessionID = newUUID()
	}
	if (out.Title != "" || len(out.Metadata) > 0) && out.Harness != OpenCode {
		return out, invalid("title", "title and metadata label an OpenCode session")
	}
	if len(out.Title) > 200 || hasControl(out.Title) {
		return out, invalid("title", "must be one line of at most 200 bytes")
	}
	if len(out.Metadata) > maxMetadata {
		return out, invalid("metadata", fmt.Sprintf("takes at most %d entries", maxMetadata))
	}
	for key, value := range out.Metadata {
		if !metadataPattern.MatchString(key) || len(value) > 512 || hasControl(value) {
			return out, invalid("metadata", "keys are identifiers and values are one line of at most 512 bytes")
		}
	}
	if len(out.AddDirs) > 0 && out.Harness != Claude {
		return out, invalid("addDirs", "only Claude takes extra directories")
	}
	if len(out.AddDirs) > maxAddDirs {
		return out, invalid("addDirs", fmt.Sprintf("takes at most %d directories", maxAddDirs))
	}
	for _, dir := range out.AddDirs {
		if err := validatePath("addDirs", dir); err != nil {
			return out, err
		}
	}
	project := ProjectRequest{Ephemeral: true}
	if out.Project != nil {
		project = *out.Project
	}
	project.ID = strings.TrimSpace(project.ID)
	project.Path = strings.TrimSpace(project.Path)
	project.Repo = strings.TrimSpace(project.Repo)
	project.Ref = strings.TrimSpace(project.Ref)
	if project.ID != "" && project.Path != "" {
		return out, invalid("project", "takes an id or a path, not both")
	}
	if project.ID != "" && (len(project.ID) > 512 || hasControl(project.ID)) {
		return out, invalid("project.id", "is not a valid project id")
	}
	if project.Path != "" {
		if err := validatePath("project.path", project.Path); err != nil {
			return out, err
		}
	}
	if project.Ephemeral {
		if project.Repo != "" && (project.ID != "" || project.Path != "") {
			return out, invalid("project", "an ephemeral project is cloned from repo or made from an existing project, not both")
		}
		if project.Repo != "" {
			if err := validateRepo(project.Repo); err != nil {
				return out, err
			}
		}
		if project.Ref != "" {
			if project.Repo == "" && project.ID == "" && project.Path == "" {
				return out, invalid("project.ref", "needs a repo or a project to check out from")
			}
			if err := validateRef(project.Ref); err != nil {
				return out, err
			}
		}
	} else {
		if project.ID == "" && project.Path == "" {
			return out, invalid("project", "needs an id or a path unless it is ephemeral")
		}
		if project.Repo != "" || project.Ref != "" || project.Keep {
			return out, invalid("project", "repo, ref, and keep apply only to an ephemeral project")
		}
	}
	out.Project = &project
	return out, nil
}

func validatePath(field, path string) error {
	if !filepath.IsAbs(path) || len(path) > 4096 || hasControl(path) {
		return invalid(field, "must be an absolute path")
	}
	return nil
}

func validateRef(ref string) error {
	if len(ref) > 255 || strings.HasPrefix(ref, "-") || strings.IndexFunc(ref, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
		return invalid("project.ref", "is not a valid git ref")
	}
	return nil
}

// validateRepo allows https, ssh, and user@host:path URLs. Anything else
// could name a local path or a git remote helper.
func validateRepo(repo string) error {
	bad := invalid("project.repo", "must be an https, ssh, or user@host:path git URL")
	if len(repo) > 2048 || strings.HasPrefix(repo, "-") || strings.IndexFunc(repo, func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) }) >= 0 {
		return bad
	}
	if strings.Contains(repo, "::") {
		return bad
	}
	if scheme, rest, ok := strings.Cut(repo, "://"); ok {
		switch strings.ToLower(scheme) {
		case "https", "ssh":
		default:
			return bad
		}
		host, path, _ := strings.Cut(rest, "/")
		if host == "" || strings.Trim(path, "/") == "" || strings.ContainsAny(repo, "?#") {
			return bad
		}
		// A run's repo is returned by GET /v1/runs and kept in runs.json, so
		// it must not hold a password or token.
		if parsed, err := url.Parse(repo); err != nil {
			return bad
		} else if _, hasPassword := parsed.User.Password(); hasPassword {
			return invalid("project.repo", "must not carry a password or token; use a git credential helper")
		}
		return nil
	}
	host, path, ok := strings.Cut(repo, ":")
	if !ok || host == "" || strings.Trim(path, "/") == "" || strings.ContainsAny(host, "/\\") {
		return bad
	}
	if at := strings.LastIndexByte(host, '@'); at >= 0 {
		host = host[at+1:]
	} else {
		switch strings.ToLower(host) {
		case "file", "ftp", "git", "http", "https", "ssh":
			return bad
		}
	}
	if host == "" {
		return bad
	}
	return nil
}
