package notify

import (
	"net/url"
	"regexp"
	"strings"
)

var openCodeSessionID = regexp.MustCompile(`^ses[A-Za-z0-9_]{1,100}$`)

type cardLink struct {
	Label string
	URL   string
}

type muxplaneLinks struct {
	url     string
	machine string
}

// sessionCardLinks is the set of destinations on a Discord or Teams card.
// OpenCode 2 sessions can open the mobile app, muxplane's web terminal, and
// the OpenCode web UI. Other harnesses, including OpenCode 1, keep a single
// session link when one exists.
func sessionCardLinks(notification Notification, source Source, links muxplaneLinks) []cardLink {
	var out []cardLink
	opencode := source == SourceOpenCode || source == SourceOpenCode2
	// Muxplane records session ids for OpenCode 2 only. A v1 card cannot be
	// resolved to a pane, so it keeps the single web button.
	if source == SourceOpenCode2 && links.url != "" && links.machine != "" && openCodeSessionID.MatchString(notification.SessionID) {
		if app := muxplaneOpenURL(links.url, "app", links.machine, notification.SessionID); app != "" {
			out = append(out, cardLink{"Open in app", app})
		}
		if tmux := muxplaneOpenURL(links.url, "tmux", links.machine, notification.SessionID); tmux != "" {
			out = append(out, cardLink{"Open in tmux", tmux})
		}
	}
	if notification.DesktopURL != "" {
		label := "Open session"
		if opencode {
			if len(out) > 0 {
				label = "Open in OpenCode web"
			} else {
				label = "Open in OpenCode Desktop"
			}
		}
		out = append(out, cardLink{label, notification.DesktopURL})
	}
	return out
}

func cardLinkURL(links []cardLink, label string) string {
	for _, link := range links {
		if link.Label == label {
			return link.URL
		}
	}
	return ""
}

func discordLinkButtons(links []cardLink) []any {
	if len(links) == 0 {
		return nil
	}
	buttons := make([]any, 0, len(links))
	for _, link := range links {
		buttons = append(buttons, map[string]any{"type": 2, "style": 5, "label": link.Label, "url": link.URL})
	}
	return []any{map[string]any{"type": 1, "components": buttons}}
}

func teamsLinkActions(links []cardLink) []any {
	actions := make([]any, 0, len(links))
	for _, link := range links {
		actions = append(actions, map[string]any{"type": "Action.OpenUrl", "title": link.Label, "url": link.URL})
	}
	return actions
}

// muxplaneOpenURL builds a dashboard deep link. The origin's path is dropped:
// muxplane serves the dashboard at the root of that origin.
func muxplaneOpenURL(origin, kind, machine, session string) string {
	parsed, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || parsed.User != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return ""
	}
	parsed.Path = "/"
	parsed.Fragment = ""
	query := url.Values{}
	query.Set("open", kind)
	query.Set("machine", machine)
	query.Set("session", session)
	parsed.RawQuery = query.Encode()
	return parsed.String()
}
