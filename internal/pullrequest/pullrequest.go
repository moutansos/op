// Package pullrequest links a project checkout to its forge issues, comments,
// pull requests, CI runs, checks, diffs, and merges. GitHub repositories use the gh
// CLI, which is never run through a shell. Azure DevOps repositories are
// called over its REST API with a personal access token or the Azure CLI's
// credentials. Every other
// host is treated as Gitea and is called over its REST API with the token of
// the matching tea login.
package pullrequest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"github.com/moutansos/op/internal/domain"
)

// Forge identifies the kind of host behind a repository's remote.
type Forge string

const (
	ForgeGitHub      Forge = "github"
	ForgeGitea       Forge = "gitea"
	ForgeAzureDevOps Forge = "azure-devops"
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
	// Repo is owner/repository, or organization/project/repository on Azure
	// DevOps.
	Repo  string
	Forge Forge
}

// Ref names a pull request the way its forge does: !12 on Azure DevOps and
// #12 elsewhere.
func (w Workspace) Ref(number int) string {
	if w.Forge == ForgeAzureDevOps {
		return "!" + strconv.Itoa(number)
	}
	return "#" + strconv.Itoa(number)
}

// Checks summarizes CI results. Gitea only reports them once a pull
// request's checks are loaded.
type Checks struct {
	Passed  int
	Failed  int
	Pending int
}

func (c Checks) Total() int { return c.Passed + c.Failed + c.Pending }

type PullRequest struct {
	Number          int
	Title           string
	State           string
	Author          string
	URL             string
	Body            string
	HeadBranch      string
	BaseBranch      string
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
	// RequiredChecks reports that the forge marks the checks that must pass
	// before the pull request can be merged (Check.Required), so it is not
	// merged until they are loaded and passing.
	RequiredChecks bool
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
	Stdin     string
	// Env adds KEY=value variables to the inherited environment. Secrets go
	// here rather than in Args, which other users can read from ps.
	Env []string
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
	if command.Stdin != "" {
		cmd.Stdin = strings.NewReader(command.Stdin)
	}
	// A popup has no way to answer credential or confirmation prompts.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GH_PROMPT_DISABLED=1", "NO_COLOR=1")
	if os.Getenv("GIT_SSH_COMMAND") == "" {
		cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	}
	if command.Name == "git" {
		// Some failures are recognized by git's English messages.
		cmd.Env = append(cmd.Env, "LC_ALL=C")
	}
	cmd.Env = append(cmd.Env, command.Env...)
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

// HTTPDoer sends Gitea API requests.
type HTTPDoer interface {
	Do(*http.Request) (*http.Response, error)
}

// Dependencies replace the process, HTTP, and credential boundaries in tests.
type Dependencies struct {
	Runner   Runner
	LookPath func(string) (string, error)
	HTTP     HTTPDoer
	// GiteaLogin finds the API URL and token for a Gitea host.
	GiteaLogin func(host string) (GiteaLogin, error)
	// AzureLogin finds the API URL and credentials for an Azure DevOps
	// organization.
	AzureLogin func(ctx context.Context, organization string) (AzureLogin, error)
}

// Client handles issues and pull requests for a checkout.
type Client struct {
	directory  string
	runner     Runner
	lookPath   func(string) (string, error)
	http       HTTPDoer
	giteaLogin func(string) (GiteaLogin, error)
	azureLogin func(context.Context, string) (AzureLogin, error)
	now        func() time.Time
	// azureToken caches the Azure CLI token, which takes a second to get.
	azureMu    sync.Mutex
	azureToken azureToken
}

func New(directory string) *Client {
	return NewWithDependencies(directory, Dependencies{})
}

func NewWithRunner(directory string, runner Runner, lookPath func(string) (string, error)) *Client {
	if runner == nil {
		panic("pullrequest: nil runner")
	}
	return NewWithDependencies(directory, Dependencies{Runner: runner, LookPath: lookPath})
}

func NewWithDependencies(directory string, dependencies Dependencies) *Client {
	client := &Client{
		directory:  directory,
		runner:     dependencies.Runner,
		lookPath:   dependencies.LookPath,
		http:       dependencies.HTTP,
		giteaLogin: dependencies.GiteaLogin,
		azureLogin: dependencies.AzureLogin,
		now:        time.Now,
	}
	if client.runner == nil {
		client.runner = execRunner{}
	}
	if client.lookPath == nil {
		client.lookPath = exec.LookPath
	}
	if client.http == nil {
		client.http = &http.Client{Timeout: time.Minute, CheckRedirect: sameOriginRedirect}
	}
	if client.giteaLogin == nil {
		client.giteaLogin = LoadTeaLogin
	}
	if client.azureLogin == nil {
		client.azureLogin = client.loadAzureLogin
	}
	return client
}

// forge is one host's implementation of the pull request operations.
type forge interface {
	ciForge
	list(context.Context, Workspace) ([]PullRequest, error)
	// merge returns false when the host accepted the merge without
	// completing it, for example into a merge queue.
	// An *unconfirmedMerge error means the merge request succeeded but its
	// outcome could not be read back.
	merge(context.Context, Workspace, MergeRequest) (bool, error)
	checks(context.Context, Workspace, PullRequest) ([]Check, error)
	diff(context.Context, Workspace, PullRequest) ([]byte, error)
	job(context.Context, Workspace, Check) (Job, error)
}

// branchDeletingForge deletes a pull request's branch itself as part of the
// merge, so op confirms the deletion instead of pushing it.
type branchDeletingForge interface {
	branchDeleted(ctx context.Context, workspace Workspace, branch string) (bool, error)
}

func (c *Client) forge(ctx context.Context, workspace Workspace) (forge, error) {
	if workspace.Forge == ForgeAzureDevOps {
		organization, _, _ := splitAzureRepo(workspace)
		login, err := c.azureLogin(ctx, organization)
		if err != nil {
			return nil, err
		}
		return azureForge{client: c, login: login}, nil
	}
	return c.issueForge(workspace)
}

func (c *Client) issueForge(workspace Workspace) (issueForge, error) {
	switch workspace.Forge {
	case ForgeGitHub:
		if _, err := c.lookPath("gh"); err != nil {
			return nil, domain.ResourceError(domain.ErrorCodeDependency, "pullrequest.forge", "gh", "gh executable was not found in PATH", err)
		}
		return githubForge{client: c}, nil
	case ForgeAzureDevOps:
		return nil, domain.NewError(domain.ErrorCodeInvalidArgument, "issues", "Azure DevOps work items are project-level; repository issues are unavailable", nil)
	}
	login, err := c.giteaLogin(workspace.Host)
	if err != nil {
		return nil, err
	}
	return giteaForge{client: c, login: login}, nil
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
			message := "not inside a git repository"
			if c.directory != "" {
				message += ": " + c.directory
			}
			return Workspace{}, domain.ResourceError(domain.ErrorCodeNotFound, op, c.directory, message, err)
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

// List returns up to 100 open pull requests in the forge's default order.
func (c *Client) List(ctx context.Context, workspace Workspace) ([]PullRequest, error) {
	forge, err := c.forge(ctx, workspace)
	if err != nil {
		return nil, err
	}
	return forge.list(ctx, workspace)
}

// Checks lists the CI checks of a pull request's head commit, failures first.
func (c *Client) Checks(ctx context.Context, workspace Workspace, pull PullRequest) ([]Check, error) {
	forge, err := c.forge(ctx, workspace)
	if err != nil {
		return nil, err
	}
	checks, err := forge.checks(ctx, workspace, pull)
	if err != nil {
		return nil, err
	}
	sortChecks(checks)
	return checks, nil
}

// Diff returns a pull request's changes split into files.
func (c *Client) Diff(ctx context.Context, workspace Workspace, pull PullRequest) ([]DiffFile, error) {
	forge, err := c.forge(ctx, workspace)
	if err != nil {
		return nil, err
	}
	raw, err := forge.diff(ctx, workspace, pull)
	if err != nil {
		return nil, err
	}
	return ParseDiff(raw), nil
}

// Job reads a CI job's steps and log. A log that cannot be read yet, for
// example while the job runs, is reported in Job.LogError.
func (c *Client) Job(ctx context.Context, workspace Workspace, check Check) (Job, error) {
	if !check.HasJob {
		return Job{}, domain.FieldError(domain.ErrorCodeInvalidArgument, "pullrequest.job", "check", "check is not a CI job with a readable log")
	}
	forge, err := c.forge(ctx, workspace)
	if err != nil {
		return Job{}, err
	}
	return forge.job(ctx, workspace, check)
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
	forge, err := c.forge(ctx, workspace)
	if err != nil {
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

	ref := workspace.Ref(request.Number)
	merged, err := forge.merge(ctx, workspace, request)
	var unconfirmed *unconfirmedMerge
	if errors.As(err, &unconfirmed) {
		return MergeResult{
			Steps:    []string{fmt.Sprintf("The forge accepted the merge of %s, but its result could not be read back: %s", ref, firstLine(unconfirmed.err))},
			Warnings: []string{"Left the branches and checkout unchanged. Refresh to see whether it merged."},
		}, nil
	}
	if err != nil {
		return MergeResult{}, err
	}
	var result MergeResult
	if !merged {
		result.Steps = append(result.Steps, fmt.Sprintf("The forge accepted %s but has not merged it yet; it may be queued or waiting for checks.", ref))
		result.Warnings = append(result.Warnings, "Left the branches and checkout unchanged until the merge completes.")
		return result, nil
	}
	verb := "Merged"
	if request.Method == MergeMethodSquash {
		verb = "Squash-merged"
	}
	result.Steps = append(result.Steps, fmt.Sprintf("%s %s into %s.", verb, ref, base))

	if keepBranches {
		result.Warnings = append(result.Warnings, fmt.Sprintf("Kept branch %s because it is in a fork.", head))
	}
	deleter, forgeDeletes := forge.(branchDeletingForge)
	if deleteBranches && forgeDeletes {
		switch deleted, err := deleter.branchDeleted(ctx, workspace, head); {
		case err != nil:
			result.Warnings = append(result.Warnings, fmt.Sprintf("Could not confirm that the forge deleted remote branch %s: %s", head, firstLine(err)))
		case deleted:
			result.Steps = append(result.Steps, fmt.Sprintf("Deleted remote branch %s.", head))
		default:
			result.Warnings = append(result.Warnings, fmt.Sprintf("The forge kept remote branch %s; it may be locked or protected.", head))
		}
	} else if deleteBranches {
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
				if _, err := c.runEnv(ctx, gitEnv(forge), dir, "git", "pull", "--ff-only"); err != nil {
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

func (c *Client) run(ctx context.Context, directory, name string, args ...string) ([]byte, error) {
	return c.runner.Run(ctx, Command{Directory: directory, Name: name, Args: args})
}

func (c *Client) runEnv(ctx context.Context, env []string, directory, name string, args ...string) ([]byte, error) {
	return c.runner.Run(ctx, Command{Directory: directory, Name: name, Args: args, Env: env})
}

// gitAuthForge supplies environment variables that let git reach the forge
// with the same credentials as its API, for hosts where git may have none.
type gitAuthForge interface {
	gitEnv() []string
}

func gitEnv(forge forge) []string {
	if auth, ok := forge.(gitAuthForge); ok {
		return auth.gitEnv()
	}
	return nil
}

// DetectForge maps a remote host to the CLI that manages it.
func DetectForge(host string) Forge {
	host = strings.ToLower(host)
	if host == "github.com" || strings.HasSuffix(host, ".github.com") || strings.HasSuffix(host, ".ghe.com") {
		return ForgeGitHub
	}
	if host == "dev.azure.com" || host == "ssh.dev.azure.com" || strings.HasSuffix(host, ".visualstudio.com") {
		return ForgeAzureDevOps
	}
	return ForgeGitea
}

// ParseRemoteURL extracts the host and owner/repository path from HTTPS, SSH,
// and SCP-style git remote URLs. Azure DevOps paths become
// organization/project/repository.
func ParseRemoteURL(raw string) (host, repo string, ok bool) {
	host, repo, ok = parseRemoteURL(raw)
	if !ok || DetectForge(host) != ForgeAzureDevOps {
		return host, repo, ok
	}
	if repo, ok = azureRepoPath(host, repo); !ok {
		return "", "", false
	}
	return host, repo, true
}

// azureRepoPath reads the remote forms Azure DevOps hands out:
//
//	dev.azure.com/{org}/{project}/_git/{repo}
//	{org}.visualstudio.com[/DefaultCollection]/{project}/_git/{repo}
//	ssh.dev.azure.com:v3/{org}/{project}/{repo}
//	vs-ssh.visualstudio.com:v3/{org}/{project}/{repo}
//
// A repository named like its project may leave the project out before _git.
func azureRepoPath(host, path string) (string, bool) {
	segments := strings.Split(path, "/")
	for index, segment := range segments {
		// HTTPS paths arrive decoded; SCP-style SSH paths keep their %20s.
		if unescaped, err := url.PathUnescape(segment); err == nil {
			segment = unescaped
		}
		if segment == "" {
			return "", false
		}
		segments[index] = segment
	}
	if segments[0] == "v3" {
		if len(segments) != 4 {
			return "", false
		}
		return strings.Join(segments[1:], "/"), true
	}
	var organization string
	if host == "dev.azure.com" {
		organization, segments = segments[0], segments[1:]
	} else {
		organization, _, _ = strings.Cut(host, ".")
		if len(segments) > 0 && strings.EqualFold(segments[0], "DefaultCollection") {
			segments = segments[1:]
		}
	}
	gitIndex := slices.Index(segments, "_git")
	if gitIndex < 0 || gitIndex > 1 || gitIndex == len(segments)-1 {
		return "", false
	}
	// _git/_optimized/{repo} and _git/_full/{repo} are clone variants.
	repo := segments[len(segments)-1]
	if len(segments)-gitIndex > 3 || (len(segments)-gitIndex == 3 && !strings.HasPrefix(segments[gitIndex+1], "_")) {
		return "", false
	}
	project := repo
	if gitIndex == 1 {
		project = segments[0]
	}
	return organization + "/" + project + "/" + repo, true
}

func parseRemoteURL(raw string) (host, repo string, ok bool) {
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

// clean removes control characters from forge text so a pull request cannot
// send escape sequences to the terminal.
// Bidirectional overrides and isolates can make a line read differently
// from how it is stored, so they are removed with the control characters.
func clean(value string) string {
	value = strings.ReplaceAll(value, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		if (r >= '\u202A' && r <= '\u202E') || (r >= '\u2066' && r <= '\u2069') {
			return -1
		}
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, value)
}

// cleanLine is clean for single-line fields such as titles and names, where
// a newline or tab would break the row it is drawn in.
func cleanLine(value string) string {
	return strings.Join(strings.Fields(clean(value)), " ")
}

// unconfirmedMerge wraps the failure to read a pull request back after the
// forge accepted its merge.
type unconfirmedMerge struct{ err error }

func (e *unconfirmedMerge) Error() string { return "merge not confirmed: " + e.err.Error() }
func (e *unconfirmedMerge) Unwrap() error { return e.err }

// sameOriginRedirect keeps the Gitea token on the host it was issued for.
// Go drops Authorization on cross-host redirects but keeps it for
// subdomains and for an https-to-http downgrade.
func sameOriginRedirect(request *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	original := via[0].URL
	if request.URL.Scheme != original.Scheme || !strings.EqualFold(request.URL.Host, original.Host) {
		return fmt.Errorf("refusing to follow a redirect from %s to %s", original.Host, request.URL.Host)
	}
	return nil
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
