[![Release](https://github.com/axklim/workenv/actions/workflows/release.yml/badge.svg)](https://github.com/axklim/workenv/actions/workflows/release.yml)
[![version](https://img.shields.io/github/v/release/axklim/workenv?label=version)](https://github.com/axklim/workenv/releases)

# workenv — Smart work environment

`we` opens a complete work environment for a task in one command: the project
repository (cloned if you don't have it), a git worktree on the right branch,
a tmux session with `claude` running in the first window, and a Ghostty window
attached to it.

```
we open https://github.com/axklim/trade/issues/59
```

The branch comes from the issue's linked PR when there is one, otherwise from
a slug of its title. Run it again — or run it with the PR's URL — and it
brings the same environment back into focus: an environment is a record, not
something derived from names, so renaming the branch or the directory never
breaks it.

## Prerequisites

`git`, `gh` (authenticated), `tmux`, [Ghostty](https://ghostty.org), and
`claude` on your PATH. Homebrew installs `gh` and `tmux` for you; Ghostty is a
cask and Claude Code is not a Homebrew package, so both are yours to install.

## Install

```
brew install axklim/tap/workenv
```

macOS on Apple silicon, and Linux on amd64 or arm64 — the last of which is how
a host reached with `--host` gets `we`.

To build it instead: every `make` target runs the Go toolchain in a container,
so Docker is the only build dependency.

```
make build     # -> bin/we (native, cross-compiled for the host)
make install   # -> ~/.local/bin/we
make check     # gofmt, go vet, tests
```

With a Go toolchain of your own, `go build -o ~/.local/bin/we ./cmd/we` also
works — the binary then reports its version as `dev`, since nothing stamped it.

`make help` lists all targets.

## Install the Claude Code plugin

The [Claude Code skills](#claude-code-skills) are a plugin, and this
repository is its marketplace:

```
claude plugin marketplace add axklim/workenv
claude plugin install workenv@workenv
```

Updates come with `claude plugin update workenv@workenv`, or on their own once
auto-update is on for the marketplace (`/plugin` → Marketplaces → workenv →
Enable auto-update). The plugin follows `main`, not the release, so a skill
can name a flag before `brew upgrade` brings it; the skills say which version
each one needs.

## Usage

```
we open   <target> [--repo R] [--branch B] [--session S] [--wt W]
                   [--rc] [--model M] [--effort E] [--prompt TEXT]
                   [--host H] [--no-terminal]
we new    <repo | issue URL | name> [name] [--session S] [--wt W]
                   [--rc] [--model M] [--effort E] [--prompt TEXT]
                   [--host H] [--no-terminal]
we attach <target> [--repo R] [--host H] [--no-terminal]
we ls     [-l] [--json] [--host H]
we show   <target> [--host H]
we delete [<target>] [--repo R] [--host H]
                   [--force] [--delete-branch] [--keep-worktree]
we gc     [--dry-run] [--delete-branch] [--host H]
we version
```

`ls` is an alias of `list`; `rm` and `down` of `delete`.

`<target>` is one of:

| Target         | Example                            |
|----------------|------------------------------------|
| id             | `7`                                |
| session name   | `trade-review_claude-file`         |
| branch         | `review_claude-file`               |
| issue URL      | `https://github.com/o/r/issues/59` |
| PR URL         | `https://github.com/o/r/pull/61`   |
| repository URL | `https://github.com/o/r`           |
| plain name     | `feature-123` (a branch to create) |

`open` finds an environment or creates one; `attach` only finds, so a mistyped
session name is an error rather than a new branch. `--branch`, `--session` and
`--wt` apply only when an environment is created — `attach` doesn't define
them, and `open` says so on stderr when it ignored them. `--rc` starts
`claude` with Remote Control under the session's name, for picking the session
up from another device; `remote_control = true` does it for every environment,
and `remote_control_name` sets another name for it.
`--prompt "<text>"` gives `claude` its first prompt when the session is
started, so it gets to work without anyone typing; a session that is already
running is left alone, with a note on stderr. `--model <name>` and
`--effort <level>` pass the same claude flags for this environment only, on
the same terms as `--prompt`. `--rc`, `--model` and `--effort` are remembered:
a session recreated after a reboot gets them again, and continues its
conversation with `claude --continue`. `we ls` shows `interrupted` for an
environment whose session died while claude was still running in it.

`we new` is `open` for a fresh branch: `we new infra review` is branch
`review` in the repository aliased `infra`, `we new infra` the next free
`feature-N` there, `we new review` branch `review` in the repository you are
in, and `we new <issue URL>` the same as `we open` on it. A repository URL
that is not cloned yet is cloned first, and so is `we new <name> <branch>`
for a bare name when `default_owner` is set. It prints how it read its
arguments (`repo: …`, `branch: …`) before `open`'s output. With
`--rc`, `open` and `new` wait for Remote Control and end with
`rc: <url>`, or `rc: timeout` and a non-zero exit after 2 minutes —
`rc: trust-dialog` at once when claude stops on its trust dialog.

`--repo <name|path>` names the repository a **plain-name** target belongs to,
for when you're not standing in it: a bare name is an alias or is looked up
in `projects_path`, a path reaches a repository outside it. Other target kinds
carry their own repository.

`we delete <target>` removes the worktree, drops the record and kills the tmux
session, in that order; with no target it deletes the environment you are
standing in, so a session can remove itself. `--force` removes a dirty
worktree, `--delete-branch` also deletes the branch, `--keep-worktree` only
kills the session.

```
$ we ls
ID  PROJECT  SESSION                                       STATE     REFS
 7  trade    trade-review_claude-file                      attached  #59 PR#61
    dir: ~/projects/trade.review_claude-file
 8  trade    trade-dev-overlay-pins-a-stale-mini-internal  detached  #44
    dir: ~/projects/trade.dev-overlay-pins-a-stale-mini-internal (missing)
```

A `(missing)` worktree is recreated by the next `open`; `*` before an id marks
the environment you're standing in; refs are clickable on a terminal. `-l` and
`we show <target>` print the stacked form with full URLs.

`--host devbox` runs the command on a remote host over ssh and attaches to it
locally. The host needs `we` installed (`remote_we`), and each host keeps its
own registry — so an id on one means nothing on the other.

## Configuration

XDG notation: `~/.config/workenv/config.toml` (or
`$XDG_CONFIG_HOME/workenv/config.toml`). All keys optional:

```toml
projects_path = "~/projects"   # where repositories live / get cloned
claude_cmd    = "claude"       # command run in the first tmux window,
                               # with --name <session> appended
remote_control = false         # also append --remote-control <session>;
                               # `we open --rc` does it for one open
remote_control_name = ""       # the name for --remote-control instead of
                               # the session: {id} and {session} are
                               # replaced, e.g. "w{id}: {session}"
trust_clones  = false          # mark a repository open or new clones as
                               # trusted in ~/.claude.json, so claude does
                               # not stop on its trust dialog there
trust_owners  = ""             # GitHub owners, separated by spaces: a
                               # repository of theirs is marked trusted the
                               # same way before a session starts in it
default_owner = ""             # GitHub owner `we new <name> <branch>`
                               # clones a bare name from when it is not
                               # in projects_path
remote_we     = "we"           # we binary path on remote hosts

# where new worktrees go — a Go text/template; variables and filters are
# documented in the design doc
worktree_path = "{{ .repo_path }}/../{{ .repo }}.{{ .branch | sanitize }}"

# short names for repositories in projects_path: `--repo infra`, `we open
# infra`, and session infra-<branch> for new environments
[aliases]
infra = "simple-dimple-infra"

# repositories (name or alias) where `new`, and an `open` that would create,
# refuse with this hint
[no_workers]
claudestrophobic = "its sessions are chats: use /chat"
```

The default places worktrees as siblings of the repository:
`~/projects/trade` + branch `review_claude-file` →
`~/projects/trade.review_claude-file`. A worktree already checked out on the
branch is adopted rather than duplicated.

## Claude Code skills

Four skills give any Claude Code session — one `we` opened included — slash
commands to start and remove work environments of its own:

- `/workenv:open <repo | alias | repo URL | issue URL | .> [name]` runs `we new …
  --no-terminal --rc` and reports the session and its Remote Control link; it
  also teaches a session the rest of `we` (targets, flags, reading `we ls`).
- `/workenv:leftovers [target]` says what closing would lose: uncommitted,
  unpushed or unmerged work, stash entries, and what lives only in the
  conversation. It also answers "is something left here?", and deletes
  nothing.
- `/workenv:close [target] [now]` runs that check, then `we delete
  --delete-branch` when nothing would be lost, the current environment when
  no target is given. `now` skips the check.
- `/workenv:list` runs `we ls`.

Every decision is `we`'s own, so the skills stay thin. They come from the
`workenv` plugin, not from the formula; see
[Install the Claude Code plugin](#install-the-claude-code-plugin).

## How it works

Environments are recorded in `~/.local/state/workenv/envs.json`
(`$XDG_STATE_HOME`), keyed by an integer id and never derived from names: the
branch, tmux session, worktree path and the GitHub issue and PR URLs are
stored, and git stays the truth for the branch. An issue and its linked PR
resolve to one environment; resolution goes registry → GitHub links → git
worktrees. Sessions carry `@workenv` tmux user options, so `we` never adopts
or kills a session it doesn't own.

[Worked examples](docs/usecases.md) walk through a day of it: starting from an
issue, picking the work back up from its PR, reviewing a fork's PR, renaming a
branch mid-flight, recovering after a reboot, and tearing down.

The [design doc][design] covers the rest: the state schema, resolution rules
for every target kind, placement templates, naming and repair.
[docs/superpowers/plans/](docs/superpowers/plans/) holds the implementation
plans it was built from.

[design]: docs/superpowers/specs/2026-08-17-workenv-design.md
