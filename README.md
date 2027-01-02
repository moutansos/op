# op

`op` is a project manager for Linux and WSL. The Linux binary discovers repositories, performs Git
operations, manages a tmux workspace, renders an in-process fuzzy project dashboard, reports host
and tmux-owned process statistics, optionally exposes an authenticated remote-control API, and can
notify you when coding-agent sessions go idle or need input.

The managed workspace defaults to a tmux session named `code`. Its first window, `op`, runs the
dashboard. Project windows contain an editor pane and a preferred-shell pane.

## Platform Scope

The full runtime is supported on Linux, including Linux distributions running under WSL. `op`, Git,
and tmux always run together in that Linux environment. The native Windows `op.exe` is a thin proxy:
every invocation from PowerShell, cmd, or Windows Terminal delegates to a Linux `op` in WSL. It does
not run the CLI, app, TUI, Git, or tmux implementation on Windows.

Using `op.exe` requires both binaries: install the Windows proxy on Windows `PATH` and install the
Linux binary in the selected WSL distribution (normally `~/.local/bin/op`, or set `op` in
`%APPDATA%\op\wsl.json` to its absolute Linux path). See [Windows-to-WSL delegation](docs/windows-wsl.md).

## Dependencies

Build dependencies:

- Go 1.24.2 or newer.

Linux/WSL runtime dependencies:

- `tmux` (tested with 3.4). `gotmux` v0.5.0 is retained only as a compile-checked compatibility/type
  pin; production execution uses the context-aware adapter-local tmux command layer.
- `git` for discovery state, pulls, clones, repository creation, and worktrees.
- The configured `preferredShell`, `zsh` by default.
- The command configured for the default project opener (`nvim .` by default), plus `nvim` for the
  in-project Neovim action.
- `code` only when `actions.guiEditors` is enabled.
- For the [issue viewer](#issue-viewer), [CI runs](#ci-runs), and [pull request viewer](#pull-request-viewer): `gh` logged in to GitHub, a `tea`
  login for each Gitea host (op reads tea's config for the token; the `tea` binary is not run), or
  for Azure DevOps either `az login` or a personal access token in `AZURE_DEVOPS_EXT_PAT`. Opening a
  pull request in the browser uses `BROWSER`, `wslview` or Windows under WSL, or `xdg-open`; copying
  its link uses `clip.exe` under WSL, `wl-copy`, `xclip`, `xsel`, or the tmux buffer.

Native Windows proxy dependency:

- Current WSL with `wsl.exe --cd` support, plus a Linux `op` installation in the selected
  distribution. The proxy uses the system directory returned by the Windows API, never
  `SystemRoot` or a `wsl.exe` found on Windows `PATH`.
- The native proxy supports Windows amd64 and arm64. Windows 386 builds are intentionally rejected
  at compile time because Sysnative handling is not implemented.

The external `fzf` executable is not required. Fuzzy filtering is built into the dashboard.

## Install And Build

Build from a checkout:

```sh
go mod download
go build -o op ./cmd/op
install -Dm755 op "$HOME/.local/bin/op"
```

The repository helper can build, test, and run the application from any working directory:

```sh
./build.sh --build --test
./build.sh --run -- projects --json
./build.sh --build-windows
./build.sh --integration
```

`--run` starts `op` in the directory you call it from, so commands such as `op pr` act on that
checkout. When you pass no `--config` and have no user config, it adds `--config` for the checkout's
`config.json`, which keeps the development fallback working. A `~/.local/bin/op` wrapper that execs
`build.sh --quiet --run -- "$@"` therefore behaves like an installed binary.

Artifacts are written to `.build_output/`. Run `./build.sh --help` for unit, race, integration,
Windows proxy, cleanup, and argument-forwarding options. `VERSION`, `COMMIT`, and `BUILD_DATE` may
override the metadata embedded in builds.

On Windows with Go installed, `./build.ps1 -Build` builds the Linux binary and the Windows proxy,
then installs the first into WSL and the second into `%LOCALAPPDATA%\Programs\op`; see [Windows-to-WSL delegation](docs/windows-wsl.md).

Alternatively, from the checkout, install into `GOBIN` (or `GOPATH/bin`):

```sh
go install ./cmd/op
```

Ensure the installation directory is in `PATH`. Confirm the binary and runtime tools:

```sh
op version
git --version
tmux -V
```

Create the repository root and canonical configuration before first use:

```sh
mkdir -p "$HOME/source/repos" "$HOME/.config/op"
cp config.example.json "$HOME/.config/op/config.json"
op projects
```

To invoke the same Linux workspace from Windows, also build or install `op.exe` on Windows `PATH`:

```powershell
$env:GOOS = 'windows'
$env:GOARCH = 'amd64'
go build -o op.exe ./cmd/op
# Put op.exe on the Windows PATH; keep the Linux op installed inside WSL.
op.exe version
```

The optional Windows settings file `%APPDATA%\op\wsl.json` selects a distribution and an absolute
Linux binary path; the `OP_WSL_DISTRO` and `OP_WSL_OP` environment variables override it:

```json
{
  "distro": "Ubuntu-22.04",
  "op": "/home/ben/.local/bin/op"
}
```

With neither set, the default distribution and its default user, `HOME`, config, and baseline
`PATH` are used. Resolution also checks `~/.local/bin/op`, `/usr/local/bin/op`, and `/usr/bin/op`
without loading shell profiles.

## CLI

Global options may appear before or after the subcommand:

- `--config PATH` loads one explicit configuration file.
- `--no-repo-update` prevents the normal fast-forward pull when a clean repository is opened.
- `--no-target` ignores the current tmux project tag/window name and uses normal default startup.

Commands:

| Command                                                                       | Behavior                                                                                                                                                                                    |
| ----------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `op`                                                                          | Outside a project window, fuzzy-select a project, then choose an action that runs in this terminal or an opener that opens it in the managed session. Inside a tagged or matching project window, open that project's action selector instead. The selector includes `choose-another-project`, which opens an action menu for another project. Bound to tmux `prefix` + `O` in the managed session; see [Menu Popup](#menu-popup). |
| `op dashboard`                                                                | Run the dashboard in the current terminal pane. Normally started by session reconciliation.                                                                                                 |
| `op agents`                                                                   | List agents by status and switch to one. Bound to tmux `prefix` + `A`. See [Agents](#agents).                                                                                                |
| `op pr [--directory DIR]`                                                     | View and merge the open pull requests of the checkout containing `DIR` (default: the working directory). Bound to tmux `prefix` + `R`. See [Pull Request Viewer](#pull-request-viewer).    |
| `op issues [--directory DIR]`                                                 | Browse, create, comment on, and close issues in the checkout containing `DIR` (default: the working directory). Bound to tmux `prefix` + `I`. See [Issue Viewer](#issue-viewer).          |
| `op ci [--directory DIR]`                                                     | Browse recent CI runs, read job logs, and start workflows or pipelines for the checkout containing `DIR` (default: the working directory). See [CI Runs](#ci-runs). |
| `op projects [--json \| --select [--popup]]`                                   | List discovered projects and custom entries, or use `--select` to open one interactively. `--popup` starts at the menu of the current project, for a [Rex](#rex) key binding. Bound to tmux `prefix` + `P`; see [Menu Popup](#menu-popup).                                  |
| `op open <id-or-exact-name> [--profile NAME] [--new-instance]`                | Open a project with the default or named configured opener. `--new-instance` does not apply to GUI openers.                                                                                |
| `op clone <url> [--directory NAME] [--open] [--profile NAME]`                 | Clone an HTTPS, SSH, or SCP-style Git URL. `--profile` requires `--open`.                                                                                                                   |
| `op new <name> [--open] [--profile NAME]`                                     | Initialize a repository under `repoDirectory`.                                                                                                                                              |
| `op worktree <project> <branch> [--directory NAME] [--open] [--profile NAME]` | Create a new branch and sibling worktree.                                                                                                                                                   |
| `op serve [--check]`                                                          | Start the authenticated HTTP API until interrupted. Hosts notification watching and hook ingest when `notifications` is enabled. `--check` validates the configuration without listening.  |
| `op restart [--timeout DURATION]`                                             | Restart every running `op serve` you own so it picks up a rebuilt binary or config changes. See [Restarting op serve](#restarting-op-serve).                                                |
| `op config`                                                                   | Open the loaded configuration file in the configured `editor` (`nvim` by default), then report whether the saved file loads. A file that does not load still opens, with `nvim`.            |
| `op service install\|uninstall\|start\|stop\|restart\|status\|logs`              | Manage `op serve` as a systemd user service. See [systemd User Service](#systemd-user-service).                                                                                             |
| `op notify install-claude\|install-grok\|install-codex\|install-copilot`        | Install hook plugins that forward Claude / Grok / Codex / Copilot events to `op serve`.                                                                                                     |
| `op rex install-keys [--target DIR] [--op PATH] [--force]`                    | Bind the project menu and pull requests to keys in Rex. See [Rex](#rex). |
| `op remote projects`                                                          | List projects from a remote server.                                                                                                                                                         |
| `op remote clone <url> [--directory NAME] [--open] [--profile NAME]`          | Queue a remote clone and print its job JSON.                                                                                                                                                |
| `op remote open <project-id> [--profile NAME] [--new-instance]`               | Open/select a remote project window.                                                                                                                                                        |
| `op remote job <job-id>`                                                      | Read an asynchronous job.                                                                                                                                                                   |
| `op version`                                                                  | Print version, commit, and build date.                                                                                                                                                      |

Use `op help`, `op remote --help`, or `op <command> --help` for concise command usage.

### Default Behavior

Anywhere other than a project window, plain `op` lists the project catalog in an in-process fuzzy
selector. This includes a plain terminal, another tmux session, and a non-project window inside the
managed session. Search matches project names, path names, full paths, and tags. Selecting a project
then opens one action menu with two groups:

- Actions that run in the current terminal and leave the managed session alone: `nvim`, `cd-here`,
  optional `vs-code`, `pull-requests`, `issues`, `ci`, and configured custom commands. These come first.
- Every configured project opener, [default](#project-openers) first, which opens the project in the managed
  session. A tmux opener attaches an outside shell, or switches an existing tmux client, directly to
  the project window; a GUI opener launches without changing tmux.

Each item is labeled with where it runs.

When plain `op` is run inside a project window, it first resolves the `@op-project-id` window tag,
then falls back to an exact project/window-name match. It opens an in-process fuzzy selector for
`nvim`, `cd-here`, optional `vs-code`, `pull-requests`, `issues`, `ci`, `choose-another-project`, and configured
custom actions. The menus are the same in tmux, Herdr, and Rex. Typing filters immediately;
`up`/`down` or `ctrl+p`/`ctrl+n` navigates, `enter` selects, and `esc`/`ctrl+c` cancels. The selector uses Bubble Tea/Bubbles, invokes no external `fzf`, and restores
the terminal before starting the selected action. `choose-another-project` opens the project catalog
and then an action menu for the chosen project; nothing runs until you pick from that menu. It has the
same two groups as outside a project window, terminal actions and then project openers, and does not
offer `choose-another-project` again.
`--no-target` bypasses both targeted project actions and random-shell project selection, returning to
the managed dashboard instead.

`issues`, `ci`, and `pull-requests` open the project's [issue viewer](#issue-viewer),
[CI runs](#ci-runs), and [pull request viewer](#pull-request-viewer) in the current terminal. These actions are omitted for
known non-repositories. For a folder whose state is unknown, the viewer reports if it is not inside
a repository.

### Menu Popup

Press `prefix` + `P` (`ctrl+b P` with tmux's default prefix) to open the same menus as plain `op` in a
popup: the project's action menu in a project window, or the project catalog and then the chosen
project's action menu on the dashboard or in an unmatched window. With a tmux opener, `op` focuses the
project window and closes the popup. Run `op projects --select` directly from a terminal to start at
the catalog, even in a project window.

Inside the managed session, press `prefix` + `O` (`ctrl+b O` with tmux's default prefix) to run
plain `op` in a popup over the focused pane, starting in that pane's directory. In a project window
it opens that project's action menu; anywhere else, including the dashboard window, it asks for a
project first. Actions such as `nvim` or `cd-here` run inside the popup, which closes when they exit;
openers switch the client to the project window. If `op` fails before it starts, the popup stays
open to show the error.

`op` installs the bindings automatically when it reconciles the managed session, for example when
the dashboard starts. `P` is available across the same tmux server and replaces the old pull request
shortcut. `O` checks the session name and does nothing in other sessions. Lowercase `p` and `o`
keep their tmux defaults (`previous-window` and `select-pane`).

Opening an existing project selects its healthy tagged window. `--new-instance` creates a suffixed
additional window. A normal local `open` fast-forward pulls a clean Git worktree before opening it
when its current branch has an upstream. Raw folders, unborn repositories, detached HEADs, branches
without upstreams, dirty worktrees, and custom entries open without pulling. Use `--no-repo-update`
to suppress the pull. The pull is opportunistic: if it fails, for example because the remote no
longer exists, the project still opens and the failure is reported as a warning on stderr, on the
dashboard status line, and in the API response's `warnings`.

## Dashboard

The dashboard contains Projects, System + Processes, Tmux, and Actions / Status sections. At least
44 columns by 14 rows are required. Wide terminals use two columns, medium terminals stack the
panels, and narrow or short terminals use tabs. When the dashboard hosts the local API,
notification and server logs stay off the screen: warnings and errors go to `dashboard.log`
in `$XDG_RUNTIME_DIR/op` (or `$XDG_CACHE_HOME/op/runtime` when the runtime directory is unset) so
watcher output cannot overwrite the panels.

Keys:

| Key                  | Action                                                                                   |
| -------------------- | ---------------------------------------------------------------------------------------- |
| `/`                  | Start fuzzy filtering in the project list. Window focus also re-enters filter mode.      |
| `up`/`down`, `j`/`k` | Navigate the focused list, tmux pane tree, or action chooser.                            |
| `enter`              | Open the selected project, submit a form, or switch to the focused tmux pane.            |
| `a`                  | Choose a configured project opener.                                                      |
| `w`                  | Create a worktree for the selected project.                                              |
| `n`                  | Create and open a repository.                                                            |
| `c`                  | Clone a repository and show its progress.                                                |
| `tab`, `shift+tab`   | Move between dashboard sections or form fields.                                          |
| `1`, `2`, `3`        | Focus Projects, System, or Tmux.                                                         |
| `r`                  | Refresh all snapshots immediately.                                                       |
| `esc`                | Leave filter mode or cancel an action chooser or form.                                   |
| `q`, `ctrl+c`        | Exit the dashboard to its tmux pane's shell. Plain `op` restarts it on the next invocation. |

Filtering uses project names, path names, full paths, and tags. It is fzf-style matching implemented
with Bubble Tea/Bubbles and does not invoke `fzf`. Click a pane in the Tmux tree, or focus the Tmux
section and press `enter` on the highlighted pane, to switch straight to that pane. The dashboard
requests terminal focus reporting so returning to its window restores the Projects section and filter
mode while preserving the current query. `op` enables tmux focus events when it reconciles the
managed session.

Dashboard search openers are separate from actions available when plain `op` targets an already-open
project. Dashboard `enter` and `a` choose how the project should open; the targeted selector keeps
`nvim`, `cd-here`, optional `vs-code`, `pull-requests`, `issues`, `ci`, `choose-another-project`, and custom
commands. All but `choose-another-project` act on the current project. `choose-another-project` opens the project catalog
and then that project's action menu, without offering another project switch.
Create, clone, and worktree forms open their result using the [default opener](#project-openers). The clone
screen stays visible until the repository is ready to open.

## Agents

`op agents`, or `prefix` + `A` (`ctrl+b A` with tmux's default prefix), opens a popup listing the
coding agents in the managed session. Projects start folded. A row names the window and either the
agent or how many agents it holds, with a status badge on the right. Anything waiting sorts above
work in progress, then idle, unknown, and exited panes. The popup uses the same badges and colors as
muxplane's agents list:

| Badge | Meaning |
| ----- | ------- |
| `● N waiting` | The project has N agents blocked on you. |
| `● input` | The agent is waiting for you to type or answer a question. |
| `△ permission` | The agent is blocked on a permission prompt. |
| `▲ approve` | The agent is blocked on a confirmation. |
| `◐ working` | The agent is producing output. |
| `◔ starting` | The agent was just observed. |
| `○ idle` | The agent has been quiet. |
| `? unknown` | The pane could not be classified. |
| `× exited` | The pane is dead. |

The gutter is vim-style relative numbers. `j`/`k` move and wrap, `3j` jumps three rows, `gg` and `G`
go to the top and bottom, and `12G` goes to row 12. `esc` cancels a count or a pending `g`. `space`
expands or collapses the project under the cursor. `enter` switches to that agent, or to the
highest-priority agent when the project is folded. `r` refreshes and `q` closes.

The popup follows the agent states the running dashboard publishes, so it opens with settled
statuses and keeps updating while it is open. Without a dashboard it samples agents itself; until
those samples settle, it keeps showing the last statuses the dashboard published, if any.

## CI Runs

Run `op ci` in a checkout or choose `ci` in a project's action menu to see up to 50 recent runs
across branches. GitHub Actions, Gitea Actions, and Azure Pipelines use the same remote and
credentials as the [pull request viewer](#pull-request-viewer). Azure results are filtered to the
checkout's repository. Starting runs requires Actions write access or Azure Build (read & execute).

Press `tab` or `←` to focus the workflow or pipeline sidebar. Use `↑`/`↓` or `j`/`k` and press
`enter` to load that workflow's runs. Select **All runs** to clear the filter. On narrow terminals,
the sidebar takes over the list while focused. Older Gitea versions without per-workflow history
filter the latest 50 repository runs.

Use `↑`/`↓` or `j`/`k` to select a run. Press `enter` to see its jobs, then `enter` for steps and
logs. Single jobs and Azure builds open directly. In a log, `e`/`E` jumps between errors and `n`/`p`
between steps. Press `r` to refresh the current view, `esc` to go back, or `q` to quit.

The jobs list of a running run and an open running job refresh on their own (the runs list does
not; press `r`). They are read every 2 seconds (6 on Azure DevOps, which sends every job log of a
build each time), waiting twice as long after each read that changes nothing, up to 15 seconds; a
growing log keeps the pace. After about ten minutes without a change, live reads pause until you
press `r`. A job that has not started yet shows that it is waiting, and its log appears as soon as
the forge serves it. A log scrolled to its end follows it as it grows. Gitea serves a running job's
log as it grows, GitHub serves a job's log only after the job finishes, and Azure DevOps serves
each job's log once that job finishes. A job that finishes before its log is served is read a few
more times. A queued run with no jobs yet opens its job once it appears, if it has only one, and
`esc` then shows the jobs list. A job that fails while you watch jumps to its first error, and `r`
keeps a log's scroll position unless it is at the end.

Press `n` to start the highlighted or filtered workflow, even if it has no runs. From **All runs**,
`n` opens the workflow picker. The form reads `workflow_dispatch.inputs` from the Actions workflow
or top-level `parameters` from the Azure pipeline YAML at the selected ref. The ref defaults to the
tracked branch, then the current branch. To change it, edit **Ref** and press `enter` to reload
the fields. Use `refs/tags/v1.2` for a tag.

Use `tab`/`shift+tab` or `↑`/`↓` to move between fields. Defaults are filled in and `*` marks
required fields. Press `enter` on a `▾` field to open its options, move to a value, then press
`enter` to select it or `esc` to keep the previous value. For Azure `stringList` parameters, toggle
items with `space` and press `enter` to apply. Other structured Azure inputs accept JSON.
Press `ctrl+s` to request the run or `esc` to cancel. The form keeps your entries on failure.

## Issue Viewer

Press `prefix` + `I` (`ctrl+b` then `Shift+i` with tmux's default prefix) to open the issue viewer
in a popup for the focused pane's checkout, with the same directory fallback as the
[pull request viewer](#pull-request-viewer). You can also choose `issues` in a project's action menu
or run `op issues` from a checkout to browse up to 100 open issues.

GitHub (including Enterprise) and Gitea use the same remote selection and credentials
as the [pull request viewer](#pull-request-viewer). Azure DevOps work items belong to a project
rather than a repository and are not available here.

Press `n` in the list to create an issue. Enter a title, then use `tab` to switch between the title
and optional multiline description. Press `ctrl+s` to create and open the issue, or `esc` to cancel.
If creation fails, the form keeps your draft.

Use `↑`/`↓` or `j`/`k` to select an issue and `enter` to read its description and comments.
The list shows vim-style relative line numbers: the selected row shows its position and other rows
show their distance from it. Type a count before a motion to jump, such as `5j` or `3k` to move that
many rows and `12G` to go to row 12. `esc` cancels a pending count. Counts also scroll an open issue.
Scroll with the same keys or use `g`/`G` for the top or bottom. Press `c` to write a comment,
`enter` for a new line, and `ctrl+s` to post. A failed post keeps your draft. `esc` cancels the
draft or returns to the list. Press `r` to refresh the list or the open issue's comments, or `q`
to quit.

While reading an issue, press `x` then `y` to close it, or `X` to write a closing comment.
Press `ctrl+s` to post the comment and close the issue, or `esc` to cancel. If the comment fails,
the issue stays open and the draft is preserved. If only the close fails, retry with `x` then `y`
to avoid posting the same comment twice.

## Pull Request Viewer

`op pr` links a workspace to its pull requests. It also appears as `pull-requests` in the plain `op`
action menu. Press `prefix` + `R` (`ctrl+b R` with tmux's default
prefix) to open it in a popup over the focused pane. The popup starts in that pane's directory, so the
window of a project or agent session shows that checkout's pull requests. op uses the pane's path
when that is a repository, then the working directory, then the project window's checkout. tmux
starts the popup in your home directory when it cannot enter the pane path, and an agent session can
be in a repository while the process working directory is not.

When the focused pane runs the OpenCode TUI, the popup uses the working directory of the session it
shows instead. A session moved to a worktree keeps its TUI in the directory where it started, so the
pane path would show the wrong branch's pull request and merge from the wrong checkout. op finds the
session from the `--session` flag the TUI was started with, or by matching the `OC | <title>` pane
title against the service's sessions in the pane's repository and its worktrees. It reaches the
service with `opencode api`. If no session matches, or its directory is not a repository, the pane
path is used as before. The `prefix` + `I` issues popup follows the same rules.

OpenCode tabs in one repository usually share a checkout, so the checked-out branch may belong to
another tab. While the pull requests load, the popup reads the focused tab's session and opens:

1. The newest open pull request the session created with `gh`, `tea`, or a `create_pull_request`
   tool. If it created some in this repository and none is open any more, the popup shows the list.
2. Otherwise one the conversation, `git push`, `gh pr`, or `tea pulls` links to, preferring the
   checked-out branch's. Text with several pull request links, such as a listing, is ignored.
3. Otherwise the checked-out branch's.

The checked-out branch also decides when the tab has no title yet, when several sessions in the
repository share its title, or when a session that created none cannot be read completely within
three seconds.

`op` installs the binding on the tmux server when it reconciles the managed session, next to the
`prefix` + `A` agents list.
If `op pr` fails before it starts, the popup stays open to show the error.

The viewer lists the repository's open pull requests with their check results, branches, author,
and age. When one is open for the checked-out branch (matched by the branch it tracks, if any, and
never a fork's same-named branch), it is marked `●` and opens straight away, unless the focused
OpenCode session has its own. A pull request has
three tabs:

- **Overview**: state and draft/fork badges, author, branches, size, a check summary that names the
  failing checks, review decision, mergeability, link, and the description with headings, lists,
  task boxes, quotes, code, and bold text styled.
- **Checks**: every check on the head commit, failures first, with workflow, duration, and
  description. Cancelled checks count as failed in summaries. `enter` opens an Actions job: its
  steps, then its log with timestamps and Actions markers removed, groups shown as `▸` headings,
  commands as `$`, and errors highlighted. A failed job opens at its first error; any other job
  opens at the end, and a running job's log follows its end as it grows. Checks that do not link to
  an Actions job on the repository's own host show a `↗` and their link instead. While any check is
  still running, checks refresh after 10 seconds, waiting twice as long after each refresh that
  changes nothing, up to two minutes. An open running job's log is live, the same way as in
  [CI runs](#ci-runs). It refreshes after 2 seconds (6 on Azure DevOps) and backs off to at most 15
  seconds, and a job that has not started yet shows its log as soon as it is available. A push to the pull request
  reloads its checks and diff.
- **Diff**: the changes with old and new line numbers, added and removed lines tinted, and the
  current file's header kept at the top. For multi-file changes, terminals 100 or more columns wide
  show a directory tree beside the diff. It highlights the current file as you scroll or jump between files.

The pull requests come from gh's resolved base remote (set by `gh repo set-default`), else the
current branch's remote, else `origin`, else the first remote. GitHub, GHE.com, and any host that
`gh auth status --hostname` accepts go through `gh`. Azure DevOps hosts are described
[below](#azure-devops). Every other host is treated as Gitea and called
over its REST API (`/api/v1`) with the token of the tea login whose URL or SSH host matches, read
from `$XDG_CONFIG_HOME/tea/config.yml`, `~/.config/tea/config.yml`, or `~/.tea/tea.yml`. When
several logins match, tea's default login wins. op does not refresh expired OAuth tokens; running any
`tea` command does. Every forge supports every tab and merge option. Gitea does not report review
decisions or check durations, and its list shows a pull request's check results once that pull
request has been opened. Status links that older Gitea versions wrote with a job's index instead of
its ID are resolved through the run's job list.

### Azure DevOps

Remotes on `dev.azure.com`, `ssh.dev.azure.com`, and `*.visualstudio.com` (HTTPS or SSH, with or
without `DefaultCollection`) go to the Azure DevOps REST API. op authenticates the way the
Azure DevOps CLI extension does: a personal access token in `AZURE_DEVOPS_EXT_PAT` (Code read &
write; Build read for logs), else an Entra ID token from `az account get-access-token`, which op
caches until shortly before it expires. Azure DevOps Server (on-premises) is not supported.

Pull requests are named `!12`, and the list shows active pull requests with their creator, the
review state from the votes (approved, approved with suggestions, waiting for author, rejected, or
review required), and the merge preview's status. The Checks tab lists what Azure DevOps lists
before a pull request can be completed, each marked **Required** or **Optional**:

- Every applicable branch policy: build validation, minimum reviewers, required reviewers, comment
  resolution, work item linking, and status policies. An expired build counts as failed.
- Pull request statuses that no status policy covers, newest per name.
- One check per required reviewer, which passes on an approval (with or without suggestions).
- The merge preview: no merge conflicts, still checking, conflicts, or a merge failure.

`enter` on a build shows its tasks as steps and its job logs, with `##[section]` steps as `▸`
headings. The Diff tab shows what Azure DevOps shows: the merge preview against the target branch.
Azure DevOps has no patch API, so op fetches `refs/pull/<id>/merge` (only when the commits are not
already local) and diffs it with git. The fetch goes to the repository's HTTPS URL with the same
credentials as the API, passed to git as an `http.extraHeader` through `GIT_CONFIG_*` environment
variables (git 2.31 or later). It works without a git credential helper or an HTTPS remote, and
the token never appears in process arguments. The `git pull` after completing a pull request gets
the same header. While a pull
request has conflicts it shows the source branch against its merge base instead.

Completing a pull request is gated. The viewer refuses `m`, `s`, `M`, and `S` until the required
checks are loaded for the commit on screen and every one of them has passed, and names what is in
the way. It checks again when you confirm. op then reads the pull request, its policies, and its
reviewers again, and refuses if anything is still in the way: a required check not passing, a draft,
new commits since you looked, or a merge type that the branch's "Limit merge types" policy does not
allow. Only then does it complete the pull request with `lastMergeSourceCommit` pinned to the commit
you reviewed and `bypassPolicy` off, so Azure DevOps enforces its policies too. `m` uses Merge (no
fast forward) and `s` uses Squash commit. With `M` or `S`, Azure DevOps deletes the source branch
as part of completing it, and op confirms the branch is gone. Linked work items are not transitioned.
Azure DevOps merges in the background: if the pull request is still completing after about ten
seconds, the checkout is left alone and a refresh shows the result.

| Key                                         | Action                                                                                 |
| ------------------------------------------- | -------------------------------------------------------------------------------------- |
| `up`/`down`, `j`/`k`                        | Move through a list, or scroll.                                                        |
| `enter`, `l`, `right`                       | Open the selected pull request, or the selected check's job.                           |
| `1`/`2`/`3`, `o`/`c`/`d`, `tab`/`shift+tab` | Switch between Overview, Checks, and Diff.                                             |
| `pgup`/`pgdown`, `ctrl+u`/`ctrl+d`, space   | Scroll half a page.                                                                    |
| `g`/`G`, `home`/`end`                       | Jump to the top or bottom.                                                             |
| `n`/`p`, `]`/`[`                            | Next or previous file in the diff, or step in a job log.                               |
| `e`/`E`                                     | Next or previous error in a job log.                                                   |
| `m`                                         | Merge with a merge commit.                                                             |
| `s`                                         | Squash-merge.                                                                          |
| `M`, `S`                                    | Merge or squash-merge, then delete the branch.                                         |
| `y`                                         | Confirm a merge. Any of `n`, `esc`, or `q` cancels it.                                 |
| `w`                                         | Open the pull request (the open one, or the one selected in the list) in the browser.  |
| `y`                                         | Copy the pull request's link, when no merge is waiting for confirmation.               |
| `r`                                         | Refresh the list and the open pull request, or the open job.                           |
| `esc`, `h`, `left`, `backspace`             | Go back: job to Checks, pull request to the list. `esc` on the list closes the viewer. |
| `q`, `ctrl+c`                               | Close the viewer.                                                                      |

Every merge asks for confirmation first, and drafts must be marked ready first. On Azure DevOps,
required checks must pass too (see [Azure DevOps](#azure-devops)). Merges are pinned
to the head commit that was shown. The checkout is read again when the merge runs, so changes
made in another pane since the viewer opened are respected. After the forge merges the pull request:

- If the forge accepted the merge without completing it (a merge queue or pending required checks),
  or its result cannot be read back, nothing else happens.
- Deleting the branch removes `refs/heads/<branch>` from the remote with `git push --delete`. A
  branch the forge has already deleted is not an error. Branches of pull requests from forks are
  never deleted.
- If the checkout was on the merged branch, it switches to the base branch (normally `main`, created
  from the remote when it is not local yet) and runs `git pull --ff-only`. If it was already on the
  base branch, it only pulls.
- The local branch is deleted only after the switch, and only when its tip is part of the pull
  request: an ancestor of the merged head commit. That is why `-D`, which a squash merge needs,
  does not drop unpushed commits.
- A worktree with uncommitted changes is left on its branch. Local steps that fail, for example
  because the base branch is checked out in another worktree, are shown as warnings; the merge itself
  has already succeeded.

Git and `gh` run with terminal prompts disabled and SSH in batch mode (unless
`GIT_SSH_COMMAND` is set), so a missing credential fails instead of hanging the popup.

## Configuration

The canonical file is JSON:

```json
{
  "repoDirectory": "~/source/repos",
  "preferredShell": "zsh",
  "editor": "nvim",
  "tmux": {
    "session": "code",
    "dashboardWindow": "op",
    "socket": "",
    "shellPaneRows": 20,
    "defaultProfile": "nvim"
  },
  "stats": {
    "refreshInterval": "2s",
    "tmuxRefreshInterval": "5s",
    "gitRefreshInterval": "60s"
  },
  "agents": {
    "enabled": true,
    "quietAfter": "1.2s",
    "idleAfter": "90s",
    "scanLines": 24,
    "definitions": []
  },
  "notifications": {
    "enabled": false,
    "debounce": "3s",
    "ignoreDirectories": [],
    "opencode2": {
      "enabled": false,
      "baseUrl": "",
      "desktopBaseUrl": "",
      "serverUrl": "",
      "password": "",
      "windowsHost": false
    },
    "ingest": {
      "enabled": false
    },
    "muxplane": {
      "url": "",
      "machine": ""
    },
    "providers": []
  },
  "server": {
    "enabled": false,
    "listen": "127.0.0.1:8787",
    "tokenFile": "~/.config/op/server-token",
    "tlsCertFile": "",
    "tlsKeyFile": ""
  },
  "actions": {
    "guiEditors": false
  },
  "runs": {
    "enabled": false,
    "maxActive": 8,
    "directory": ""
  },
  "projectOpeners": [
    {
      "id": "nvim",
      "name": "Neovim in tmux",
      "mode": "tmux",
      "command": "nvim ."
    },
    {
      "id": "vscode",
      "name": "VS Code",
      "mode": "gui",
      "command": "code {{path}}"
    }
  ],
  "customEntries": [
    {
      "name": "nvim-config",
      "paths": {
        "win": "$env:LOCALAPPDATA/nvim",
        "linux": "~/.config/nvim"
      }
    }
  ],
  "customCommands": [
    {
      "name": "Open opencode",
      "command": "cd {{oproot}} && opencode {{path}}",
      "runInPreferredShell": true
    }
  ]
}
```

See [`config.example.json`](config.example.json) for the maintained example.

### Search Order And Paths

Configuration search order is:

1. `--config PATH`, when provided. A missing explicit file is an error and does not fall through.
2. `<user-config-directory>/op/config.json`. On normal Linux systems this is
   `$XDG_CONFIG_HOME/op/config.json`, or `~/.config/op/config.json` when `XDG_CONFIG_HOME` is unset.
3. `config.json` in the current working directory, intended as a development fallback.

Relative configured paths resolve against the directory containing the loaded configuration file.
Paths support `~`, `$NAME`, `${NAME}`, and legacy PowerShell `$env:NAME` expansion. Missing
variables in active Linux paths are errors. The `paths.win` value is retained for migration, but
only `paths.linux` is used by the Linux/WSL runtime.

`repoDirectory` must exist before listing projects. Its immediate real directories become catalog
entries; directory symlinks are not followed. `customEntries` add explicitly named Linux paths
outside that root. A long-running process reuses its listing while `repoDirectory`'s modification
time is unchanged, which adding, removing, or renaming a repository changes, and re-reads it at
least once a minute; looking up a project that is not in the listing always re-reads it.

`editor` is the command `op config` uses to open the configuration file, `nvim` by default. Like
`preferredShell`, it may contain an executable plus arguments but not shell operators; the
configuration path is appended as the last argument. GUI editors need a flag that waits for the
file to close, such as `code --wait`, so `op config` can check the saved file.

`preferredShell` may contain an executable plus arguments but not shell operators.
On WSL, `pwsh.exe` and `powershell.exe` are launched through Windows interop and use
`-NoExit -Command` wrapping. The Linux dashboard cannot run inside a Windows `.exe`
shell, so that pane is wrapped with `sh` instead.
`actions.guiEditors` controls whether the `code .` action is offered. Set `server.enabled`
to true to host the authenticated API, state sampler, and muxplane connection inside the
dashboard process. Set `server.token` in `config.json`, or use `OP_API_TOKEN` (highest
precedence) or `server.tokenFile` (fallback). For independent hosting, invoke `op serve`
or install the systemd user unit; standalone serving does not depend on `server.enabled`.

Unknown JSON fields currently produce warnings and are ignored. Canonical fields take precedence
over legacy aliases.

### Agent Detection

The dashboard tmux tree reports whether an interactive agent in a pane is working or is blocked
waiting on you. `prefix` + `A` opens the same statuses as a selectable list; see [Agents](#agents).
`prefix` + `T` no longer opens a process tree.

This cannot be answered from process state. Agents such as opencode and Claude Code multiplex
terminal input and network sockets through a single event loop, so a process blocked on a keystroke
and a process blocked on an API response are identical from outside: sleeping, parked in `ep_poll`,
consuming no CPU. Detection therefore works from two observations:

- **Which process owns the terminal.** `op` reads `tpgid` from `/proc/<pane-pid>/stat`, the
  foreground process group of the pane's tty. Agents are frequently grandchildren of the pane's
  shell, so this is more accurate than walking the pane's child tree, and it costs the same two file
  reads no matter how large that tree is.
- **What the agent has painted.** Pane contents are hashed each sample. A working agent repaints
  continuously because it animates a spinner or streams tokens, so a screen that is byte-identical
  across samples is producing nothing. Quiescence alone cannot separate "waiting at a prompt" from
  "running a slow tool that prints nothing", so a quiet pane is only reported as blocked when a
  recognized prompt or confirmation pattern is visible. An agent's first settled
  screen is its new-session chrome and is reported idle even when a prompt is showing.

Panes are classified as `working`, `awaiting input`, `permission required`, `awaiting approval`,
`idle`, `starting`, or `unknown`. Blocked agents are counted in the Tmux panel title and named on
the status line, so they are visible in every layout. Permission and approval prompts also show the
question that is blocking. Clicking a waiting pane, or pressing `enter` while it is focused in the
Tmux section, selects that pane.

Only panes whose foreground process matches a known agent are captured, so the number of `tmux`
calls per refresh scales with the number of agents, not the number of panes.

`agents.enabled` turns the whole feature off, including pane capture. `agents.quietAfter` is how
long a pane must paint nothing before its screen is trusted as settled rather than as a gap between
frames. `agents.idleAfter` is how long an unrecognized quiet pane stays quiet before it is reported
idle instead of assumed to be mid-task. `agents.scanLines` bounds how many trailing non-empty lines
are pattern matched.

`agents.definitions` replaces the built-in profiles for `opencode`, `opencode2`, `claude`, `codex`,
`aider`, `gemini`, `antigravity`, and `grok`. Each definition takes a `name`, a `match` list of
command names compared against the pane's foreground process, and optional `busyPatterns`,
`promptPatterns`, `permissionPatterns`, and `approvalPatterns` regular expressions. Op combines
these with its generic patterns, so a definition only needs to carry what is specific to that agent.
The `opencode` profile matches `opencode`, `oc`, and `oca`; `opencode2` matches the `opencode2` command.

Antigravity CLI matches `agy`. Run it in a tmux pane to track its activity, workspace trust
prompt, tool permissions and confirmations on the dashboard and in `/v1/stats`.
If you copied `config.example.json`, remove the example `agents.definitions` list or set it to
`[]` to enable all built-in profiles.

```json
{
  "name": "opencode",
  "match": ["opencode", "oc"],
  "promptPatterns": ["(?i)ctrl\\+p\\s+commands"]
}
```

`busyPatterns` win over quiescence, because an agent still offering "esc to interrupt" is mid-task
by its own account. `approvalPatterns` win over everything, because a confirmation dialog blocks
whether or not it just finished rendering. OpenCode's question dialog is recognized the same way and
is reported as `awaiting input`.

Agent detection is Linux-only. Elsewhere the pane's tmux-reported command still names the agent, but
no foreground PID is resolved.

Under WSL, agents may also be Windows programs. A trailing `.exe` is ignored when matching names, so
`opencode.exe` run from a Linux shell matches `opencode`. An agent started from a Windows shell pane,
such as `opencode.exe` under `pwsh.exe`, is not in the terminal's foreground process group, which only
holds the shell's interop stub, so when the foreground process is not an agent the pane's Windows
processes (see Statistics) are searched for one, outermost first. Screen classification is the same
for Windows and Linux agents. Panes created before `op` forwarded `TMUX` and `TMUX_PANE` to Windows
programs (see [Windows-to-WSL delegation](docs/windows-wsl.md)) cannot report Windows agents started from a
Windows shell until the pane is restarted.

### Session Notifications

`op serve` can watch OpenCode's `/api/event` SSE stream and accept hook payloads from Claude Code,
Grok, Codex, and Copilot CLI, then push Discord, Microsoft Teams, generic webhook, or
parent-instance notifications when a session becomes idle, asks a question, or needs permission.
`POST /v1/notify` also accepts a `quota` notification from muxplane. Each `quotas` entry is one
provider quota class (`low` or `out`) after subscriptions have already been pooled. Discord, Teams,
and parent providers deliver that card. The generic webhook forwards it as event `quota` rather than
a session event, and it is not stored as agent activity.

This is independent of observational pane detection. SSE reports accurate idle/question/permission
transitions for OpenCode server-mode sessions, including those with no tmux pane. The dashboard
classifier is unchanged.

`notifications.enabled` turns the whole feature off. When enabled, set at least one of
`notifications.opencode2.enabled` and `notifications.ingest.enabled`. Idle notifications from
OpenCode are sent only on a busy-to-idle transition after `notifications.debounce` (3s by default),
and are cancelled if the session goes busy again. Subagent sessions are skipped. `ignoreDirectories`
suppresses any session whose project path is that directory or below it.

OpenCode 2 or newer is required; OpenCode 1 is not supported, and a leftover `notifications.opencode`
block is ignored with a warning. `notifications.opencode2.enabled` watches the OpenCode background
service; leave `baseUrl` and `password` empty to discover them from
`~/.local/state/opencode/service.json` (or `$XDG_STATE_HOME/opencode/service.json`). Set them
explicitly to pin a specific server. Auth is HTTP Basic with username `opencode`. When `op` runs
in WSL and the service runs on Windows, set `notifications.opencode2.windowsHost` to make requests
through Windows' `curl.exe`; see [Windows-to-WSL delegation](docs/windows-wsl.md#session-notifications).

Desktop links are `{desktopBaseUrl}/server/{base64url(serverUrl)}/session/{id}` because the shared
web UI can talk to more than one server. `notifications.opencode2.serverUrl` is that public URL as
the frontend knows it; when it is empty, the resolved `baseUrl` is used. After the idle debounce,
`op` also checks `/api/session/active` and skips the notification if the session is still running.

OpenCode prompts are correlated by request id and tool call id, so each one sends one card.
Identical notifications for the same session inside 15 seconds are dropped as well. Grok session
titles are read from `$GROK_HOME/sessions/<cwd>/<sessionId>/summary.json` (`generated_title`, then
`session_summary`) when a hook is forwarded. Discord cards title the embed `{project} · {session}`
and put the harness and machine in the webhook username.

An OpenCode card has one **Open in OpenCode Desktop** button when `desktopBaseUrl` is set.
`notifications.muxplane` adds **Open in app** and **Open in tmux** ahead of it, and the desktop
button is then labeled **Open in OpenCode web**. `url` is the muxplane dashboard origin
(`https://mx.example`, no path or credentials). `machine` is the name muxplane uses for this
server, such as `dev-machine` or `kubernetes:muxplane:my-devbox`. The app link is
`/?open=app&machine=…&session=…`, which the dashboard turns into the OpenCode mobile app. The
tmux link is `/?open=tmux&…` and attaches muxplane's web terminal to that session. Other harnesses
keep a single **Open session** button. Quota cards have no links. The app and tmux buttons are
omitted when `muxplane` is unset or the session id is not an OpenCode id.

Ingest routes share the `op serve` listener and do not require its bearer token. Plugin forwarders
default to `http://127.0.0.1:8787`. Set `OC_NOTIFIER_URL` (or the Claude plugin user config) when
`op serve` listens somewhere else. `OC_NOTIFIER_TOKEN` is optional and only needed if a front door
in front of `op` requires one.

```sh
op notify install-claude
op notify install-grok
op notify install-codex
op notify install-copilot
```

With a [muxplane connection](docs/muxplane-connection.md), notifications also go to muxplane over it,
without a provider. A `webhook` or `parent` provider aimed at the same muxplane is then used only
while that connection cannot deliver.

Providers: `discord`, `msteams`, `webhook`, and `parent` (forwards a normalized payload to another
`op serve` `/v1/notify`, preserving the child hostname and desktop URL).

### Project Openers

`projectOpeners` defines the choices shown by dashboard project search. When no profile is supplied,
`enter`, create, clone, worktree, and `op open` use an opener that matches where `op` runs: inside
tmux, Herdr, or Rex, the first opener with that `mode`. `tmux.defaultProfile` is the opener ID used
in a plain terminal. It is also used inside a multiplexer when its mode matches, when it is a GUI
opener, or when no opener has the matching mode.

- `mode: "tmux"` creates or selects a managed tmux project window. `command` runs in its main pane;
  the configured preferred-shell pane is still created below it. Windows are reused by project ID
  and opener ID, so the same project can have separate Neovim and opencode windows.
- `mode: "herdr"` creates or selects a Herdr workspace with `command` in its single pane; it does not
  get the preferred-shell pane a tmux project window has.
- `mode: "rex"` creates or selects a tab in the managed Rex session with `command` in its terminal.
  See [Rex](#rex).
- `mode: "gui"` runs `command` in the project directory without creating or selecting a tmux
  window. Set `runInPreferredShell` only when the command needs shell syntax.
- `{{path}}` and `{{oproot}}` use the same shell-safe substitutions as custom commands. Direct GUI
  commands are split into an executable and arguments without shell evaluation.

For WSL, GUI opener commands can call Windows-visible launchers already available from WSL, for
example `code {{path}}` or a configured Visual Studio helper. A native-Windows Neovim tmux layout can
likewise be represented by a tmux opener command that starts the appropriate Windows executable from
WSL; `op` remains responsible for the tmux layout rather than hardcoding editor-specific variants.

### Rex

With a `"mode": "rex"` opener, projects open as tabs of one [Rex](https://www.superlogical.com/rex)
session, the way they open as windows of the managed tmux session. The session is named by
`tmux.session` (`code` by default) and is created when the first project opens. `op` finds `rex.exe`
in `PATH` or in Rex's Windows install directory, from Windows and from WSL. Each tab's terminal is
labeled `op:<project ID>:<opener ID>`; that label is how `op` finds the tab again, even after it moves
to another session, so renaming the terminal makes the next open create a new tab.

Turn on **Settings > General > Remote Control** in Rex so `op` can switch the app from another session
to this one. Without it, switching tabs works while the app shows the managed session or when `op`
runs inside it. From elsewhere a project still opens, with a warning that Rex did not switch to it,
and selecting a Rex terminal on the dashboard reports an error.

When `op` creates the session, its first tab, named `op`, runs the dashboard. When
`tmux.defaultProfile` is a Rex opener, opening a project also brings that tab back if it was closed.
Plain `op` in a Rex terminal shows the action menu of that tab's project, and
`choose-another-project` there opens the catalog and then the chosen project's action menu, as in
tmux. Background agent runs are not available in Rex.

Rex takes key bindings only from its configuration, so `op` cannot add them while it runs the way it
does in tmux. Install them once instead:

```sh
op rex install-keys   # --op PATH when op.exe is not in %LOCALAPPDATA%\Programs\op
```

This binds `ctrl+b P` to the project menu and `ctrl+b R` to pull requests, each in a floating window.
The bindings are written to `op.lua` beside Rex's `init.lua`, which gets a `require("op")` line if it
has none, and Rex reloads its configuration. Run the command again to update the bindings after
upgrading `op`; it replaces `op.lua`, so keep your own bindings in `init.lua`. To remove them, delete
the `require("op")` line and `op.lua`, then run `rex config reload`.
The window opens over the focused terminal, starts in its directory, and closes when `op` exits. As in
tmux, `P` opens the menu of the tab's project, or the catalog in any other tab. `R` shows the pull
requests of the directory's repository, or of the tab's project when the directory is not in one.

Agent state comes from the [program status](https://www.superlogical.com/rex/docs/build/program-status)
an agent reports to Rex. An agent that reports none is recognized by its process and read from the
screen, as in tmux. Rex cannot see processes inside WSL, so an agent running there is only listed
when it reports its status.

### Custom Commands

Custom command names appear as local project actions. Two placeholders are supported:

- `{{path}}` is the selected project's absolute path.
- `{{oproot}}` is the directory containing the loaded configuration file, not the binary directory
  or repository checkout.

Both substitutions are shell-quoted. With `runInPreferredShell: true`, the substituted command is
interpreted by the configured shell. After the command exits, the preferred shell remains open in
the project directory (`-NoExit` for PowerShell-compatible shells; other shells are restarted after
`-ic` completes). With `false`, the command is split into an executable and arguments without shell
evaluation; operators such as `&&`, pipes, and redirections are rejected.

Names are case-sensitive and must not collide with built-in action IDs: `nvim`, `code`, `shell`,
`worktree`, or the reserved `worktree:<branch>` syntax. Labels that merely contain reserved words,
and numeric names such as `3` or `03`, remain valid. Rename any colliding custom command before
starting `op`; configuration loading rejects it with the corresponding `customCommands[].name`
field.

The optional `global` field is accepted for forward-compatible configuration, but custom commands
are local-only and are not exposed by the HTTP API.

### Legacy Migration

The loader accepts the previous configuration for one migration window and prints warnings:

| Legacy item                                                                       | Migration                                                                                                                                            |
| --------------------------------------------------------------------------------- | ---------------------------------------------------------------------------------------------------------------------------------------------------- |
| `preferedShell`                                                                   | Accepted as `preferredShell`; the correctly spelled canonical field wins when both exist.                                                            |
| `isServer: true`                                                                  | Maps to `actions.guiEditors: false`; it never enables the HTTP server. The canonical `actions.guiEditors` field wins.                                |
| `wslRepoDirectory`                                                                | Ignored. Set `repoDirectory` to the Linux/WSL path because `op` now runs beside tmux.                                                                |
| `$env:NAME` paths                                                                 | Expanded without evaluating PowerShell. Prefer `${NAME}` in canonical configuration.                                                                 |
| `customEntries[].paths.win`                                                       | Preserved but unused by the Linux/WSL local runtime; configure `paths.linux`.                                                                        |
| `{{path}}`, `{{oproot}}`                                                          | Preserved with the definitions above.                                                                                                                |
| `runInPreferredShell`                                                             | Preserved; set it for commands that require shell syntax.                                                                                            |
| Custom commands named `nvim`, `code`, `shell`, `worktree`, or `worktree:<branch>` | Rename them; these case-sensitive IDs and syntax are reserved for built-in actions and are rejected during configuration loading.                    |
| `--no-target`                                                                     | Retained as an explicit way to bypass current-window targeting.                                                                                      |
| `--no-repo-update`                                                                | Retained.                                                                                                                                            |
| `--continuous`, `<< Exit >>`                                                      | Retired; the dashboard supplies the persistent interaction loop and `q` exits it.                                                                    |
| `--force-native`, `--force-powershell`                                            | Retired because there is one Go implementation.                                                                                                      |
| `cd-here`                                                                         | Opens the configured shell in the project directory. A child process cannot change its parent shell's directory.                                    |
| `vs`, `nvim-win`, and other Windows launch variants                               | Configure them as named `projectOpeners`; native `op.exe` still delegates orchestration to WSL.                                                     |
| PowerShell worktree helper                                                        | Replaced by `op worktree`, which invokes `git worktree add -b` directly.                                                                             |

After migration, rename old fields to the canonical spellings and remove ignored Windows/WSL fields.

## Tmux Behavior

`op` reconciles rather than replaces the configured session:

- A missing session is created with the dashboard at tmux's `base-index` and tagged with
  `@op-role=dashboard`, `@op-owned=1`, and its verified pane identity in `@op-dashboard-pane` plus
  `@op-dashboard-pid`.
- An existing pre-migration session gains a dashboard without unrelated windows being deleted. If
  the base index is occupied, the windows are swapped.
- A missing, dead, or PID-replaced managed dashboard pane is recreated or respawned; foreground
  editor, shell, and custom-action processes descended from the verified pane shell are left running.
  The dashboard runs as a child of that shell, so exiting it preserves the window and plain `op`
  restarts it in the same managed pane.
- Each project window is tagged with project ID, path, profile, and ownership options.
- The default project layout starts the selected tmux opener command (`nvim .` by default) inside the configured preferred shell in the top/main
  pane and starts the preferred shell in a bottom pane resized to `tmux.shellPaneRows` (20 by
  default). The top shell remains in the project directory after the editor exits normally or
  fails, so the pane and window stay reusable. PowerShell-family shells use `-NoExit`; other shells
  run the editor with `-ic` and then replace it with a fresh preferred shell. The editor pane is
  reselected.
- Healthy project windows are reused by stable ID. Unhealthy owned windows may be replaced;
  user-owned unrelated windows are not removed.
- `tmux.socket` may select an explicit socket path. `op` bootstraps a server on that socket when
  necessary.
- When `tmux.socket` is explicit, current-pane targeting and client switching are rejected if `op`
  was invoked from a different tmux server.
- Outside tmux, the session lock is released after resolving the exact target session/window IDs and
  before the interactive attach blocks. Inside the managed session, `op` selects the window directly,
  even when multiple clients are viewing the same pane. Switching from another session targets the
  invoking client. Selection and switching are verified while holding the session lock.

Project/session/window names and paths containing control characters or gotmux's `-:-` query
separator are rejected. Session and dashboard names also cannot contain `:` or `.`. Project windows
are always targeted by ID, so they are named exactly after the project, including any `.`, `:`, `/`,
or `\`. Custom entry names are labels rather than directory names and may contain those characters
too, for example `<< D:/scripts >>`.

Existing tmux sessions, windows, and pane paths are read by canonical ID and then by one field per
query. They may contain `-:-`, tabs, spaces, or other delimiter-like text without entering gotmux's
parser.

### gotmux Compatibility Pin

The project pins gotmux v0.5.0 and confines its compile-checked integration boundary to
`internal/tmux`. That release has verified behavior requiring defensive handling:

- Dashboard, preferred-shell-wrapped editor, split-shell, and respawn commands are passed directly
  as shell-command arguments to guarded raw tmux creation mutations, then their foreground process
  is re-queried. The manager never injects commands into an existing pane.
- Query values containing `-:-` or newlines can panic inside gotmux, and its subprocess calls do not
  accept contexts. Production queries and mutations therefore use an adapter-local raw compatibility
  layer with strict canonical-ID parsing, single-field reads, stderr capture, and process-bound
  cancellation.
- A custom socket is bootstrapped with the tmux executable before state reconciliation.
- Attach uses the same context-aware layer but receives a grace period to restore terminal state
  before forced termination.
- Mutations, including session bootstrap, are queued behind a live `op` process check using its PID,
  Linux process start identity, and a random nonce. The tmux client is its direct `Pdeathsig` child.
  Ordinary mutations acknowledge after completion; server-destroying mutations acknowledge dispatch
  before execution and are then verified by exact state.
- Every mutation is verified with a fresh tmux query; a nil gotmux error is not treated as proof of
  success.

These caveats are why `tmux` remains a direct runtime dependency and why integration tests use a
real server.

## Statistics

The dashboard samples aggregate host CPU, used/total memory, load averages, and uptime. Its process
panel is scoped to the managed tmux session: for every pane it walks the pane root process and
descendants, then aggregates CPU deltas and resident memory with pane/window identity, command,
uptime, and live/dead state.

Processes are shown as a tree in the same shape as the Tmux panel: session, windows, panes, and
any Windows processes below a pane, with CPU, memory, and uptime in aligned columns. Session and
window rows show the totals of everything below them, and CPU of 50% of one core or more is
highlighted. Narrow panels drop the uptime column first, then memory. In the wide layout the
process tree and the Tmux panel share the right column evenly.

Under WSL, the host figures describe the WSL virtual machine, so the panel shows two aligned rows
instead: `Windows` for the whole machine and `WSL` for the virtual machine inside it, each with CPU,
used/total memory, and uptime, plus the logical CPU count for Windows and the load average for WSL.
Windows figures come from one long-lived `powershell.exe` started through WSL interop that reads
system counters directly, including the system drive's used and total bytes; it adds a few
milliseconds per refresh and exits with the dashboard. If it cannot start, the Windows row shows why
and retries every 30 seconds; the WSL row is unaffected. `GET /v1/stats` returns the same data as
`windowsHost`, with `diskUsed` and `diskTotal` for that system drive.

Parents such as muxplane read `host` from the state snapshot, which is the whole machine: on native
Linux the sampled host, and under WSL the Windows counters once they are ready. Until that first
Windows sample arrives, `host` stays the virtual machine rather than publishing zeros. While Windows
counters are ready the virtual machine is also published as `wsl`, with the same shape as `host`.
`host.loadAverage` is zero under WSL because Windows has no load average; the virtual machine's load
average stays on `wsl`. The first Windows reading has no CPU delta, so `host` keeps its previous CPU
until the next sample. If Windows sampling later fails, `host` keeps the last Windows numbers but is
marked failed immediately, and `wsl` keeps updating. A failed stats sample marks both stale without
removing `wsl`; only a successful native Linux sample does.

Windows programs started from a pane, such as `pwsh.exe`, `opencode.exe`, or Windows `nvim`, appear
only as a small interop stub on the Linux side. Under WSL the sampler also finds every Windows
process whose environment carries `TMUX` and `TMUX_PANE`, which Windows programs inherit when those
variables are forwarded through `WSLENV` (see [Windows-to-WSL delegation](docs/windows-wsl.md)), and
matches it to its pane by tmux server and pane ID. Each pane then lists its Windows processes in
the tree below its own row, and its CPU, memory, and process count include them. Every Windows
process is shown while the tree fits the panel; when it does not, the largest Windows trees are
collapsed first, to no fewer than three rows plus a "… N more" row. Windows process memory is the working set; CPU is a share of one logical CPU, like
Linux processes. Each process's environment is read once, when it is first seen, so a refresh costs
about 10 milliseconds. The dashboard's own sampler appears under the pane running the dashboard.
`GET /v1/stats` returns the trees as `windowsProcesses` on each pane.

The first process sample shows CPU as unavailable until a delta exists. Processes that exit or
cannot be inspected do not fail the whole dashboard. Host/process stats refresh at
`stats.refreshInterval` (2 seconds by default); projects and tmux refresh at
`stats.tmuxRefreshInterval` (5 seconds by default). Process statistics use the panes from the most
recent tmux refresh, because each tmux snapshot runs a few tmux commands per window. The last
successful snapshot remains visible and is marked stale if a refresh fails.

The Tmux panel and `op agents` also list running Herdr workspaces and Rex
sessions, under the name of the multiplexer they belong to. For Herdr, the panel lists the panes with
an agent and the focused pane. `GET /v1/tmux` returns them in
`workspaces`, and `GET /v1/state` sets `mode` on every window. Selecting a pane works for all of
them. The process tree covers Rex terminals only when `op` runs on the same system as Rex, so not
from WSL, and never covers Herdr.

### Repository State

Branch and clean/dirty state come from a shared cache at `$XDG_CACHE_HOME/op/git-status.json`
(`~/.cache/op/git-status.json` by default), so listing projects never waits on a full `git status`
pass. Long-running processes (`op dashboard` and `op serve`) re-check every repository in the
background every `stats.gitRefreshInterval` (60 seconds by default), four at a time. A file lock
lets only one process run a pass; any other refresher waits and reuses its results.

Commands without a background refresher, such as plain `op` and `op projects`, re-check entries
older than two refresh intervals for at most one second and show the last known state for the rest.
Repositories that have never been checked show no state until a refresh reaches them. Opening a
project always inspects that repository directly before deciding whether to pull, and records the
result in the cache.

## Server And Remote Client

Create a high-entropy token file readable only by your user:

```sh
install -d -m700 "$HOME/.config/op"
umask 077
openssl rand -hex 32 > "$HOME/.config/op/server-token"
op serve
```

`OP_API_TOKEN` takes precedence over `server.token` in `config.json`, followed by
`server.tokenFile`. Set `server.enabled: true` to host the same server in the dashboard;
`op serve` hosts independently. A non-empty token is required even on
loopback, and every `/v1/...` route except notification ingest requires
`Authorization: Bearer <token>`. OpenAPI and Swagger documentation routes are public but do not
perform operations.

Notification ingest is public so agent hooks can post without the API token:
`POST /v1/notify`, `/v1/claude-code/hook`, `/v1/grok-code/hook`, `/v1/codex/hook`, and
`/v1/copilot-cli/hook`. They are registered only when `notifications.ingest.enabled` is true.
Everything else on the listener stays authenticated, including project open, which executes commands
on the host.

The listener defaults to `127.0.0.1:8787`. A non-loopback listener, including `0.0.0.0`, still
requires a non-empty bearer token because the authenticated routes are on the same port. TLS is
optional. Certificate and key paths must be configured together, and TLS 1.2 or newer is enforced
when they are set.

> **Host remote-code-execution warning:** `POST /v1/projects/{id}/open` starts the configured editor
> and shell commands on the server host. This is remote code execution by design. Authentication,
> TLS, and input validation reduce exposure but do not make this endpoint safe for public access.

Keep the server on loopback and use SSH forwarding for remote access:

```sh
# Keep this running on the client machine.
ssh -N -L 8787:127.0.0.1:8787 user@op-host

# Supply the host's token securely on the client.
export OP_REMOTE_URL=http://127.0.0.1:8787
export OP_API_TOKEN='replace-with-the-host-token'
op remote projects
```

Remote connection precedence is `--base-url`, then `OP_REMOTE_URL`, then the configured listener.
Token precedence is `--token`, then `OP_API_TOKEN`, then `server.token`, then `server.tokenFile`. The default request
timeout is 30 seconds and can be changed with `--timeout DURATION`. The Windows proxy bridges
`OP_REMOTE_URL` and `OP_API_TOKEN` into WSL through an augmented `WSLENV`; it does not run a separate
native remote client.

Clone and worktree requests are asynchronous and return `202 Accepted`, a job ID, and a `Location`
header. Poll with `op remote job <id>`. The API accepts an optional `Idempotency-Key` for those
requests; reusing it with the same payload returns the original job, while a different payload
conflicts.

### API Routes

| Method | Path                          | Result                                      |
| ------ | ----------------------------- | ------------------------------------------- |
| `GET`  | `/v1/health`                  | Version and project/tmux dependency health. |
| `GET`  | `/v1/projects`                | Project catalog.                            |
| `GET`  | `/v1/tmux`                    | Managed tmux session snapshot.              |
| `POST` | `/v1/tmux/panes/{id}/select`  | Select a managed tmux pane (`200 OK`).      |
| `GET`  | `/v1/terminal`                | Open a terminal on a pane (WebSocket).      |
| `GET`  | `/v1/stats`                   | Host, process, and agent classifications.   |
| `GET`  | `/v1/jobs/{id}`               | Clone/worktree job state and result.        |
| `POST` | `/v1/projects`                | Create a local repository (`201 Created`).  |
| `POST` | `/v1/projects/clone`          | Queue a clone (`202 Accepted`).             |
| `POST` | `/v1/projects/{id}/open`      | Open/select a project window (`200 OK`).    |
| `POST` | `/v1/projects/{id}/worktrees` | Queue a branch/worktree (`202 Accepted`).   |
| `GET`  | `/v1/harnesses`               | Installed coding-agent harnesses and tmux.  |
| `GET`  | `/v1/runs`                    | Harness runs, newest first.                 |
| `POST` | `/v1/runs`                    | Start a harness run (`202 Accepted`).       |
| `GET`  | `/v1/runs/{id}`               | Check a run now.                            |
| `GET`  | `/v1/runs/{id}/output`        | A run's pane or OpenCode messages.          |
| `DELETE` | `/v1/runs/{id}`             | Stop a run.                                 |
| `GET`  | `/v1/parent`                  | State of the muxplane connection.           |
| any    | `/v1/parent/request/{path}`   | Send a request to muxplane (local only).    |
| `POST` | `/v1/notify`                  | Ingest a normalized notification.           |
| `POST` | `/v1/claude-code/hook`        | Ingest a Claude Code hook payload.          |
| `POST` | `/v1/grok-code/hook`          | Ingest a Grok hook payload.                 |
| `POST` | `/v1/codex/hook`              | Ingest a Codex hook payload.                |
| `POST` | `/v1/copilot-cli/hook`        | Ingest a Copilot CLI hook payload.          |

`GET /v1/stats` reports used and total bytes on the root filesystem (`/`) as
`host.diskUsed` and `host.diskTotal`. A zero total means disk usage is unavailable.
Under WSL this measures the Linux filesystem inside the distribution; the Windows
system drive is `windowsHost.diskUsed` and `windowsHost.diskTotal`. The state
snapshot's `host` uses the Windows system drive instead, and keeps this root
filesystem on `wsl`.

On Linux, `host.gpus` lists physical GPUs by PCI address (`deviceId`), with
`vendor`, `model` and an independent `capturedAt`. Each reading is optional:
`utilizationPercent`, `dedicatedMemoryUsed` and `dedicatedMemoryTotal` (bytes),
`temperatureC` and `powerWatts`. Zero is a reading. Shared memory, when reported,
uses separate `sharedMemoryUsed` and `sharedMemoryTotal` byte counts.

GPU sampling runs asynchronously, so the first response may omit the list.
Samples expire after 15 seconds. AMD counters come from amdgpu and hwmon.
Intel i915/Xe usage estimates the busiest engine class across DRM clients op
can inspect in `/proc`, starting with the second sample. Restricted permissions
can limit coverage. NVIDIA counters require `nvidia-smi`; the two-second query
is skipped if any NVIDIA card is suspended to avoid waking it. Suspended cards
can still appear with their identity alone.

Under WSL, `windowsHost.gpus` uses the same record for Windows hardware
adapters. Prefer this list when present to avoid counting a GPU twice.
`deviceId` pairs the DXGI adapter LUID (valid until reboot) with the physical
index. A separate PowerShell worker reads WDDM GPU Adapter Memory and GPU
Engine counters. Utilization is the busiest engine after summing processes;
it needs two consecutive readings. DXGI capacities remain available without
usage counters. These sources do not report temperature or power. If interop
is disabled or the worker times out, Linux statistics remain available.

On a WSL host with a WDDM GPU, run `OP_WSL_GPU_INTEGRATION=1 go test -v
./internal/stats -run TestIntegrationWindowsGPUsUnderWSL -count=1` at idle
and under load. Compare the last two readings with Task Manager's Performance
tab for each GPU, including dedicated and shared memory separately.

Runtime API documentation:

- OpenAPI JSON: `http://127.0.0.1:8787/openapi.json` or `/v1/openapi.json`.
- Swagger UI: `http://127.0.0.1:8787/docs` or `/swagger`.

The Swagger UI loads its static assets from `unpkg.com`; the OpenAPI JSON remains available without
internet access.

### Harness Runs

`GET /v1/harnesses` lists the coding agents installed on this machine: the
ones op can start (`opencode`, `claude`, `codex`) and the ones it only
recognizes in panes (`grok`, `gemini`, `aider`, `copilot`, `antigravity`). Each has its path,
version, whether a run can use it (`launchable`), and if not, why (`detail`).
tmux is listed too. op looks on its own `PATH` and then in the usual per-user
install directories (`~/.local/bin`, `~/.opencode/bin`, `~/.bun/bin`,
`~/n/bin`, and so on), since a service manager often starts it with a short
`PATH`. For OpenCode it uses the first `opencode` or `opencode2` that is V2,
because runs talk to OpenCode's background service through `opencode api`,
which V1 does not have. The list is cached for 30 seconds; `?refresh=true`
checks again.

`POST /v1/runs` starts one agent on one prompt. A run executes the caller's
prompt with the agent's permissions on this machine, so it is off until you
enable it:

```json
{
  "runs": {
    "enabled": true,
    "maxActive": 8,
    "directory": ""
  }
}
```

`maxActive` (1 to 64, default 8) caps runs that have not been stopped. A run
that has exited or become `unknown` still counts until it is stopped, since it
may still have a pane or a directory to clean up. `directory` holds each run's
state and scratch checkout; empty means a per-user directory under the system
temp directory, so the OS clears anything a stop misses. That directory may be
a tmpfs (clones then live in memory) and is subject to the system's temp
cleanup; set `directory` to keep runs on disk. A `directory` op did not create
must be owned by you and mode 700; op refuses it otherwise rather than change
its permissions. Listing harnesses works whether or not runs are enabled.

```sh
curl -sS -X POST http://127.0.0.1:8787/v1/runs \
  -H "Authorization: Bearer $OP_API_TOKEN" -H "Content-Type: application/json" \
  -d '{
    "harness": "claude",
    "model": "claude-opus-4-6",
    "prompt": "Review PR 12 and leave comments.",
    "project": {"ephemeral": true, "repo": "https://code.example.net/me/app", "ref": "refs/pull/12/head"}
  }'
```

| Field        | Meaning |
| ------------ | ------- |
| `harness`    | `opencode`, `claude`, or `codex`. |
| `prompt`     | The task, up to 64 KiB. |
| `model`      | Passed to the harness. OpenCode takes `provider/model` with an optional `#variant`. Omitted means the harness's default. |
| `visibility` | `hidden` (default) or `visible`. |
| `project`    | Where the agent works; see below. Omitted means an empty scratch directory. |
| `sessionId`  | Claude only: the `--session-id`. op makes one when it is omitted. |
| `title`, `metadata` | OpenCode only: the session's title and metadata. op adds `opRun` with the run id. |
| `addDirs`    | Claude only: extra directories it may read (`--add-dir`). |

`project` is `{"id": "<op project id>"}` or `{"path": "/abs/dir"}` to work in
place, or `{"ephemeral": true, ...}` for a scratch directory: a clone of
`repo` (https, ssh, or `user@host:path`, at `ref`), a detached `git worktree`
of `id` or `path` (at `ref`, default `HEAD`), or an empty directory. Stopping
the run removes it unless `keep` is set. Git runs with prompts off and only
the https and ssh protocols, so a clone that needs a password fails instead of
hanging. A `repo` URL may name a user but not carry a password or token, since
runs are listed and stored; use a git credential helper.

The answer is `202 Accepted` with the run in `starting` and a `Location`
header; preparing the directory and launching happen in the background, so
poll `GET /v1/runs/{id}`. An `Idempotency-Key` header returns the first run,
again with `202` and `Idempotency-Replayed: true`, when a request is retried. A refusal is `403` when runs are off, `409` when
`maxActive` runs are active, and `503` when the harness, tmux, or (for a
visible run) op's tmux session is missing.

How a run is hosted:

- **Claude and Codex** run in tmux on op's server (`tmux.socket`). A hidden run
  gets a detached session of its own (`op-run-…`, from the run id), which the dashboard and
  `/v1/tmux` do not list. A visible run is a window in op's session
  (`tmux.session`). It is not tagged with its project, so opening the project
  still goes to its editor window. The pane stays after the agent exits so its
  exit status and last screen can be read.
- **OpenCode** runs in its V2 background service. A hidden run's session is
  archived and its push bell set to `none`; a visible run also opens a window
  in op's session with the TUI attached.

`GET /v1/runs/{id}` checks the run now; op also samples active runs every few
seconds. `status` is `starting`, `running`, `idle` (the agent finished its
turn), `blocked` (with `detail` such as `permission: …`, `approval: …`, or
`trust prompt: …`), `exited` (with `exitCode`; a signal reads `killed by
signal N` with `128+N`), `stopped`, `failed` (the start failed and was cleaned
up), or `unknown` (the pane is gone or could not be read). Claude and Codex ask
whether to trust a directory they have not seen, which every scratch directory
is; op recognizes those two questions and reports `blocked`. Otherwise tmux
runs are classified by the same agent detector as the dashboard; with
`agents.enabled` off they read `running` until they exit. OpenCode runs read
the session's activity, pending permissions, and questions from the service.

The agent and anything it starts (a tmux server, the OpenCode service) do not
get `OP_API_TOKEN` from op's environment. A Claude or
Codex prompt is on the agent's command line for the whole run, where other
local users can read it in the process list; do not put secrets in prompts.

`GET /v1/runs/{id}/output?limit=N` returns the pane's scrollback for a tmux
run (default 200 lines), or the latest N OpenCode messages, newest first
(default 20). `DELETE /v1/runs/{id}` closes the run's windows, interrupts an
OpenCode session, and removes an ephemeral directory; `?keep=true|false`
overrides the start request, and `?keep=false` on a stopped run removes a
directory an earlier stop kept. A run that is still starting cannot be
stopped yet.

Runs are kept in `$XDG_STATE_HOME/op/runs.json`, or `runs.json` under op's
state directory in the user config directory (`~/.config/op/state/` on Linux,
`~/Library/Application Support/op/state/` on macOS). A run that was starting
when op restarted reports `unknown`; stop it to clean up. Beyond 200 runs the
oldest stopped or failed ones are forgotten. An unreadable runs file is moved
aside to `runs.json.bad` when the next run is saved.

### Restarting op serve

After rebuilding `op` or editing its configuration, run:

```sh
op restart
```

`op restart` finds every `op serve` process you own (via `/proc`, so Linux and WSL only):

- A server that is the main process of a systemd user unit is checked with `op serve --check`, then
  restarted with `systemctl --user daemon-reload` and `systemctl --user restart <unit>`. Servers run
  by a system unit are reported with the `sudo systemctl restart` command to run instead.
- Any other server, such as one in a terminal or tmux pane, is sent `SIGUSR1`. It runs its
  replacement binary with the same arguments plus `--check`. If the check passes, it shuts down
  gracefully and re-executes itself with the same PID, arguments, working directory, and
  environment, so it stays in the same pane. If the check fails, it keeps serving and `op restart`
  reports the error.
- With no running server, it starts an installed `op.service` if there is one.

`op restart` waits up to `--timeout` (30 seconds by default) for each server to listen again. Servers
started by builds without restart support exit on `SIGUSR1`; `op restart` prints the command to
start them again. A dashboard hosting the API with `server.enabled` is not restarted.

### systemd User Service

On Linux with systemd, `op service install` writes `~/.config/systemd/user/op.service` for the
current `op` binary, the loaded config file, and the current `PATH`. It then enables and starts
the unit:

```sh
op service install            # --no-start to only enable; --force to replace a modified unit
op service status
op service logs --follow      # journalctl --user -u op.service
op restart                    # or op service restart
op service uninstall
```

The unit cannot see `OP_API_TOKEN` from your shell, so set `server.tokenFile` (or `server.token`).
If an `op serve` is already running outside systemd, the unit is enabled but not started; stop that
server, then run `op service start`. Rerun `op service install --force` after moving the binary or
config, or to pick up a new `PATH`. To keep the user service running after logout, an administrator
or the user (where permitted) can run `loginctl enable-linger "$USER"`.

A hand-maintained example unit is also provided at [`docs/op.service`](docs/op.service).

## Troubleshooting

- **Configuration file not found:** create `~/.config/op/config.json`, pass `--config`, or run from
  a checkout containing `config.json`. The error lists every attempted path.
- **Repository root not found:** create `repoDirectory`; `op` intentionally does not infer or
  silently create the catalog root.
- **Dependency executable not found:** put `git`, `tmux`, the preferred shell, and action programs
  in `PATH`. systemd uses the explicit `PATH` in the unit; rerun `op service install --force` from a
  shell with the right `PATH` to update it.
- **Dashboard says the terminal is too small:** resize to at least 44x14. Use `1`, `2`, and `3` in
  tabbed mode.
- **An editor/shell pane exits during setup:** run the configured command directly and verify it
  remains alive. Project-window creation rolls back if startup cannot be observed.
- **Unexpected Git pull failure:** normal `op open` uses `git pull --ff-only` only for clean,
  upstream-tracking branches. Use `--no-repo-update` when opening offline.
- **Duplicate project name/conflict:** repository directory names and custom-entry names must be
  unique. Use IDs from `op projects` for scripts and remote calls.
- **Unsafe name/path error mentioning `-:-`:** rename the configured directory or value; managed
  inputs retain this compatibility restriction even though existing tmux state is read by the raw
  parser.
- **Server rejects non-loopback configuration:** set a bearer token. TLS is optional. Return
  `server.listen` to `127.0.0.1:8787` and use SSH forwarding when the host should not be reachable.
- **Remote `401 Unauthorized`:** verify exactly one Bearer token is being sent and that the client
  token matches `OP_API_TOKEN`, `server.token`, or the server token file without extra whitespace.
- **Swagger page is blank offline:** use `/openapi.json`; Swagger UI assets are fetched from
  `unpkg.com`.
- **Statistics initially show `-` CPU:** process CPU is delta-based and becomes available after the
  second successful sample.
- **Windows proxy cannot find WSL or Linux `op`:** update/install WSL, verify the selected
  distribution, and install this project's Linux binary in a baseline/common location, or set `op`
  in `%APPDATA%\op\wsl.json` to its absolute Linux path. Other programs named `op`, such as the
  1Password CLI, are skipped automatically.
- **Every `op` command takes about a second under WSL:** install `wl-clipboard` and `xclip` in the
  distribution. See [Windows-to-WSL delegation](docs/windows-wsl.md).
- **Git state is slow or wrong for repositories on a Windows drive:** keep `git.exe` reachable on
  the WSL `PATH` so `op` can use Git for Windows there. See
  [Repositories On Windows Drives](docs/windows-wsl.md#repositories-on-windows-drives).
- **Windows `--config` fails:** Linux absolute paths pass through unchanged. Relative and absolute
  Windows paths are resolved against the Windows caller directory and converted with the selected
  distribution's `wslpath`; verify the file is accessible from that distribution.

## Development And Verification

Formatting, vetting, unit tests, race tests, builds, and isolated tmux integration:

```sh
test -z "$(gofmt -l .)"
go vet ./...
go test ./...
go test -race ./...
go build -o /tmp/op-linux ./cmd/op
GOOS=windows GOARCH=amd64 go build -o /tmp/op-windows-amd64.exe ./cmd/op
GOOS=windows GOARCH=amd64 go build ./...
GOOS=windows GOARCH=amd64 go test -run '^$' -exec=/bin/true ./...
GOOS=windows GOARCH=arm64 go build -o /tmp/op-windows-arm64.exe ./cmd/op
GOOS=windows GOARCH=arm64 go build ./...
GOOS=windows GOARCH=arm64 go test -run '^$' -exec=/bin/true ./...
OP_TMUX_INTEGRATION=1 go test ./internal/tmux -run '^TestIntegration' -count=1 -v
git diff --check
```

The tmux integration tests require `tmux`. Every test reserves a unique short `/tmp/op-tmux-*`
socket, kills only that explicitly addressed server during cleanup, and never uses the default tmux
socket. Test data remains under `t.TempDir()`; do not move socket paths back into those long names.

CI runs the same classes of checks in [`.github/workflows/ci.yml`](.github/workflows/ci.yml),
installing tmux only for the isolated integration job.

### Release Build Metadata

The Linux main package exposes version, commit, and UTC build date through linker variables. The
Windows proxy delegates `version`, so it reports this Linux build metadata:

```sh
VERSION=v1.0.0
COMMIT=$(git rev-parse --verify HEAD)
DATE=$(date -u +%Y-%m-%dT%H:%M:%SZ)
go build -trimpath \
  -ldflags="-s -w -X main.version=$VERSION -X main.commit=$COMMIT -X main.date=$DATE" \
  -o dist/op ./cmd/op
dist/op version
```

Without release ldflags, `op version` reports `dev`, `unknown`, and `unknown`.
## Muxplane

`op serve` can hold one outgoing connection to muxplane that carries requests in both directions, so
this machine needs no open port. Anyone who controls that muxplane can run commands here. See
[the connection](docs/muxplane-connection.md) for setup and the protocol, and
[instance state](docs/orchestrator-state.md) for what `GET /v1/state` reports.
