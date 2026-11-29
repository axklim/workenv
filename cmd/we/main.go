// we — Smart work environment.
//
// Opens a complete work environment for a task: the project repository
// (cloned normally if missing), a git worktree on the right branch, a tmux
// session running claude, and a Ghostty terminal attached to it.
// Environments are recorded in a JSON registry keyed by an integer id, so a
// GitHub issue and its linked PR resolve to the same one and branches,
// session names and worktree paths never have to be re-derived.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/jessevdk/go-flags"

	"workenv/internal/claudecfg"
	"workenv/internal/config"
	"workenv/internal/execx"
	"workenv/internal/state"
	"workenv/internal/target"
	"workenv/internal/we"
)

// options is the whole command surface. go-flags renders `we --help` and
// every `we <command> --help` from these tags, so the synopsis, the command
// list and the aliases have no hand-written copy to drift from.
type options struct {
	Open    openCmd    `command:"open" description:"find or create a work environment and show it"`
	New     newCmd     `command:"new" description:"open a work environment on a new branch of a repository, or for an issue"`
	Attach  attachCmd  `command:"attach" description:"find an existing work environment and show it"`
	List    listCmd    `command:"list" alias:"ls" description:"list work environments"`
	Show    showCmd    `command:"show" description:"print one environment in the stacked form"`
	Delete  deleteCmd  `command:"delete" alias:"rm" alias:"down" description:"kill the session, remove the worktree, drop the record"`
	GC      gcCmd      `command:"gc" description:"delete environments whose PRs are merged or closed and whose worktree is gone"`
	Version versionCmd `command:"version" description:"print the version"`
}

// hostOpt is --host, carried by every command: run this same command on a
// remote machine over ssh.
type hostOpt struct {
	Host string `long:"host" value-name:"HOST" description:"run on a remote host over ssh"`
}

// repoOpt is --repo, carried by the commands that take a plain-name target.
type repoOpt struct {
	Repo string `long:"repo" value-name:"NAME|PATH" description:"repository a plain-name/branch target belongs to"`
}

// targetArg is the positional <target> — an id, session, branch or GitHub
// URL. Required, so a bare `we open` is go-flags' error rather than a
// hand-written one.
type targetArg struct {
	Args struct {
		Target string `positional-arg-name:"target" description:"id, session, branch, or issue/PR/repository URL"`
	} `positional-args:"yes" required:"yes"`
}

// attachCmd is also open's shape minus the creation overrides: attach never
// creates, so --branch, --session and --wt are not defined for it and
// passing one is an unknown-flag error rather than a silent no-op.
type attachCmd struct {
	hostOpt
	repoOpt
	targetArg
	NoTerminal bool `long:"no-terminal" description:"do not open or switch a terminal"`
}

type openCmd struct {
	attachCmd
	overrides
	sessionFlags
}

// sessionFlags shape the claude a started session runs; open and new take
// them.
type sessionFlags struct {
	RC     bool   `long:"rc" description:"start claude with Remote Control, named after the session (overrides remote_control), and print its URL"`
	Prompt string `long:"prompt" value-name:"TEXT" description:"first prompt for claude when the session is started"`
	Model  string `long:"model" value-name:"NAME" description:"claude --model when the session is started"`
	Effort string `long:"effort" value-name:"LEVEL" description:"claude --effort when the session is started"`
}

// newCmd is open's flags minus --repo and --branch, which its arguments
// say instead.
type newCmd struct {
	hostOpt
	sessionFlags
	NoTerminal bool   `long:"no-terminal" description:"do not open or switch a terminal"`
	Session    string `long:"session" value-name:"NAME" description:"tmux session name (creation only)"`
	Wt         string `long:"wt" value-name:"PATH|NAME" description:"worktree location (creation only)"`
	Args       struct {
		What string `positional-arg-name:"repo|issue-url|name" required:"yes" description:"repository (alias, name in projects_path, path, . or URL; a missing one is cloned), issue or PR URL, or a branch name in the cwd's repository"`
		Name string `positional-arg-name:"name" description:"branch name; feature-N, the next free one, when omitted"`
	} `positional-args:"yes"`
}

// overrides are the creation-only flags: they decide what a new environment
// looks like and are reported as ignored when the target resolves to one
// that already exists.
type overrides struct {
	Branch  string `long:"branch" value-name:"NAME" description:"branch to check out or create (creation only)"`
	Session string `long:"session" value-name:"NAME" description:"tmux session name (creation only)"`
	Wt      string `long:"wt" value-name:"PATH|NAME" description:"worktree location (creation only)"`
}

type listCmd struct {
	hostOpt
	Long bool `short:"l" long:"long" description:"print the stacked form"`
	JSON bool `long:"json" description:"print a JSON array, one object per environment (-l has no effect)"`
}

type showCmd struct {
	hostOpt
	targetArg
}

type deleteCmd struct {
	hostOpt
	repoOpt
	Args struct {
		Target string `positional-arg-name:"target" description:"id, session, branch, or issue/PR/repository URL; the environment the cwd is in when omitted"`
	} `positional-args:"yes"`
	Force        bool `long:"force" description:"remove the worktree even if it has local changes"`
	DeleteBranch bool `long:"delete-branch" description:"also delete the branch"`
	KeepWorktree bool `long:"keep-worktree" description:"kill the session only"`
}

type gcCmd struct {
	hostOpt
	DryRun       bool `long:"dry-run" description:"only list what would be deleted"`
	DeleteBranch bool `long:"delete-branch" description:"also delete the branches"`
}

type versionCmd struct{}

// guide is everything the generated help cannot express: what a target may
// be, how the flags that need a paragraph behave, and where the config and
// state files live. It is printed after go-flags' own help for `we help`
// and `we --help`.
const guide = `
<target> is one of:
  id              7
  session name    trade-review_claude-file
  branch          review_claude-file
  issue URL       https://github.com/owner/repo/issues/59
  PR URL          https://github.com/owner/repo/pull/61
  repository URL  https://github.com/owner/repo
  plain name      feature-123 (open creates it as a branch)

A plain name and a branch are the same syntax: an existing environment on
that branch is found; otherwise open creates one there.

--repo <name|path> names the repository a plain-name/branch target belongs
to, for when you are not standing in it. A bare name is looked up in
projects_path; a value containing a separator or starting with ~ is a path
to the repository. A bare name that is an alias (see [aliases] below) means
its repository. Other target kinds carry their own repository, so it is
ignored there.

we new <repo|issue-url|name> [name] opens a fresh branch from a sentence:
  we new <issue URL> [name]  as open <issue URL>; a name is its --branch
  we new <repo> <name>       branch <name> in repo: an alias, a name in
                             projects_path, a path, . for the cwd's, or a
                             repository URL, cloned when it is not there
  we new <repo>              branch feature-N, the smallest N free there
  we new <name>              branch <name> in the cwd's repository
A lone argument is a repository only when it is one and not the cwd's own.
With default_owner set, <repo> <name> clones a bare repo name that is not
in projects_path from <default_owner>/<repo>; a lone name never clones.
new prints the reading it took (repo:, branch:) before open's output, then
finds or creates like open. we open <alias> stays the project home.

open and attach are one code path; attach never creates, so --branch,
--session and --wt are rejected there rather than silently ignored. On a
hit, open prints a note to stderr saying they were ignored.

--prompt <text> is claude's first prompt when open starts the session, on
creation or when repair restarts a missing one. A session that is already
running is left alone, and open says on stderr that --prompt was ignored.
--model <name> and --effort <level> work the same way: passed to claude
verbatim when open starts the session, reported as ignored otherwise. They
override the same flag in claude_cmd.

--rc on open and new also waits for Remote Control to come up in the
session and prints rc: <url> as the last line; after 2 minutes without it,
rc: timeout, the last screen lines on stderr, and a non-zero exit. When
claude stops on its trust dialog instead, rc: trust-dialog at once, the
way past it on stderr, and a non-zero exit.

--rc, --model and --effort are recorded with the environment and apply
again whenever open or attach recreates its session, after a reboot say;
flags passed on that open replace them. A recreated session continues the
conversation last run in its worktree (claude --continue), or starts fresh
when there is none. ls reads interrupted instead of none when the session
ended without claude exiting: a reboot, a crash, a killed tmux server.

--host <host> runs the same command over ssh (creation overrides passed
through) and, for open/attach, opens a local Ghostty attached to the
resulting session. The remote host needs we installed; its path is
remote_we.

Examples:
  we open https://github.com/owner/repo/issues/59
  we open feature-123 --repo trade
  we attach 7
  we ls -l
  we ls --json
  we new infra review --no-terminal --rc
  we delete 7 --delete-branch
  we delete                   (the environment the cwd is in)
  we gc --dry-run

delete without a target deletes the environment the cwd is in. Every
delete kills the session last, after the worktree and the record are
gone, so it can run inside the session it deletes.

gc deletes an environment once every PR linked to it is merged or closed
and its worktree is gone; one without a PR is never deleted. It asks gh
about each one and fails, deleting nothing, when gh cannot answer. ls marks
such rows done, and without gh simply does not.

Config (XDG): ~/.config/workenv/config.toml
  projects_path = "~/projects"   where repositories live / get cloned
  worktree_path = "{{ .repo_path }}/../{{ .repo }}.{{ .branch | sanitize }}"
  claude_cmd    = "claude"       command run in the first tmux window,
                                 with --name <session> appended
  remote_control = false         also append --remote-control <session>;
                                 --rc does it for one open
  remote_control_name = ""       name for --remote-control instead of the
                                 session, from {id} and {session}, e.g.
                                 "w{id}: {session}"
  trust_clones  = false          mark a repository open or new clones as
                                 trusted, so claude skips its trust dialog
  trust_owners  = ""             GitHub owners, separated by spaces: their
                                 repositories are marked trusted the same
                                 way before a session starts in them
  default_owner = ""             GitHub owner we new <name> <branch> clones
                                 a bare name from when it is not on disk
  remote_we     = "we"           we binary path on remote hosts
  [aliases]                      short repository names, last in the file:
  infra = "simple-dimple-infra"  --repo infra, we open infra, and session
                                 infra-<branch> for new environments
  [no_workers]                   repositories (name or alias) open and new
  claudestrophobic = "use /chat" create no environment in, with a hint

State (XDG): ~/.local/state/workenv/envs.json
`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "we:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	// Answered before the parser and before config.Load() on purpose: a
	// machine with an unparsable config must still be able to say which
	// version it has, and `brew test` runs the binary in a sandbox with no
	// config at all. The version command below is the same answer for
	// anyone who gets that far.
	if len(args) > 0 && (args[0] == "version" || args[0] == "--version") {
		fmt.Println(version)
		return nil
	}

	var opts options
	p := newParser(&opts)

	if len(args) == 0 || args[0] == "help" {
		writeHelp(p, os.Stdout)
		if len(args) == 0 {
			return errors.New("missing command")
		}
		return nil
	}

	rest, err := p.ParseArgs(args)
	if err != nil {
		var ferr *flags.Error
		if errors.As(err, &ferr) && ferr.Type == flags.ErrHelp {
			// -h/--help: go-flags renders the help for whichever command
			// it was asked on into the message. The guide only belongs
			// under the top-level one.
			fmt.Print(ferr.Message)
			if p.Active == nil {
				fmt.Print(guide)
			}
			return nil
		}
		return err
	}
	if len(rest) > 0 {
		return fmt.Errorf("unexpected argument %q", rest[0])
	}
	if p.Active == nil {
		return errors.New("missing command")
	}
	if p.Active.Name == "version" {
		fmt.Println(version)
		return nil
	}

	env, err := newEnv()
	if err != nil {
		return err
	}
	switch p.Active.Name {
	case "open":
		return runOpen(env, "open", opts.Open, false)
	case "new":
		return runNew(env, opts.New)
	case "attach":
		return runOpen(env, "attach", openCmd{attachCmd: opts.Attach}, true)
	case "list":
		return runList(env, opts.List)
	case "show":
		return runShow(env, opts.Show)
	case "delete":
		return runDelete(env, opts.Delete)
	case "gc":
		return runGC(env, opts.GC)
	}
	return fmt.Errorf("unknown command %q", p.Active.Name)
}

// newParser builds the parser over opts. Tests parse through it too, so
// what they assert is the same surface `we` itself presents.
func newParser(opts *options) *flags.Parser {
	p := flags.NewParser(opts, flags.HelpFlag|flags.PassDoubleDash)
	p.Name = "we"
	p.ShortDescription = "work environments over an id-keyed registry"
	return p
}

// writeHelp prints the generated help — synopsis, commands, aliases, flags
// — followed by the prose guide.
func writeHelp(p *flags.Parser, w io.Writer) {
	p.WriteHelp(w)
	fmt.Fprint(w, guide)
}

func newEnv() (*we.Env, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, fmt.Errorf("loading config: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	claudeConfig, err := claudecfg.Path()
	if err != nil {
		return nil, err
	}
	return &we.Env{
		Cfg:          cfg,
		R:            execx.Real{},
		GOOS:         runtime.GOOS,
		Cwd:          cwd,
		InsideTmux:   os.Getenv("TMUX") != "",
		StatePath:    state.DefaultPath(),
		ClaudeConfig: claudeConfig,
		RCTimeout:    120 * time.Second,
		RCInterval:   2 * time.Second,
	}, nil
}

// renderOptsFromEnv decides Color and Links from the environment: both true
// only when stdout is a character device and NO_COLOR is unset.
func renderOptsFromEnv() renderOpts {
	color := false
	if fi, err := os.Stdout.Stat(); err == nil {
		color = fi.Mode()&os.ModeCharDevice != 0
	}
	if os.Getenv("NO_COLOR") != "" {
		color = false
	}
	return renderOpts{Color: color, Links: color}
}

// runOpen serves both open (find or create) and attach (find only); the two
// differ in attachOnly and in attach arriving as a bare attachCmd, with
// open's own flags at their zero values.
func runOpen(env *we.Env, cmd string, c openCmd, attachOnly bool) error {
	raw := c.Args.Target
	tgt, err := target.Parse(raw)
	if err != nil {
		return err
	}

	if c.Host != "" {
		return openRemote(env, []string{cmd, raw}, c)
	}

	res, err := env.Open(we.OpenOptions{
		Target: tgt, Repo: c.Repo, Branch: c.Branch, Session: c.Session, Wt: c.Wt,
		AttachOnly: attachOnly, NoTerminal: c.NoTerminal, RemoteControl: c.RC, Prompt: c.Prompt,
		Model: c.Model, Effort: c.Effort,
	})
	if err != nil {
		return err
	}
	printOpenResult(res)
	if c.RC {
		return printRCURL(env, res.Session)
	}
	return nil
}

// runNew prints how it read its arguments, then opens like open does.
func runNew(env *we.Env, c newCmd) error {
	args := []string{c.Args.What}
	if c.Args.Name != "" {
		args = append(args, c.Args.Name)
	}
	if c.Host != "" {
		return openRemote(env, append([]string{"new"}, args...), openCmd{
			attachCmd:    attachCmd{hostOpt: c.hostOpt, NoTerminal: c.NoTerminal},
			overrides:    overrides{Session: c.Session, Wt: c.Wt},
			sessionFlags: c.sessionFlags,
		})
	}
	plan, err := env.PlanNew(args)
	if err != nil {
		return err
	}
	for _, line := range plan.Reading {
		fmt.Println(line)
	}
	res, err := env.New(plan, we.OpenOptions{
		Session: c.Session, Wt: c.Wt, NoTerminal: c.NoTerminal,
		RemoteControl: c.RC, Prompt: c.Prompt, Model: c.Model, Effort: c.Effort,
	})
	if err != nil {
		return err
	}
	printOpenResult(res)
	if c.RC {
		return printRCURL(env, res.Session)
	}
	return nil
}

// printRCURL waits for Remote Control in session and prints `rc: <url>` —
// or, with an error, `rc: trust-dialog` when claude stopped on its trust
// dialog, or `rc: timeout` with the last lines of the screen on stderr.
func printRCURL(env *we.Env, session string) error {
	url, screen, err := env.RemoteControlURL(session)
	switch {
	case errors.Is(err, we.ErrTrustDialog):
		fmt.Println("rc: trust-dialog")
		return err
	case err != nil:
		fmt.Println("rc: timeout")
		for _, line := range we.LastLines(screen, 8) {
			fmt.Fprintln(os.Stderr, line)
		}
		return err
	}
	fmt.Println("rc: " + url)
	return nil
}

// printOpenResult prints the human summary, then the machine-readable
// WE_SESSION= line the remote flow parses; a failed fetch of the base, a
// repository that could not be marked trusted, ignored creation overrides and
// ignored session flags (--model, --effort, --prompt) go to stderr, one
// line each, after everything else.
func printOpenResult(res we.OpenResult) {
	verb := "found"
	if res.Created {
		verb = "created"
	}
	fmt.Printf("%s environment %d\n", verb, res.ID)
	fmt.Printf("project:  %s\n", res.Project)
	fmt.Printf("branch:   %s\n", res.Branch)
	if res.Base.Ref != "" {
		fmt.Printf("base:     %s\n", strings.TrimSpace(res.Base.Ref+" "+res.Base.Commit))
	}
	fmt.Printf("worktree: %s\n", res.WorktreePath)
	fmt.Printf("session:  %s\n", res.Session)
	fmt.Printf("WE_SESSION=%s\n", res.Session)
	if res.Base.FetchErr != nil {
		reason, _, _ := strings.Cut(res.Base.FetchErr.Error(), "\n")
		fmt.Fprintf(os.Stderr, "we: could not fetch %s, branched from the local copy: %s\n", res.Base.Ref, reason)
	}
	if res.TrustErr != nil {
		fmt.Fprintf(os.Stderr, "we: could not mark %s trusted for claude: %v\n", res.RepoPath, res.TrustErr)
	}
	if len(res.IgnoredOverrides) > 0 {
		fmt.Fprintf(os.Stderr, "we: environment %d already exists; %s ignored\n",
			res.ID, strings.Join(res.IgnoredOverrides, ", "))
	}
	if len(res.SessionFlagsIgnored) > 0 {
		fmt.Fprintf(os.Stderr, "we: session %s is already running; %s ignored\n",
			res.Session, strings.Join(res.SessionFlagsIgnored, ", "))
	}
}

// openRemote runs open/attach/new on host over ssh — cmdArgs (the command
// and its positional arguments), --no-terminal, then
// whichever of --repo, --branch, --session, --wt, --rc, --model, --effort,
// --prompt were given, in that order — prints what it printed, and attaches
// a local terminal to the resulting session unless --no-terminal was
// requested locally too. ssh joins its arguments into one remote shell
// command, so model, effort and prompt are shell-quoted to arrive as single
// arguments.
//
// It uses OutputPassStderr rather than Output: stdout must be captured so
// the WE_SESSION= marker can be parsed out of it, but the remote's stderr
// — notably the "environment N already exists; ... ignored" note on a hit
// — has to reach the user directly. Output only surfaces stderr inside the
// error it returns, so on a successful (non-error) remote call that note
// would otherwise be silently dropped.
func openRemote(env *we.Env, cmdArgs []string, c openCmd) error {
	host, cmd := c.Host, cmdArgs[0]
	remote := append([]string{host, env.Cfg.RemoteWe}, cmdArgs...)
	remote = append(remote, "--no-terminal")
	if c.Repo != "" {
		remote = append(remote, "--repo", c.Repo)
	}
	if c.Branch != "" {
		remote = append(remote, "--branch", c.Branch)
	}
	if c.Session != "" {
		remote = append(remote, "--session", c.Session)
	}
	if c.Wt != "" {
		remote = append(remote, "--wt", c.Wt)
	}
	if c.RC {
		remote = append(remote, "--rc")
	}
	if c.Model != "" {
		remote = append(remote, "--model", execx.ShellQuote(c.Model))
	}
	if c.Effort != "" {
		remote = append(remote, "--effort", execx.ShellQuote(c.Effort))
	}
	if c.Prompt != "" {
		remote = append(remote, "--prompt", execx.ShellQuote(c.Prompt))
	}
	out, err := env.R.OutputPassStderr("", "ssh", remote...)
	if out != "" {
		fmt.Println(out)
	}
	if err != nil {
		return fmt.Errorf("remote %s on %s: %w", cmd, host, err)
	}
	sess := parseSessionMarker(out)
	if sess == "" {
		return fmt.Errorf("remote we did not report a session (is %q installed on %s?)", env.Cfg.RemoteWe, host)
	}
	if c.NoTerminal {
		fmt.Printf("attach with: ssh -t %s tmux attach-session -t %s\n", host, sess)
		return nil
	}
	return env.AttachRemote(host, sess)
}

// parseSessionMarker extracts the WE_SESSION=<session> line printOpenResult
// prints, from the captured output of a remote open/attach.
func parseSessionMarker(out string) string {
	for _, line := range strings.Split(out, "\n") {
		if s, ok := strings.CutPrefix(strings.TrimSpace(line), "WE_SESSION="); ok {
			return s
		}
	}
	return ""
}

func runList(env *we.Env, c listCmd) error {
	if c.Host != "" {
		remote := []string{c.Host, env.Cfg.RemoteWe, "ls"}
		if c.Long {
			remote = append(remote, "-l")
		}
		if c.JSON {
			remote = append(remote, "--json")
		}
		return env.R.Run("", "ssh", remote...)
	}
	items, err := env.List()
	if err != nil {
		return err
	}
	if c.JSON {
		return renderJSON(os.Stdout, items)
	}
	if len(items) == 0 {
		fmt.Println("no work environments")
		return nil
	}
	opts := renderOptsFromEnv()
	opts.Long = c.Long
	return renderList(os.Stdout, items, opts)
}

func runShow(env *we.Env, c showCmd) error {
	raw := c.Args.Target
	if c.Host != "" {
		return env.R.Run("", "ssh", c.Host, env.Cfg.RemoteWe, "show", raw)
	}
	tgt, err := target.Parse(raw)
	if err != nil {
		return err
	}
	it, err := env.Show(tgt, "")
	if err != nil {
		return err
	}
	return renderShow(os.Stdout, it, renderOptsFromEnv())
}

func runDelete(env *we.Env, c deleteCmd) error {
	raw := c.Args.Target
	if c.Host != "" {
		remote := []string{c.Host, env.Cfg.RemoteWe, "delete"}
		if raw != "" {
			remote = append(remote, raw)
		}
		if c.Repo != "" {
			remote = append(remote, "--repo", c.Repo)
		}
		if c.Force {
			remote = append(remote, "--force")
		}
		if c.DeleteBranch {
			remote = append(remote, "--delete-branch")
		}
		if c.KeepWorktree {
			remote = append(remote, "--keep-worktree")
		}
		return env.R.Run("", "ssh", remote...)
	}
	var tgt target.Target
	if raw != "" {
		var err error
		if tgt, err = target.Parse(raw); err != nil {
			return err
		}
	}
	id, session, err := env.Delete(tgt, c.Repo, we.DeleteOptions{
		Force:        c.Force,
		DeleteBranch: c.DeleteBranch,
		KeepWorktree: c.KeepWorktree,
	})
	if err != nil {
		return err
	}
	if id != 0 {
		fmt.Printf("deleted environment %d (session %s)\n", id, session)
	} else {
		fmt.Printf("killed stray session %s\n", session)
	}
	return nil
}

func runGC(env *we.Env, c gcCmd) error {
	if c.Host != "" {
		remote := []string{c.Host, env.Cfg.RemoteWe, "gc"}
		if c.DryRun {
			remote = append(remote, "--dry-run")
		}
		if c.DeleteBranch {
			remote = append(remote, "--delete-branch")
		}
		return env.R.Run("", "ssh", remote...)
	}
	retired, err := env.GC(we.GCOptions{DryRun: c.DryRun, DeleteBranch: c.DeleteBranch})
	verb := "deleted"
	if c.DryRun {
		verb = "would delete"
	}
	for _, r := range retired {
		fmt.Printf("%s environment %d (session %s)\n", verb, r.ID, r.Session)
	}
	if err != nil {
		return err
	}
	if len(retired) == 0 {
		fmt.Println("no finished environments")
	}
	return nil
}
