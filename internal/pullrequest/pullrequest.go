// Package pullrequest links a project checkout to its forge pull requests and
// merges them. GitHub repositories use the gh CLI; every other host is treated
// as Gitea and uses the tea CLI. Neither CLI is ever run through a shell.
package pullrequest

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/moutansos/op/internal/domain"
)

// Forge identifies the CLI used for a repository's remote.
type Forge string

const (
	ForgeGitHub Forge = "github"
	ForgeGitea  Forge = "gitea"
)

// MergeMethod is how a pull request is merged into its base branch.
type MergeMethod string

const (
	MergeMethodMerge  MergeMethod = "merge"
	MergeMethodSquash MergeMethod = "squash"
)

// Workspace is the checkout a pull request viewer was opened from.
type Workspace struct {
	Directory string
	Branch    string
	// UpstreamBranch is the branch on Remote that Branch tracks, if any.
	UpstreamBranch string
	Dirty          bool
	// Remote hosts the pull requests: gh's resolved base remote, the current
	// branch's remote, origin, or the only remote.
	Remote    string
	RemoteURL string
	Host      string
	Repo      string
	Forge     Forge
}

// Checks summarizes CI results. Gitea pull requests do not report them.
type Checks struct {
	Passed  int
	Failed  int
	Pending int
}

func (c Checks) Total() int { return c.Passed + c.Failed + c.Pending }

type PullRequest struct {
	Number     int
	Title      string
	State      string
	Author     string
	URL        string
	Body       string
	HeadBranch string
	BaseBranch string
	// HeadCommit and CrossRepository are reported by GitHub only.
	HeadCommit      string
	CrossRepository bool
	Draft           bool
	Mergeable       string
	ReviewDecision  string
	Checks          Checks
	Additions       int
	Deletions       int
	ChangedFiles    int
	UpdatedAt       time.Time
}

// Snapshot is the workspace and its open pull requests. Current indexes the
// pull request whose head is the checked-out branch, or is -1.
type Snapshot struct {
	Workspace    Workspace
	PullRequests []PullRequest
	Current      int
}

type MergeRequest struct {
	Number       int
	HeadBranch   string
	BaseBranch   string
	Method       MergeMethod
	DeleteBranch bool
	// HeadCommit pins the merge to the commit the user reviewed when known.
	HeadCommit string
	// CrossRepository heads live in a fork, so their branches are never deleted.
	CrossRepository bool
}

// MergeResult reports what happened after the forge accepted the merge.
// Local follow-up failures are warnings because the merge itself succeeded.
type MergeResult struct {
	Steps    []string
	Warnings []string
}

// Command is a shell-free process invocation.
type Command struct {
	Directory string
	Name      string
	Args      []string
}

// Runner runs a command and returns its standard output. A failure includes
// the command's standard error in the returned error.
type Runner interface {
	Run(context.Context, Command) ([]byte, error)
}

// CommandError carries a failed command's standard error.
type CommandError struct {
	Stderr string
	Err    error
}

func (e *CommandError) Error() string {
	if e.Stderr == "" {
		return e.Err.Error()
	}
	return e.Stderr
}

func (e *CommandError) Unwrap() error { return e.Err }

type execRunner struct{}

func (execRunner) Run(ctx context.Context, command Command) ([]byte, error) {
	cmd := exec.CommandContext(ctx, command.Name, command.Args...)
	cmd.Dir = command.Directory
	// A popup has no way to answer credential or confirmation prompts.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1", "NO_COLOR=1")
	if os.Getenv("GIT_SSH_COMMAND") == "" {
		cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	}
	if command.Name == "git" {
		// Some failures are recognized by git's English messages.
		cmd.Env = append(cmd.Env, "LC_ALL=C")
	}
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return stdout.Bytes(), &CommandError{Stderr: strings.TrimSpace(stderr.String()), Err: err}
	}
	return stdout.Bytes(), nil
}

// Client reads and merges the pull requests of the checkout containing Directory.
type Client struct {
	directory string
	runner    Runner
	lookPath  func(string) (string, error)
}

func New(directory string) *Client {
	return NewWithRunner(directory, execRunner{}, exec.LookPath)
}

func NewWithRunner(directory string, runner Runner, lookPath func(string) (string, error)) *Client {
	if runner == nil {
		panic("pullrequest: nil runner")
	}
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	return &Client{directory: directory, runner: runner, lookPath: lookPath}
}

// Load resolves the workspace and lists its open pull requests.
func (c *Client) Load(ctx context.Context) (Snapshot, error) {
	workspace, err := c.Workspace(ctx)
	if err != nil {
		return Snapshot{Current: -1}, err
	}
	pulls, err := c.List(ctx, workspace)
	if err != nil {
		return Snapshot{Workspace: workspace, Current: -1}, err
	}
	snapshot := Snapshot{Workspace: workspace, PullRequests: pulls, Current: -1}
	for index, pull := range pulls {
		if workspace.IsHead(pull) {
			snapshot.Current = index
			break
		}
	}
	return snapshot, nil
}

// IsHead reports whether the checked-out branch is the pull request's head.
// A fork's head can share a branch name with an unrelated local branch, so
// cross-repository pull requests never match.
func (w Workspace) IsHead(pull PullRequest) bool {
	if w.Branch == "" || pull.CrossRepository {
		return false
	}
	if w.UpstreamBranch != "" {
		return pull.HeadBranch == w.UpstreamBranch
	}
	return pull.HeadBranch == w.Branch
}

// Workspace resolves the checkout root, current branch, and forge remote.
func (c *Client) Workspace(ctx context.Context) (Workspace, error) {
	const op = "pullrequest.workspace"
	output, err := c.run(ctx, c.directory, "git", "rev-parse", "--show-toplevel")
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "not a git repository") {
			return Workspace{}, domain.ResourceError(domain.ErrorCodeNotFound, op, c.directory, "not inside a git repository", err)
		}
		return Workspace{}, commandError(ctx, op, c.directory, "find repository root", err)
	}
	workspace := Workspace{Directory: strings.TrimSpace(string(output))}

	status, err := c.status(ctx, workspace.Directory)
	if err != nil {
		return Workspace{}, commandError(ctx, op, workspace.Directory, "inspect repository state", err)
	}
	workspace.Branch, workspace.Dirty = status.branch, status.dirty
	if workspace.Remote, err = c.forgeRemote(ctx, workspace.Directory, workspace.Branch); err != nil {
		return Workspace{}, err
	}
	if branch, found := strings.CutPrefix(status.upstream, workspace.Remote+"/"); found {
		workspace.UpstreamBranch = branch
	}
	output, err = c.run(ctx, workspace.Directory, "git", "remote", "get-url", workspace.Remote)
	if err != nil {
		return Workspace{}, domain.ResourceError(domain.ErrorCodeNotFound, op, workspace.Remote, "repository has no usable remote", err)
	}
	workspace.RemoteURL = strings.TrimSpace(string(output))
	host, repo, ok := ParseRemoteURL(workspace.RemoteURL)
	if !ok {
		return Workspace{}, domain.ResourceError(domain.ErrorCodeInvalidArgument, op, workspace.RemoteURL, "remote URL does not name a forge repository", nil)
	}
	workspace.Host, workspace.Repo = host, repo
	workspace.Forge = DetectForge(host)
	if workspace.Forge == ForgeGitea && c.ghAuthenticated(ctx, workspace.Directory, host) {
		// GitHub Enterprise on its own domain.
		workspace.Forge = ForgeGitHub
	}
	return workspace, nil
}

func (c *Client) ghAuthenticated(ctx context.Context, directory, host string) bool {
	if _, err := c.lookPath("gh"); err != nil {
		return false
	}
	_, err := c.run(ctx, directory, "gh", "auth", "status", "--hostname", host)
	return err == nil
}

// forgeRemote picks the remote whose pull requests are shown. A branch remote
// may be a URL (gh pr checkout of a fork), which is not a remote name.
func (c *Client) forgeRemote(ctx context.Context, directory, branch string) (string, error) {
	output, err := c.run(ctx, directory, "git", "remote")
	if err != nil {
		return "", commandError(ctx, "pullrequest.workspace", directory, "list remotes", err)
	}
	remotes := strings.Fields(string(output))
	if len(remotes) == 0 {
		return "", domain.ResourceError(domain.ErrorCodeNotFound, "pullrequest.workspace", directory, "repository has no remotes", nil)
	}
	if output, err := c.run(ctx, directory, "git", "config", "--get-regexp", `^remote\..*\.gh-resolved$`); err == nil {
		for _, line := range strings.Split(string(output), "\n") {
			key, value, _ := strings.Cut(strings.TrimSpace(line), " ")
			name := strings.TrimSuffix(strings.TrimPrefix(key, "remote."), ".gh-resolved")
			if value == "base" && slices.Contains(remotes, name) {
				return name, nil
			}
		}
	}
	if branch != "" {
		if output, err := c.run(ctx, directory, "git", "config", "--get", "branch."+branch+".remote"); err == nil {
			if name := strings.TrimSpace(string(output)); slices.Contains(remotes, name) {
				return name, nil
			}
		}
	}
	if slices.Contains(remotes, "origin") {
		return "origin", nil
	}
	return remotes[0], nil
}

type checkoutStatus struct {
	branch   string
	upstream string
	dirty    bool
}

func (c *Client) status(ctx context.Context, directory string) (checkoutStatus, error) {
	output, err := c.run(ctx, directory, "git", "--no-optional-locks", "status", "--porcelain=v2", "--branch")
	if err != nil {
		return checkoutStatus{}, err
	}
	return parseStatus(output), nil
}

// List returns up to 100 open pull requests, most recently created first.
func (c *Client) List(ctx context.Context, workspace Workspace) ([]PullRequest, error) {
	const op = "pullrequest.list"
	if err := c.requireCLI(workspace.Forge); err != nil {
		return nil, err
	}
	switch workspace.Forge {
	case ForgeGitHub:
		output, err := c.run(ctx, workspace.Directory, "gh", "pr", "list", "--repo", ghRepo(workspace), "--state", "open", "--limit", "100", "--json", githubFields)
		if err != nil {
			return nil, commandError(ctx, op, workspace.Repo, "list pull requests", err)
		}
		return parseGitHub(output)
	default:
		output, err := c.run(ctx, workspace.Directory, "tea", "pulls", "list", "--remote", workspace.Remote, "--state", "open", "--limit", "100", "--output", "json", "--fields", giteaFields)
		if err != nil {
			return nil, commandError(ctx, op, workspace.Repo, "list pull requests", err)
		}
		return parseGitea(output)
	}
}

// Merge merges a pull request, optionally deletes its branch, and then moves a
// clean checkout from the merged branch back to the base branch and pulls it.
func (c *Client) Merge(ctx context.Context, workspace Workspace, request MergeRequest) (MergeResult, error) {
	const op = "pullrequest.merge"
	if request.Number <= 0 {
		return MergeResult{}, domain.FieldError(domain.ErrorCodeInvalidArgument, op, "number", "must be a pull request number")
	}
	if request.Method != MergeMethodMerge && request.Method != MergeMethodSquash {
		return MergeResult{}, domain.FieldError(domain.ErrorCodeInvalidArgument, op, "method", "must be merge or squash")
	}
	if request.HeadBranch == "" || request.BaseBranch == "" {
		return MergeResult{}, domain.FieldError(domain.ErrorCodeInvalidArgument, op, "branch", "head and base branches are required")
	}
	if err := c.requireCLI(workspace.Forge); err != nil {
		return MergeResult{}, err
	}
	dir, remote := workspace.Directory, workspace.Remote
	head, base := request.HeadBranch, request.BaseBranch
	keepBranches := request.DeleteBranch && request.CrossRepository
	deleteBranches := request.DeleteBranch && !request.CrossRepository

	// The viewer may have been open for a while, so read the checkout again.
	// Decide before merging whether the local branch is safe to delete: once
	// the remote branch is gone there is nothing left to compare it with.
	before, err := c.status(ctx, dir)
	if err != nil {
		return MergeResult{}, commandError(ctx, op, dir, "inspect repository state", err)
	}
	localBranch := head
	if before.upstream == remote+"/"+head {
		localBranch = before.branch
	}
	_, localErr := c.run(ctx, dir, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+localBranch)
	localExists := localErr == nil
	localPushed := deleteBranches && localExists && c.pushed(ctx, dir, remote, localBranch, head, request.HeadCommit)

	number := strconv.Itoa(request.Number)
	switch workspace.Forge {
	case ForgeGitHub:
		args := []string{"pr", "merge", number, "--repo", ghRepo(workspace), "--" + string(request.Method)}
		if request.HeadCommit != "" {
			args = append(args, "--match-head-commit", request.HeadCommit)
		}
		_, err = c.run(ctx, dir, "gh", args...)
	default:
		_, err = c.run(ctx, dir, "tea", "pulls", "merge", "--remote", remote, "--style", string(request.Method), number)
	}
	if err != nil {
		return MergeResult{}, commandError(ctx, op, "#"+number, "merge pull request", err)
	}

	var result MergeResult
	if workspace.Forge == ForgeGitHub {
		// A merge queue or required checks accept the request without merging.
		output, err := c.run(ctx, dir, "gh", "pr", "view", number, "--repo", ghRepo(workspace), "--json", "state", "--jq", ".state")
		if state := strings.TrimSpace(string(output)); err != nil || state != "MERGED" {
			result.Steps = append(result.Steps, fmt.Sprintf("GitHub accepted #%d but has not merged it yet; it may be queued or waiting for checks.", request.Number))
			result.Warnings = append(result.Warnings, "Left the branches and checkout unchanged until the merge completes.")
			return result, nil
		}
	}
	verb := "Merged"
	if request.Method == MergeMethodSquash {
		verb = "Squash-merged"
	}
	result.Steps = append(result.Steps, fmt.Sprintf("%s #%d into %s.", verb, request.Number, base))

	if keepBranches {
		result.Warnings = append(result.Warnings, fmt.Sprintf("Kept branch %s because it is in a fork.", head))
	}
	if deleteBranches {
		if _, err := c.run(ctx, dir, "git", "push", remote, "--delete", "refs/heads/"+head); err == nil {
			result.Steps = append(result.Steps, fmt.Sprintf("Deleted remote branch %s.", head))
		} else if strings.Contains(err.Error(), "remote ref does not exist") {
			result.Steps = append(result.Steps, fmt.Sprintf("Remote branch %s was already deleted.", head))
		} else {
			result.Warnings = append(result.Warnings, fmt.Sprintf("Could not delete remote branch %s: %s", head, firstLine(err)))
		}
	}

	after, err := c.status(ctx, dir)
	if err != nil {
		result.Warnings = append(result.Warnings, fmt.Sprintf("Could not inspect the checkout: %s", firstLine(err)))
		return result, nil
	}
	onHead := !request.CrossRepository && after.branch != "" && (after.branch == head || after.upstream == remote+"/"+head)
	onBase := after.branch == base
	switched := false
	if onHead || onBase {
		if after.dirty {
			result.Warnings = append(result.Warnings, fmt.Sprintf("Stayed on %s because the worktree has uncommitted changes.", after.branch))
		} else {
			if onHead {
				if err := c.switchTo(ctx, dir, remote, base); err != nil {
					result.Warnings = append(result.Warnings, fmt.Sprintf("Could not switch to %s: %s", base, firstLine(err)))
				} else {
					switched = true
					result.Steps = append(result.Steps, fmt.Sprintf("Switched to %s.", base))
				}
			}
			if onBase || switched {
				if _, err := c.run(ctx, dir, "git", "pull", "--ff-only"); err != nil {
					result.Warnings = append(result.Warnings, fmt.Sprintf("Could not pull %s: %s", base, firstLine(err)))
				} else {
					result.Steps = append(result.Steps, fmt.Sprintf("Pulled %s.", base))
				}
			}
		}
	}

	if deleteBranches && localExists {
		switch {
		case after.branch == localBranch && !switched:
			result.Warnings = append(result.Warnings, fmt.Sprintf("Kept local branch %s because it is still checked out.", localBranch))
		case !localPushed:
			result.Warnings = append(result.Warnings, fmt.Sprintf("Kept local branch %s because it has commits that are not in the pull request.", localBranch))
		default:
			// -D is required after a squash merge, which never makes the
			// branch an ancestor of base. The pushed check above keeps it safe.
			if _, err := c.run(ctx, dir, "git", "branch", "-D", localBranch); err != nil {
				result.Warnings = append(result.Warnings, fmt.Sprintf("Could not delete local branch %s: %s", localBranch, firstLine(err)))
			} else {
				result.Steps = append(result.Steps, fmt.Sprintf("Deleted local branch %s.", localBranch))
			}
		}
	}
	return result, nil
}

// pushed reports whether every commit on the local branch is in the pull
// request: an ancestor of the reviewed head commit when the forge reports it,
// otherwise of the remote-tracking branch. A missing object counts as unsafe.
func (c *Client) pushed(ctx context.Context, dir, remote, localBranch, head, headCommit string) bool {
	target := "refs/remotes/" + remote + "/" + head
	if headCommit != "" {
		target = headCommit
	}
	_, err := c.run(ctx, dir, "git", "merge-base", "--is-ancestor", "refs/heads/"+localBranch, target)
	return err == nil
}

// switchTo checks out base, creating it from remote when it only exists there.
// git's automatic tracking refuses when several remotes have the branch.
func (c *Client) switchTo(ctx context.Context, dir, remote, base string) error {
	_, err := c.run(ctx, dir, "git", "switch", base)
	if err == nil {
		return nil
	}
	if _, refErr := c.run(ctx, dir, "git", "show-ref", "--verify", "--quiet", "refs/heads/"+base); refErr == nil {
		return err
	}
	if _, trackErr := c.run(ctx, dir, "git", "switch", "-c", base, "--track", remote+"/"+base); trackErr != nil {
		return err
	}
	return nil
}

func (c *Client) requireCLI(forge Forge) error {
	name := "tea"
	if forge == ForgeGitHub {
		name = "gh"
	}
	if _, err := c.lookPath(name); err != nil {
		return domain.ResourceError(domain.ErrorCodeDependency, "pullrequest.cli", name, name+" executable was not found in PATH", err)
	}
	return nil
}

func (c *Client) run(ctx context.Context, directory, name string, args ...string) ([]byte, error) {
	return c.runner.Run(ctx, Command{Directory: directory, Name: name, Args: args})
}

// DetectForge maps a remote host to the CLI that manages it.
func DetectForge(host string) Forge {
	host = strings.ToLower(host)
	if host == "github.com" || strings.HasSuffix(host, ".github.com") || strings.HasSuffix(host, ".ghe.com") {
		return ForgeGitHub
	}
	return ForgeGitea
}

// ParseRemoteURL extracts the host and owner/repository path from HTTPS, SSH,
// and SCP-style git remote URLs.
func ParseRemoteURL(raw string) (host, repo string, ok bool) {
	raw = strings.TrimSpace(raw)
	var path string
	if strings.Contains(raw, "://") {
		parsed, err := url.Parse(raw)
		if err != nil || parsed.Hostname() == "" {
			return "", "", false
		}
		host, path = parsed.Hostname(), parsed.Path
	} else {
		colon := strings.Index(raw, ":")
		if colon <= 0 {
			return "", "", false
		}
		at := strings.LastIndex(raw[:colon], "@")
		host, path = raw[at+1:colon], raw[colon+1:]
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	if host == "" || strings.Count(path, "/") < 1 {
		return "", "", false
	}
	return strings.ToLower(host), path, true
}

func ghRepo(workspace Workspace) string {
	return workspace.Host + "/" + workspace.Repo
}

func parseStatus(output []byte) checkoutStatus {
	var status checkoutStatus
	for _, line := range strings.Split(string(output), "\n") {
		switch {
		case line == "":
		case strings.HasPrefix(line, "# branch.head "):
			if head := strings.TrimPrefix(line, "# branch.head "); head != "(detached)" {
				status.branch = head
			}
		case strings.HasPrefix(line, "# branch.upstream "):
			status.upstream = strings.TrimPrefix(line, "# branch.upstream ")
		case strings.HasPrefix(line, "# "):
		default:
			status.dirty = true
		}
	}
	return status
}

const githubFields = "number,title,state,author,url,body,headRefName,headRefOid,isCrossRepository,baseRefName,isDraft,mergeable,reviewDecision,statusCheckRollup,additions,deletions,changedFiles,updatedAt"

type githubPull struct {
	Number int    `json:"number"`
	Title  string `json:"title"`
	State  string `json:"state"`
	Author struct {
		Login string `json:"login"`
	} `json:"author"`
	URL               string        `json:"url"`
	Body              string        `json:"body"`
	HeadRefName       string        `json:"headRefName"`
	HeadRefOid        string        `json:"headRefOid"`
	IsCrossRepository bool          `json:"isCrossRepository"`
	BaseRefName       string        `json:"baseRefName"`
	IsDraft           bool          `json:"isDraft"`
	Mergeable         string        `json:"mergeable"`
	ReviewDecision    string        `json:"reviewDecision"`
	StatusCheckRollup []githubCheck `json:"statusCheckRollup"`
	Additions         int           `json:"additions"`
	Deletions         int           `json:"deletions"`
	ChangedFiles      int           `json:"changedFiles"`
	UpdatedAt         time.Time     `json:"updatedAt"`
}

// githubCheck is either a CheckRun (status and conclusion) or a commit
// StatusContext (state).
type githubCheck struct {
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	State      string `json:"state"`
}

func parseGitHub(output []byte) ([]PullRequest, error) {
	var raw []githubPull
	if err := json.Unmarshal(output, &raw); err != nil {
		return nil, domain.NewError(domain.ErrorCodeInternal, "pullrequest.list", "decode gh output", err)
	}
	pulls := make([]PullRequest, 0, len(raw))
	for _, item := range raw {
		pulls = append(pulls, PullRequest{
			Number:          item.Number,
			Title:           clean(item.Title),
			State:           strings.ToLower(item.State),
			Author:          clean(item.Author.Login),
			URL:             clean(item.URL),
			Body:            clean(item.Body),
			HeadBranch:      clean(item.HeadRefName),
			BaseBranch:      clean(item.BaseRefName),
			HeadCommit:      item.HeadRefOid,
			CrossRepository: item.IsCrossRepository,
			Draft:           item.IsDraft,
			Mergeable:       githubMergeable(item.Mergeable),
			ReviewDecision:  strings.ToLower(strings.ReplaceAll(item.ReviewDecision, "_", " ")),
			Checks:          summarizeChecks(item.StatusCheckRollup),
			Additions:       item.Additions,
			Deletions:       item.Deletions,
			ChangedFiles:    item.ChangedFiles,
			UpdatedAt:       item.UpdatedAt,
		})
	}
	return pulls, nil
}

func githubMergeable(value string) string {
	switch value {
	case "MERGEABLE":
		return "mergeable"
	case "CONFLICTING":
		return "conflicts"
	default:
		return "unknown"
	}
}

func summarizeChecks(checks []githubCheck) Checks {
	var summary Checks
	for _, check := range checks {
		outcome := check.Conclusion
		if check.State != "" {
			outcome = check.State
		} else if check.Status != "COMPLETED" {
			outcome = "PENDING"
		}
		switch outcome {
		case "SUCCESS", "NEUTRAL", "SKIPPED":
			summary.Passed++
		case "PENDING", "EXPECTED", "QUEUED", "IN_PROGRESS", "WAITING", "REQUESTED", "":
			summary.Pending++
		default:
			summary.Failed++
		}
	}
	return summary
}

const giteaFields = "index,state,author,url,title,body,mergeable,base,head,updated"

type giteaPull struct {
	Index     json.Number `json:"index"`
	State     string      `json:"state"`
	Author    string      `json:"author"`
	URL       string      `json:"url"`
	Title     string      `json:"title"`
	Body      string      `json:"body"`
	Mergeable string      `json:"mergeable"`
	Base      string      `json:"base"`
	Head      string      `json:"head"`
	Updated   string      `json:"updated"`
}

func parseGitea(output []byte) ([]PullRequest, error) {
	output = bytes.TrimSpace(output)
	if len(output) == 0 {
		return nil, nil
	}
	var raw []giteaPull
	if err := json.Unmarshal(output, &raw); err != nil {
		return nil, domain.NewError(domain.ErrorCodeInternal, "pullrequest.list", "decode tea output", err)
	}
	pulls := make([]PullRequest, 0, len(raw))
	for _, item := range raw {
		number, err := strconv.Atoi(item.Index.String())
		if err != nil {
			return nil, domain.NewError(domain.ErrorCodeInternal, "pullrequest.list", "decode tea pull request index", err)
		}
		mergeable := "unknown"
		switch item.Mergeable {
		case "true":
			mergeable = "mergeable"
		case "false":
			mergeable = "not mergeable"
		}
		updated, _ := time.Parse(time.RFC3339, item.Updated)
		pulls = append(pulls, PullRequest{
			Number:     number,
			Title:      clean(item.Title),
			State:      strings.ToLower(item.State),
			Author:     clean(item.Author),
			URL:        clean(item.URL),
			Body:       clean(item.Body),
			HeadBranch: clean(item.Head),
			BaseBranch: clean(item.Base),
			Mergeable:  mergeable,
			UpdatedAt:  updated,
		})
	}
	return pulls, nil
}

// clean removes control characters from forge text so a pull request cannot
// send escape sequences to the terminal.
func clean(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, value)
}

func commandError(ctx context.Context, op, resource, action string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return domain.ResourceError(domain.CodeOf(ctxErr), op, resource, action, ctxErr)
	}
	code := domain.ErrorCodeInternal
	if errors.Is(err, exec.ErrNotFound) {
		code = domain.ErrorCodeDependency
	}
	if detail := firstLine(err); detail != "" {
		action += ": " + detail
	}
	return domain.ResourceError(code, op, resource, action, err)
}

func firstLine(err error) string {
	message := strings.TrimSpace(err.Error())
	if line, _, found := strings.Cut(message, "\n"); found {
		return strings.TrimSpace(line)
	}
	return message
}
