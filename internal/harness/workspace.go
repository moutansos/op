package harness

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

// gitProtocols limits clones and fetches to https and ssh, so a repository
// cannot reach for a local path or a remote helper.
var gitProtocols = []string{"-c", "protocol.allow=never", "-c", "protocol.https.allow=always", "-c", "protocol.ssh.allow=always"}

// workspaces lays out each run's state directory, <root>/<id>. An ephemeral
// run works in <root>/<id>/work, and the launcher lives beside it.
type workspaces struct {
	root   string
	runner Runner
	git    string
	path   string
}

// defaultRunRoot sits in the temp directory, so anything a stop misses is
// cleared by the OS instead of piling up.
func defaultRunRoot() string {
	name := "op-runs"
	if uid := os.Getuid(); uid >= 0 {
		name = "op-" + strconv.Itoa(uid) + "-runs"
	}
	return filepath.Join(os.TempDir(), name)
}

// ensureRoot refuses a root that is a symlink or belongs to someone else,
// since a shared temp directory lets another user plant one.
//
// A root op did not create is never changed: a configured runs.directory
// that others can read is refused rather than chmodded behind the user's
// back.
func (w workspaces) ensureRoot() error {
	created := true
	if err := os.Mkdir(w.root, 0o700); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("create the run directory root: %w", err)
		}
		created = false
	}
	info, err := os.Lstat(w.root)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() || !ownedByMe(info) {
		return fmt.Errorf("%s is not a directory owned by this user", w.root)
	}
	if created {
		return os.Chmod(w.root, 0o700)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("%s can be read by other users; make it mode 700 to hold runs", w.root)
	}
	return nil
}

func (w workspaces) state(id string) string { return filepath.Join(w.root, id) }
func (w workspaces) work(id string) string  { return filepath.Join(w.root, id, "work") }

func (w workspaces) gitCommand(ctx context.Context, dir string, args ...string) (string, error) {
	env := []string{"GIT_TERMINAL_PROMPT=0", "PATH=" + w.path}
	if os.Getenv("GIT_SSH_COMMAND") == "" {
		env = append(env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	}
	result, err := w.runner.Run(ctx, Command{Path: w.git, Args: args, Dir: dir, Env: env})
	return strings.TrimSpace(result.Stdout), err
}

// prepare makes the run's state directory and, for an ephemeral run, its
// working directory, and returns where the agent works.
func (w workspaces) prepare(ctx context.Context, id string, project Project) (string, error) {
	if err := w.ensureRoot(); err != nil {
		return "", err
	}
	state := w.state(id)
	if err := os.MkdirAll(state, 0o700); err != nil {
		return "", fmt.Errorf("create the run's state directory: %w", err)
	}
	if project.Kind == ProjectExisting {
		info, err := os.Stat(project.Path)
		if err != nil || !info.IsDir() {
			return "", fmt.Errorf("project directory %s does not exist", project.Path)
		}
		return project.Path, nil
	}
	dir := w.work(id)
	fail := func(format string, args ...any) (string, error) {
		_ = os.RemoveAll(state)
		return "", fmt.Errorf(format, args...)
	}
	switch {
	case project.Repo != "":
		if w.git == "" {
			return fail("git is not installed")
		}
		clone := append(append([]string{}, gitProtocols...), "clone", "--quiet", "--", project.Repo, dir)
		if _, err := w.gitCommand(ctx, state, clone...); err != nil {
			return fail("git clone failed: %v", err)
		}
		if project.Ref != "" {
			commit := "FETCH_HEAD"
			fetch := append(append([]string{}, gitProtocols...), "fetch", "--quiet", "origin", project.Ref)
			if _, err := w.gitCommand(ctx, dir, fetch...); err != nil {
				resolved, err := w.gitCommand(ctx, dir, "rev-parse", "--verify", "--quiet", project.Ref+"^{commit}")
				if err != nil {
					return fail("ref %s was not found", project.Ref)
				}
				commit = resolved
			}
			if _, err := w.gitCommand(ctx, dir, "checkout", "--quiet", "--detach", commit); err != nil {
				return fail("checkout of %s failed: %v", project.Ref, err)
			}
		}
	case project.Source != "":
		if w.git == "" {
			return fail("git is not installed")
		}
		ref := "HEAD"
		if project.Ref != "" {
			ref = project.Ref
		}
		commit, err := w.gitCommand(ctx, project.Source, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
		if err != nil || commit == "" {
			return fail("ref %s was not found in %s", ref, project.Source)
		}
		if _, err := w.gitCommand(ctx, project.Source, "worktree", "add", "--quiet", "--detach", dir, commit); err != nil {
			return fail("git worktree add failed: %v", err)
		}
	default:
		if err := os.Mkdir(dir, 0o700); err != nil {
			return fail("create the scratch directory: %v", err)
		}
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return fail("enter the run directory: %v", err)
	}
	return resolved, nil
}

// writeLauncher saves the script that starts a tmux-hosted harness.
func (w workspaces) writeLauncher(id, script string) (string, error) {
	path := filepath.Join(w.state(id), "launch.sh")
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		return "", fmt.Errorf("write the run's launcher: %w", err)
	}
	return path, nil
}

// cleanup removes what op made for a run. A kept ephemeral directory stays;
// so does an existing project, always.
func (w workspaces) cleanup(ctx context.Context, id string, project Project, removeWork bool) error {
	state := w.state(id)
	if project.Kind == ProjectEphemeral && removeWork {
		if project.Source != "" && w.git != "" {
			_, _ = w.gitCommand(ctx, project.Source, "worktree", "remove", "--force", w.work(id))
		}
		if err := os.RemoveAll(state); err != nil {
			return fmt.Errorf("remove the run directory: %w", err)
		}
		if project.Source != "" && w.git != "" {
			_, _ = w.gitCommand(ctx, project.Source, "worktree", "prune")
		}
		return nil
	}
	_ = os.Remove(filepath.Join(state, "launch.sh"))
	_ = os.Remove(state)
	return nil
}
