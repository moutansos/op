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

// commandStart matches where a shell command can begin, with the variables
// and wrappers in front of it, so a command that is only searched for or
// quoted does not count. A pipe needs a space after it because quoted search
// patterns use it between alternatives.
const (
	commandStart = `(?m)(?:^|&&|\|\||\|\s|;|\$\(|\{\s|\b(?:then|do|else|if|while)\s)\s*` +
		`(?:(?:\w+=(?:\$\([^)]*\)|\S*)|!|env|command|time|timeout\s+\S+)\s+)*`
	ghPullRequest  = `gh\s+(?:(?:-R|--repo)[\s=]\S+\s+)?pr`
	teaPullRequest = `tea\s+(?:pulls?|pr)`
)

var (
	pullRequestURLPattern     = regexp.MustCompile("https?://[^\\s\"'`<>()\\[\\]\\\\|]+/(?:pull|pulls|pullrequest)/[0-9]+")
	createPullRequestPattern  = regexp.MustCompile(commandStart + `(?:` + ghPullRequest + `\s+(?:create|new)|` + teaPullRequest + `\s+(?:create|c))\b(\s+(?:--help|-h)\b)?`)
	pullRequestCommandPattern = regexp.MustCompile(commandStart + `(?:git\s+(?:-C\s+\S+\s+)?push|` + ghPullRequest + `|` + teaPullRequest + `)\b`)
	// createPullRequestCallPattern matches a script calling a forge tool.
	createPullRequestCallPattern = regexp.MustCompile(createPullRequestTool + `(?:["']\])?\(`)
	// pullRequestFieldPattern matches the field of a forge's pull request
	// that links to it, unlike links in its description.
	pullRequestFieldPattern = regexp.MustCompile(`"html_url\\*"\s*:\s*\\*"(` + pullRequestURLPattern.String() + `)\\*"`)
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
// when the whole session was read: an unread page could hold one it created.
func (r *runner) openCodePullRequests(ctx context.Context, session openCodeSession) tui.SessionPullRequests {
	if !session.focused {
		return tui.SessionPullRequests{}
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
			messageCreated, messageMentioned := message.pullRequests()
			created = append(created, messageCreated...)
			mentioned = append(mentioned, messageMentioned...)
		}
		if len(page.Data) == 0 || page.Cursor.Next == "" {
			return tui.SessionPullRequests{Created: created, Mentioned: mentioned}
		}
		// The API rejects an order next to a cursor, which carries its own.
		query = url.Values{"limit": {openCodeMessagePageSize}, "cursor": {page.Cursor.Next}}
	}
	return tui.SessionPullRequests{Created: created}
}

// pullRequests returns the pull request URLs in a message, newest first.
func (m openCodeMessage) pullRequests() (created, mentioned []string) {
	for _, part := range slices.Backward(m.Content) {
		if part.Type != "tool" {
			mentioned = append(mentioned, onlyPullRequest(part.Text)...)
			continue
		}
		for _, output := range slices.Backward(part.State.Content) {
			outputCreated, outputMentioned := part.outputPullRequests(output.Text)
			created = append(created, outputCreated...)
			mentioned = append(mentioned, outputMentioned...)
		}
	}
	return created, append(mentioned, onlyPullRequest(m.Text)...)
}

// outputPullRequests returns the pull requests in a tool call's output. Only
// calls that work with pull requests count: files and searches can link any.
func (p openCodePart) outputPullRequests(output string) (created, mentioned []string) {
	var input struct {
		Command     string `json:"command"`
		CommandLine string `json:"CommandLine"`
		Code        string `json:"code"`
	}
	// Tools name and type their input freely; what does not fit is ignored.
	_ = json.Unmarshal(p.State.Input, &input)
	if strings.HasSuffix(p.Name, createPullRequestTool) || createPullRequestCallPattern.MatchString(input.Code) {
		return toolPullRequest(output), nil
	}
	// acp_run_command wraps what the command printed in JSON.
	var wrapped struct {
		Output string `json:"output"`
	}
	if json.Unmarshal([]byte(output), &wrapped) == nil && wrapped.Output != "" {
		output = wrapped.Output
	}
	reports := strings.Contains(input.Code, "pull_request")
	for _, command := range []string{input.Command, input.CommandLine} {
		reports = reports || pullRequestCommandPattern.MatchString(command)
		for _, match := range createPullRequestPattern.FindAllStringSubmatch(command, -1) {
			if match[1] != "" {
				continue
			}
			if created := printedPullRequests(output); len(created) > 0 {
				return created, nil
			}
		}
	}
	if reports {
		return nil, onlyPullRequest(output)
	}
	return nil, nil
}

// toolPullRequest returns the pull request a forge tool created.
func toolPullRequest(output string) []string {
	if fields := pullRequestFieldPattern.FindAllStringSubmatch(output, -1); len(fields) == 1 {
		return []string{fields[0][1]}
	}
	return onlyPullRequest(output)
}

// printedPullRequests returns the pull requests a CLI created. It prints the
// new URL on a line of its own, after a description that may link others, so
// the last such line of each repository counts.
func printedPullRequests(output string) []string {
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
