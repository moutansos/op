package notify

import (
	"encoding/base64"
	"fmt"
	"os"
	"strings"
	"time"
)

type Type string

const (
	TypeIdle       Type = "idle"
	TypeQuestion   Type = "question"
	TypePermission Type = "permission"
	TypeQuota      Type = "quota"
)

type Source string

const (
	SourceOpenCode   Source = "opencode"
	SourceOpenCode2  Source = "opencode2"
	SourceClaudeCode Source = "claude-code"
	SourceGrokCode   Source = "grok-code"
	SourceCodex      Source = "codex"
	SourceCopilotCLI Source = "copilot-cli"
	SourceMuxplane   Source = "muxplane"
)

// QuotaState is a pooled quota class that is about to run out or already has.
type QuotaState string

const (
	QuotaLow QuotaState = "low"
	QuotaOut QuotaState = "out"
)

// QuotaClass is one provider quota class after subscriptions have been pooled.
// Remaining is the percent left on the fullest subscription in that class.
type QuotaClass struct {
	Provider  string     `json:"provider"`
	Class     string     `json:"class"`
	State     QuotaState `json:"state"`
	Remaining float64    `json:"remaining"`
	Accounts  int        `json:"accounts"`
	ResetsAt  time.Time  `json:"resetsAt,omitempty"`
}

type Choice struct {
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type Notification struct {
	Type             Type         `json:"type"`
	Source           Source       `json:"source,omitempty"`
	SessionID        string       `json:"sessionId"`
	SessionTitle     string       `json:"sessionTitle"`
	ProjectID        string       `json:"projectId"`
	ProjectDirectory string       `json:"projectDirectory"`
	DesktopURL       string       `json:"desktopUrl"`
	Timestamp        time.Time    `json:"timestamp"`
	Hostname         string       `json:"hostname,omitempty"`
	Hops             int          `json:"hops,omitempty"`
	Question         string       `json:"question,omitempty"`
	PermissionTitle  string       `json:"permissionTitle,omitempty"`
	PermissionType   string       `json:"permissionType,omitempty"`
	Choices          []Choice     `json:"choices,omitempty"`
	Quotas           []QuotaClass `json:"quotas,omitempty"`
}

func (s Source) Label() string {
	switch s {
	case SourceClaudeCode:
		return "Claude Code"
	case SourceGrokCode:
		return "Grok"
	case SourceCodex:
		return "Codex"
	case SourceCopilotCLI:
		return "Copilot CLI"
	case SourceOpenCode2:
		return "OpenCode 2"
	case SourceMuxplane:
		return "Muxplane"
	default:
		return "OpenCode"
	}
}

func providerName(id string) string {
	switch strings.ToLower(strings.TrimSpace(id)) {
	case "claude":
		return "Claude"
	case "codex":
		return "Codex"
	case "xai":
		return "xAI"
	case "copilot":
		return "Copilot"
	default:
		if id == "" {
			return "Quota"
		}
		return id
	}
}

// Status is the single-class text used in Discord, Teams, and the dedupe summary.
func (q QuotaClass) Status() string {
	status := "About to run out"
	if q.State == QuotaOut {
		status = "Has run out"
	}
	subs := fmt.Sprintf("%d subscriptions", q.Accounts)
	if q.Accounts == 1 {
		subs = "1 subscription"
	}
	line := fmt.Sprintf("%s · %.0f%% left · %s", status, q.Remaining, subs)
	if !q.ResetsAt.IsZero() {
		line += " · resets " + q.ResetsAt.Local().Format("Mon 3:04 PM")
	}
	return line
}

func quotaTitle(quotas []QuotaClass) string {
	if len(quotas) == 1 {
		return providerName(quotas[0].Provider) + " · " + quotas[0].Class
	}
	return fmt.Sprintf("Quota · %d classes", len(quotas))
}

func quotaAnyOut(quotas []QuotaClass) bool {
	for _, quota := range quotas {
		if quota.State == QuotaOut {
			return true
		}
	}
	return false
}

func displayHostname(hostname string) string {
	raw := strings.TrimSpace(hostname)
	if raw == "" {
		raw, _ = os.Hostname()
	}
	if raw == "" {
		return "unknown"
	}
	if short, _, ok := strings.Cut(raw, "."); ok && short != "" {
		return short
	}
	return raw
}

func localHostname() string {
	return displayHostname("")
}

// projectName accepts both separators because Windows agents report directories like D:\repos\op.
func projectName(directory string) string {
	parts := strings.FieldsFunc(directory, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) == 0 {
		return ""
	}
	return parts[len(parts)-1]
}

func DesktopURL(baseURL, directory, sessionID string) string {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" || sessionID == "" {
		return ""
	}
	encoded := base64.RawURLEncoding.EncodeToString([]byte(directory))
	return baseURL + "/" + encoded + "/session/" + sessionID
}

// DesktopURLForServer builds an OpenCode 2 web-UI link. The UI keys sessions by
// the public server URL, not the project directory:
// {desktopBaseUrl}/server/{base64url(serverUrl)}/session/{sessionID}.
func DesktopURLForServer(desktopBaseURL, serverURL, sessionID string) string {
	desktopBaseURL = strings.TrimRight(strings.TrimSpace(desktopBaseURL), "/")
	if desktopBaseURL == "" || sessionID == "" {
		return ""
	}
	encoded := base64.RawURLEncoding.EncodeToString([]byte(normalizeServerURL(serverURL)))
	return desktopBaseURL + "/server/" + encoded + "/session/" + sessionID
}

// normalizeServerURL matches OpenCode's server-route helper: add http:// when
// the scheme is missing and strip trailing slashes.
func normalizeServerURL(input string) string {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return ""
	}
	if !strings.HasPrefix(trimmed, "http://") && !strings.HasPrefix(trimmed, "https://") {
		trimmed = "http://" + trimmed
	}
	return strings.TrimRight(trimmed, "/")
}

func normalizeDirectory(path string) string {
	return strings.TrimRight(path, "/")
}
