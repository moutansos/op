package cli

import (
	"context"
	"encoding/json"
	"net/url"
	"regexp"
	"slices"
)

// A session's messages are read newest first, in pages of the largest size
// the OpenCode API accepts.
const (
	openCodeMessagePageSize = "200"
	openCodeMessagePages    = 5
)

var (
	pullRequestURLPattern = regexp.MustCompile("https?://[^\\s\"'`<>()\\[\\]\\\\|]+/(?:pull|pulls|pullrequest)/[0-9]+")
	// createPullRequestPattern matches the commands and forge tools that open
	// a pull request.
	createPullRequestPattern = regexp.MustCompile(`\b(?:gh\s+pr\s+(?:create|new)|tea\s+(?:pulls?|pr)\s+(?:create|c)|az\s+repos\s+pr\s+create|create_pull_request)\b`)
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
	Content []struct {
		openCodeText
		State struct {
			Input   json.RawMessage `json:"input"`
			Content []openCodeText  `json:"content"`
		} `json:"state"`
	} `json:"content"`
}

// openCodePullRequests returns the URLs of the pull requests an OpenCode
// session worked on, best first: those it created, then those it mentions,
// each newest first. Sessions in one repository usually share a checkout, so
// the checked-out branch cannot tell their pull requests apart.
func (r *runner) openCodePullRequests(ctx context.Context, session openCodeSession) []string {
	if session.ID == "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, openCodeLookupTimeout)
	defer cancel()
	var created, mentioned []string
	query := url.Values{"limit": {openCodeMessagePageSize}, "order": {"desc"}}
	for range openCodeMessagePages {
		var page struct {
			Data   []openCodeMessage `json:"data"`
			Cursor struct {
				Next string `json:"next"`
			} `json:"cursor"`
		}
		if !r.openCodeAPI(ctx, session.binary, "/api/session/"+url.PathEscape(session.ID)+"/message?"+query.Encode(), &page) {
			break
		}
		for _, message := range page.Data {
			pageCreated, pageMentioned := message.pullRequests()
			created = append(created, pageCreated...)
			mentioned = append(mentioned, pageMentioned...)
		}
		if len(created) > 0 || len(page.Data) == 0 || page.Cursor.Next == "" {
			break
		}
		// The API rejects an order next to a cursor, which carries its own.
		query = url.Values{"limit": {openCodeMessagePageSize}, "cursor": {page.Cursor.Next}}
	}
	var links []string
	for _, link := range append(created, mentioned...) {
		if !slices.Contains(links, link) {
			links = append(links, link)
		}
	}
	return links
}

// pullRequests returns the pull request URLs in a message, newest first.
func (m openCodeMessage) pullRequests() (created, mentioned []string) {
	for _, part := range slices.Backward(m.Content) {
		if part.Type != "tool" {
			mentioned = append(mentioned, mentionedPullRequest(part.Text)...)
			continue
		}
		creates := createsPullRequest(part.State.Input)
		for _, output := range slices.Backward(part.State.Content) {
			links := pullRequestURLPattern.FindAllString(output.Text, -1)
			if creates && len(links) > 0 {
				// The new pull request's URL is printed last, after a
				// description that may link others.
				created = append(created, links[len(links)-1])
				continue
			}
			mentioned = append(mentioned, mentionedPullRequest(output.Text)...)
		}
	}
	return created, append(mentioned, mentionedPullRequest(m.Text)...)
}

// mentionedPullRequest returns the pull request a text links to. A text that
// links several, such as a listing, does not say which one the session is
// about.
func mentionedPullRequest(text string) []string {
	links := pullRequestURLPattern.FindAllString(text, -1)
	slices.Sort(links)
	if links = slices.Compact(links); len(links) != 1 {
		return nil
	}
	return links
}

// createsPullRequest reports whether a tool call's shell command or script
// opens a pull request.
func createsPullRequest(input json.RawMessage) bool {
	var call struct {
		Command string `json:"command"`
		Code    string `json:"code"`
	}
	if json.Unmarshal(input, &call) != nil {
		return false
	}
	return createPullRequestPattern.MatchString(call.Command) || createPullRequestPattern.MatchString(call.Code)
}
