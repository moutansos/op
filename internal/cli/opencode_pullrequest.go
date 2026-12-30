package cli

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/moutansos/op/internal/tui"
)

// A session's messages are read newest first. Pages are small because
// messages can hold images.
const (
	openCodeMessagePageSize = "50"
	openCodeMessagePages    = 20
)

// createPullRequestTool ends the names of the forge tools that open a pull
// request.
const createPullRequestTool = "create_pull_request"

// commandStart matches where a shell command can begin, so a command that is
// only searched for or quoted does not count.
const commandStart = `(?m)(?:^|&&|\|\||[;|({]|\b(?:then|do|else)\s)\s*(?:\w+=\S*\s+)*`

var (
	pullRequestURLPattern     = regexp.MustCompile("https?://[^\\s\"'`<>()\\[\\]\\\\|]+/(?:pull|pulls|pullrequest)/[0-9]+")
	createPullRequestPattern  = regexp.MustCompile(commandStart + `(?:gh\s+pr\s+(?:create|new)|tea\s+(?:pulls?|pr)\s+(?:create|c))\b(\s+(?:--help|-h)\b)?`)
	pullRequestCommandPattern = regexp.MustCompile(commandStart + `(?:git\s+(?:-C\s+\S+\s+)?push|gh\s+pr|tea\s+(?:pulls?|pr))\b`)
)

type openCodeText struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type openCodeMessage struct {
	Type string `json:"type"`
	// Text is the text of a user or synthetic message.
	Text string `json:"text"`
	// Content holds the parts of an assistant message.
	Content []openCodePart `json:"content"`
}

type openCodePart struct {
	openCodeText
	// Name and State are set on tool calls.
	Name  string `json:"name"`
	State struct {
		Input   json.RawMessage `json:"input"`
		Content []openCodeText  `json:"content"`
	} `json:"state"`
}

// openCodePullRequests finds the pull requests an OpenCode session worked on.
// Sessions in one repository usually share a checkout, so the checked-out
// branch cannot tell their pull requests apart. Mentions are only returned
// when the whole session was read without finding one it created: an unread
// page could hold the session's own.
func (r *runner) openCodePullRequests(ctx context.Context, session openCodeSession) tui.SessionPullRequests {
	if !session.focused {
		return tui.SessionPullRequests{}
	}
	ctx, cancel := context.WithTimeout(ctx, openCodeLookupTimeout)
	defer cancel()
	var mentioned []string
	query := url.Values{"limit": {openCodeMessagePageSize}, "order": {"desc"}}
	for range openCodeMessagePages {
		var page struct {
			Data   []openCodeMessage `json:"data"`
			Cursor struct {
				Next string `json:"next"`
			} `json:"cursor"`
		}
		if !r.openCodeAPI(ctx, session.binary, "/api/session/"+url.PathEscape(session.ID)+"/message?"+query.Encode(), &page) {
			return tui.SessionPullRequests{}
		}
		var created []string
		for _, message := range page.Data {
			messageCreated, messageMentioned := message.pullRequests()
			created = append(created, messageCreated...)
			mentioned = append(mentioned, messageMentioned...)
		}
		if len(created) > 0 {
			return tui.SessionPullRequests{Created: created}
		}
		if len(page.Data) == 0 || page.Cursor.Next == "" {
			return tui.SessionPullRequests{Mentioned: mentioned}
		}
		// The API rejects an order next to a cursor, which carries its own.
		query = url.Values{"limit": {openCodeMessagePageSize}, "cursor": {page.Cursor.Next}}
	}
	return tui.SessionPullRequests{}
}

// pullRequests returns the pull request URLs in a message, newest first.
func (m openCodeMessage) pullRequests() (created, mentioned []string) {
	for _, part := range slices.Backward(m.Content) {
		if part.Type != "tool" {
			mentioned = append(mentioned, onlyPullRequest(part.Text)...)
			continue
		}
		creates, reports := part.pullRequestCall()
		for _, output := range slices.Backward(part.State.Content) {
			switch {
			case creates:
				created = append(created, createdPullRequests(output.Text)...)
			case reports:
				mentioned = append(mentioned, onlyPullRequest(output.Text)...)
			}
		}
	}
	return created, append(mentioned, onlyPullRequest(m.Text)...)
}

// pullRequestCall reports whether a tool call opens a pull request, and
// whether its output is about the session's pull requests at all. Files and
// searches can link any pull request.
func (p openCodePart) pullRequestCall() (creates, reports bool) {
	var input struct {
		Command     string `json:"command"`
		CommandLine string `json:"CommandLine"`
		Code        string `json:"code"`
	}
	// Tools name and type their input freely; what does not fit is ignored.
	_ = json.Unmarshal(p.State.Input, &input)
	if strings.HasSuffix(p.Name, createPullRequestTool) || strings.Contains(input.Code, createPullRequestTool) {
		return true, true
	}
	for _, command := range []string{input.Command, input.CommandLine} {
		for _, match := range createPullRequestPattern.FindAllStringSubmatch(command, -1) {
			creates = creates || match[1] == ""
		}
		reports = reports || pullRequestCommandPattern.MatchString(command)
	}
	return creates, reports
}

// createdPullRequests returns the pull requests a creating call reports. The
// CLIs print the new URL on a line of its own, after a description that may
// link others, so the last such line of each repository counts.
func createdPullRequests(output string) []string {
	var created []string
	repositories := make(map[string]bool)
	for _, line := range slices.Backward(strings.Split(output, "\n")) {
		line = strings.TrimSpace(line)
		if line == "" || pullRequestURLPattern.FindString(line) != line {
			continue
		}
		if repository := tui.PullRequestRepository(line); !repositories[repository] {
			repositories[repository] = true
			created = append(created, line)
		}
	}
	if len(created) == 0 {
		return onlyPullRequest(output)
	}
	return created
}

// onlyPullRequest returns the pull request a text links to. A text that links
// several, such as a listing, does not say which one the session is about.
func onlyPullRequest(text string) []string {
	links := slices.DeleteFunc(pullRequestURLPattern.FindAllString(text, -1), func(link string) bool {
		return strings.Contains(link, "://api.") || strings.Contains(link, "/api/")
	})
	slices.Sort(links)
	if links = slices.Compact(links); len(links) != 1 {
		return nil
	}
	return links
}
