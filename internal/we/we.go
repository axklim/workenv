// Package we orchestrates the work environment flows: open (find or create
// the project checkout, worktree and tmux session running claude, then
// surface it in a terminal), new (open on a fresh branch, see new.go),
// attach (find only), delete, gc and list.
//
// A work environment is a record in the state registry (package state)
// keyed by an integer id: its branch, tmux session and worktree path are
// stored, not derived, so nothing has to be encoded in names. GitHub issue
// and PR references are attached to the record as canonical URLs, which is
// how an issue URL and its linked PR URL resolve to the same environment.
// Git stays the truth for the branch: it is refreshed from the worktree
// whenever an environment is opened or listed, and the refreshed value is
// persisted back to the registry.
//
// Resolution order is always registry, then GitHub, then git worktrees
// (see resolve.go). open and attach share that one path and differ only in
// whether resolution may create a new environment when nothing is found.
package we

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"workenv/internal/config"
	"workenv/internal/execx"
	"workenv/internal/gh"
	"workenv/internal/gitx"
	"workenv/internal/naming"
	"workenv/internal/state"
	"workenv/internal/target"
	"workenv/internal/tmuxx"
	"workenv/internal/wtpath"
)

type Env struct {
	Cfg config.Config
	R   execx.Runner
	// GOOS controls terminal integration (Ghostty via `open` on darwin).
	GOOS string
	// Cwd is where we was invoked; a repository containing it is preferred
	// when resolving GitHub targets, and used to mark the current environment
	// in List.
	Cwd string
	// InsideTmux indicates we runs inside a tmux client already.
	InsideTmux bool
	// StatePath is the JSON registry of work environments.
	StatePath string
	// ClaudeConfig is claude's global config file (claudecfg.Path), where
	// a repository is marked trusted: one open or new clones when
	// Cfg.TrustClones, one of a Cfg.TrustOwners owner when a session starts.
	ClaudeConfig string

	// RCTimeout is how long RemoteControlURL waits for Remote Control to
	// come up, polling every RCInterval.
	RCTimeout, RCInterval time.Duration

	// trustErr is why the repository of this Open or New could not be
	// marked trusted; it is reported back, not fatal (OpenResult.TrustErr).
	trustErr error
}

// OpenOptions describes a target to find or create a work environment for.
// Branch, Session and Wt only take effect when a new environment is
// created; on a hit they are reported back as ignored (OpenResult.IgnoredOverrides).
type OpenOptions struct {
	Target target.Target
	Repo   string // --repo <name|path>: repository for a plain-name/branch target

	Branch, Session, Wt string // creation overrides

	// AttachOnly finds — through the registry, GitHub links and git
	// worktrees — but never creates, clones or fetches.
	AttachOnly bool
	NoTerminal bool
	// RemoteControl starts claude with Remote Control for this open,
	// whatever the config says. It only matters when the session is
	// started: a session that is already live keeps the claude it runs.
	// A session started with it records it, like Model and Effort.
	RemoteControl bool
	// Prompt is passed to claude as its first prompt when the session is
	// started; a session that is already live is reported back instead
	// (OpenResult.SessionFlagsIgnored).
	Prompt string
	// Model and Effort become claude's --model and --effort when the
	// session is started, replacing the recorded ones; like Prompt, a live
	// session reports them back.
	Model, Effort string
}

type OpenResult struct {
	ID                       int
	Project, Branch, Session string
	WorktreePath, RepoPath   string
	Created                  bool
	IgnoredOverrides         []string // e.g. ["--branch", "--wt"]
	SessionFlagsIgnored      []string // e.g. ["--model", "--prompt"]: the session was already live
	// Base is where a branch created by this open started; zero when no
	// branch was created.
	Base gitx.Base
	// TrustErr is why the repository could not be marked trusted for
	// claude, as trust_clones or trust_owners asked: the session starts on
	// claude's trust dialog.
	TrustErr error
}

type DeleteOptions struct {
	Force        bool // remove the worktree even if it has local changes
	DeleteBranch bool
	KeepWorktree bool
}

// Item is one row of `we ls` / the result of `we show`.
type Item struct {
	ID                       int
	Project, Branch, Session string
	SessionState             string // attached | detached | none
	PaneCommand              string // the first pane's command, "" without a session
	ClaudeRunning            bool
	WorktreePath, RepoPath   string
	Issues, PRs              []string
	Exists, Current          bool
	Done                     bool // finished: worktree missing, every PR merged or closed
	Interrupted              bool // no session, and claude never exited from the last one we started
	CreatedAt                time.Time
}

// GCOptions are gc's flags.
type GCOptions struct {
	DryRun       bool // report what would go, change nothing
	DeleteBranch bool
}

// Retired is one environment gc dropped, or would drop.
type Retired struct {
	ID      int
	Session string
}

func (e *Env) git() gitx.Git     { return gitx.Git{R: e.R} }
func (e *Env) tmux() tmuxx.Tmux  { return tmuxx.Tmux{R: e.R} }
func (e *Env) github() gh.Client { return gh.Client{R: e.R} }

// Open finds the work environment for the target — creating it unless
// opts.AttachOnly — repairs its worktree and tmux session, saves the
// registry and surfaces the session in a terminal.
func (e *Env) Open(opts OpenOptions) (OpenResult, error) {
	e.trustErr = nil
	return e.open(opts, func(st *state.Store) (*state.Env, bool, error) { return e.resolve(st, opts) })
}

// open is Open with the resolution step given: everything after it —
// repair, recording the launch flags, saving, the terminal — is shared.
func (e *Env) open(opts OpenOptions, resolve func(*state.Store) (*state.Env, bool, error)) (OpenResult, error) {
	st, err := state.Load(e.StatePath)
	if err != nil {
		return OpenResult{}, err
	}
	env, created, err := resolve(st)
	if err != nil {
		return OpenResult{}, err
	}
	l := launch{
		RemoteControl: opts.RemoteControl || env.RemoteControl || e.Cfg.RemoteControl,
		Model:         cmp.Or(opts.Model, env.Model), Effort: cmp.Or(opts.Effort, env.Effort),
		Prompt: opts.Prompt, Continue: !created,
	}
	base, started, err := e.repair(env, created, l)
	if err != nil {
		return OpenResult{}, err
	}
	if started {
		// The config's remote_control is not recorded: it still applies on
		// its own, and turning it off must reach every environment.
		env.RemoteControl = env.RemoteControl || opts.RemoteControl
		env.Model, env.Effort = l.Model, l.Effort
	}
	if err := st.Save(); err != nil {
		return OpenResult{}, err
	}
	var ignored, sessionIgnored []string
	if !created {
		ignored = ignoredOverrides(opts)
	}
	if !started {
		sessionIgnored = ignoredSessionFlags(opts)
	}
	if !opts.NoTerminal {
		if err := e.showInTerminal(env.TmuxSession); err != nil {
			return OpenResult{}, err
		}
	}
	return OpenResult{
		ID: env.ID, Project: env.Project, Branch: env.Branch, Session: env.TmuxSession,
		WorktreePath: env.WorktreePath, RepoPath: env.RepoPath, Created: created,
		IgnoredOverrides: ignored, SessionFlagsIgnored: sessionIgnored, Base: base,
		TrustErr: e.trustErr,
	}, nil
}

// ignoredOverrides names the creation overrides the caller passed, for
// reporting when they landed on a hit instead of a creation.
func ignoredOverrides(opts OpenOptions) []string {
	var out []string
	if opts.Branch != "" {
		out = append(out, "--branch")
	}
	if opts.Session != "" {
		out = append(out, "--session")
	}
	if opts.Wt != "" {
		out = append(out, "--wt")
	}
	return out
}

// ignoredSessionFlags names the flags that shape a started claude the
// caller passed, for reporting when the session was already live. --rc is
// left out: it says nothing on a live session.
func ignoredSessionFlags(opts OpenOptions) []string {
	var out []string
	if opts.Model != "" {
		out = append(out, "--model")
	}
	if opts.Effort != "" {
		out = append(out, "--effort")
	}
	if opts.Prompt != "" {
		out = append(out, "--prompt")
	}
	return out
}

// create records a new environment for sp: project and session are derived
// (or taken from opts), the worktree location is decided (override,
// adoption, or the placement template), the two are checked against the
// registry for collisions, the branch is prepared for fork/same-repo PRs,
// and the record is added — but not yet materialised on disk or in tmux;
// that is repair's job, run uniformly for a hit and a fresh creation alike.
func (e *Env) create(st *state.Store, opts OpenOptions, sp spec, existingPath string) (*state.Env, error) {
	// The alias names the environment; placement keeps the repository name.
	repoName := e.git().ProjectName(sp.repoPath)
	if err := e.refuseNoWorkers(repoName); err != nil {
		return nil, err
	}
	project := e.Cfg.AliasFor(repoName)

	session := naming.Sanitize(opts.Session)
	if session == "" {
		session = naming.SessionName(project, sp.branch)
	}
	if other := st.BySession(session); other != nil {
		return nil, fmt.Errorf("tmux session %q already belongs to environment %d; pass --session", session, other.ID)
	}

	wtPath, err := e.worktreePath(sp, repoName, opts.Wt, existingPath)
	if err != nil {
		return nil, err
	}
	if other := st.ByWorktree(wtPath); other != nil {
		return nil, fmt.Errorf("worktree %q already belongs to environment %d; pass --wt", wtPath, other.ID)
	}

	switch {
	case sp.forkPR > 0:
		if err := e.git().FetchPRBranch(sp.repoPath, sp.forkPR, sp.branch); err != nil {
			return nil, err
		}
	case sp.fetch:
		if err := e.git().EnsureOriginBranch(sp.repoPath, sp.branch); err != nil {
			return nil, err
		}
	}

	env := &state.Env{
		Project: project, Branch: sp.branch, TmuxSession: session,
		WorktreePath: wtPath, RepoPath: sp.repoPath, CreatedAt: time.Now().UTC(),
	}
	st.Link(env, sp.issues, sp.prs)
	st.Add(env)
	return env, nil
}

// worktreePath decides where a new (or freshly adopted) environment's
// worktree lives: an explicit --wt wins outright — verbatim (expanded,
// resolved against the repository and cleaned) when it looks like a path,
// otherwise substituted for the branch when rendering the placement
// template; absent an override, a worktree already checked out on the
// branch (existingPath) is adopted; otherwise the template is rendered
// against the real branch.
//
// A branch can only be checked out in one worktree, so when both an
// override and an existing checkout are present and they disagree, --wt is
// asking git to check the same branch out a second time — which `git
// worktree add` refuses with a confusing "already checked out at ..."
// error. That case is caught here instead, before create ever calls git.
func (e *Env) worktreePath(sp spec, project, override, existingPath string) (string, error) {
	if override == "" {
		if existingPath != "" {
			return existingPath, nil
		}
		return e.renderPlacement(sp, project, sp.branch)
	}
	wtPath, err := e.overriddenWtPath(sp, project, override)
	if err != nil {
		return "", err
	}
	if existingPath != "" && wtPath != existingPath {
		return "", fmt.Errorf("branch %q is already checked out at %s; --wt cannot check it out a second time", sp.branch, existingPath)
	}
	return wtPath, nil
}

// overriddenWtPath resolves a non-empty --wt: verbatim (expanded, resolved
// against the repository and cleaned) when it looks like a path, otherwise
// substituted for the branch when rendering the placement template.
func (e *Env) overriddenWtPath(sp spec, project, override string) (string, error) {
	if strings.ContainsAny(override, "/\\") || strings.HasPrefix(override, "~") {
		return resolveWtPath(override, sp.repoPath), nil
	}
	return e.renderPlacement(sp, project, override)
}

// resolveWtPath turns a verbatim --wt value into an absolute, clean path:
// ~ expands, a still-relative value resolves against the repository (the
// same base wtpath.Render uses), and the result is cleaned — so it matches
// exactly what git and a later os.Stat/ByWorktree lookup will see, a
// trailing slash included.
func resolveWtPath(override, repoPath string) string {
	p := expandHome(override)
	if !filepath.IsAbs(p) {
		p = filepath.Join(repoPath, p)
	}
	return filepath.Clean(p)
}

func (e *Env) renderPlacement(sp spec, project, branch string) (string, error) {
	return wtpath.Render(e.Cfg.WorktreePath, wtpath.Vars{
		RepoPath: sp.repoPath, Repo: repoBase(sp.repoPath), Project: project, Alias: e.Cfg.AliasFor(project),
		Owner: sp.owner, Branch: branch,
	})
}

// repair makes sure env's worktree directory and tmux session exist —
// creating them when missing exactly like it would to bring a stale
// environment back after a reboot or a deleted directory — and refreshes
// its branch from git, the truth for it. It runs for a hit as much as for
// a fresh creation: create only records where things should be, this is
// what actually materialises them. created selects which of the two
// Adoption refusal messages repairSession gives on a session-name conflict:
// --session still helps on a fresh creation, but cannot on a hit.
// remoteControl and prompt shape the claude a session it starts runs;
// started reports whether it started one, base where a branch it created
// started.
func (e *Env) repair(env *state.Env, created bool, l launch) (base gitx.Base, started bool, err error) {
	base, err = e.repairWorktree(env)
	if err != nil {
		return gitx.Base{}, false, err
	}
	started, err = e.repairSession(env, created, l)
	if err != nil {
		return gitx.Base{}, false, err
	}
	if b := e.git().CurrentBranch(env.WorktreePath); b != "" {
		env.Branch = b
	}
	return base, started, nil
}

// repairWorktree re-adds env's worktree when its directory is missing. When
// the directory is present it must actually be a git checkout — a stray
// directory left at the recorded path (by hand, or by whatever removed the
// real worktree) is not one, and starting a session there instead of a
// checkout would be worse than the missing-directory case repair exists to
// fix.
func (e *Env) repairWorktree(env *state.Env) (gitx.Base, error) {
	if _, err := os.Stat(env.WorktreePath); err == nil {
		if e.git().CurrentBranch(env.WorktreePath) == "" {
			return gitx.Base{}, fmt.Errorf("%s exists but is not a git checkout", env.WorktreePath)
		}
		return gitx.Base{}, nil
	}
	if err := e.git().Prune(env.RepoPath); err != nil {
		return gitx.Base{}, err
	}
	return e.git().AddWorktree(env.RepoPath, env.WorktreePath, env.Branch)
}

// repairSession creates and tags the session when it is missing. A session
// that is already live is reused only when it carries the @workenv tag —
// otherwise it belongs to someone else, and we must not touch it. The
// refusal differs by case (see the design doc's Adoption paragraph):
// creating a new environment, --session picks another name and genuinely
// helps; for an environment that already exists, --session cannot change
// anything (it is a creation-only override, ignored on a hit), so the
// message instead points at the conflicting session itself.
func (e *Env) repairSession(env *state.Env, created bool, l launch) (started bool, err error) {
	if e.tmux().Has(env.TmuxSession) {
		if !e.tmux().IsWorkenv(env.TmuxSession) {
			if created {
				return false, fmt.Errorf("tmux session %q already exists and is not a workenv session; pass --session", env.TmuxSession)
			}
			return false, fmt.Errorf("tmux session %q (environment %d) is taken by a session we does not own; rename or kill it, or run `we delete %d`", env.TmuxSession, env.ID, env.ID)
		}
		return false, nil
	}
	e.trustOwner(env.RepoPath)
	if err := e.tmux().New(env.TmuxSession, env.WorktreePath, env.ID); err != nil {
		return false, err
	}
	marker := e.runningMarker(env.ID)
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		return false, err
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		return false, err
	}
	l.RemoteControlName = e.Cfg.RemoteControlNameFor(env.ID, naming.Sanitize(env.TmuxSession))
	cmd := claudeCommand(e.Cfg.ClaudeCmd, env.TmuxSession, l) + "; rm -f " + execx.ShellQuote(marker)
	return true, e.tmux().RunInFirstWindow(env.TmuxSession, cmd)
}

// trustOwner pre-accepts claude's trust dialog for repoPath when its origin
// is a github.com repository of a trust_owners owner. It runs before every
// session start, so a repository that was on disk already is covered too.
func (e *Env) trustOwner(repoPath string) {
	if len(e.Cfg.TrustOwners) == 0 {
		return
	}
	if owner, _, ok := e.git().OriginGitHubRepo(repoPath); ok && e.Cfg.TrustsOwner(owner) {
		e.trustErr = e.trust(repoPath)
	}
}

// runningMarker is the file that exists from the moment repair starts
// claude in env id's session until claude exits: the command typed into
// the first window removes it. A reboot, a crash or a killed tmux server
// ends the session without running that, which is how List tells an
// interrupted environment from a finished one.
func (e *Env) runningMarker(id int) string {
	return filepath.Join(filepath.Dir(e.StatePath), "running", strconv.Itoa(id))
}

// launch is what shapes claude when repair starts the session.
type launch struct {
	RemoteControl bool
	// RemoteControlName is the remote_control_name rendered for the
	// environment; empty means the session name.
	RemoteControlName string
	Model, Effort     string
	Prompt            string
	// Continue resumes the conversation last run in the worktree: the
	// environment has had a session before.
	Continue bool
}

// claudeCommand is cmd with --name <session> appended and, when Remote
// Control is on, --remote-control <session> as well, so the name claude
// shows and the name it is reachable under both match the tmux session; a
// cmd that already passes either flag keeps its own value for it. A
// non-empty RemoteControlName replaces the session in --remote-control,
// shell-quoted. A
// non-empty model or effort is appended shell-quoted as --model / --effort,
// replacing cmd's own: it was asked for this one environment. A non-empty
// prompt goes last, shell-quoted, as claude's positional prompt.
//
// With Continue, claude is started with --continue, and the same command
// without it follows after ||: claude --continue exits with an error when
// the directory has no conversation to continue. A cmd that passes
// --continue or --resume itself is left to it.
func claudeCommand(cmd, session string, l launch) string {
	name := naming.Sanitize(session)
	if !hasFlag(cmd, "-n", "--name") {
		cmd += " --name " + name
	}
	if l.RemoteControl && !hasFlag(cmd, "--remote-control") {
		rc := name
		if l.RemoteControlName != "" {
			rc = execx.ShellQuote(l.RemoteControlName)
		}
		cmd += " --remote-control " + rc
	}
	if l.Model != "" {
		cmd = withoutFlag(cmd, "--model") + " --model " + execx.ShellQuote(l.Model)
	}
	if l.Effort != "" {
		cmd = withoutFlag(cmd, "--effort") + " --effort " + execx.ShellQuote(l.Effort)
	}
	prompt := ""
	if l.Prompt != "" {
		prompt = " " + execx.ShellQuote(l.Prompt)
	}
	if l.Continue && !hasFlag(cmd, "-c", "--continue", "-r", "--resume") {
		return cmd + " --continue" + prompt + " || " + cmd + prompt
	}
	return cmd + prompt
}

// hasFlag reports whether cmd passes any of flags, as its own word or in
// --flag=value form.
func hasFlag(cmd string, flags ...string) bool {
	for _, f := range strings.Fields(cmd) {
		for _, want := range flags {
			if f == want || strings.HasPrefix(f, want+"=") {
				return true
			}
		}
	}
	return false
}

// withoutFlag is cmd without flag and its value, in either --flag value or
// --flag=value form. A cmd that does not pass flag is returned unchanged.
func withoutFlag(cmd, flag string) string {
	if !hasFlag(cmd, flag) {
		return cmd
	}
	words := strings.Fields(cmd)
	var out []string
	for i := 0; i < len(words); i++ {
		switch {
		case words[i] == flag:
			i++ // skip its value
		case strings.HasPrefix(words[i], flag+"="):
		default:
			out = append(out, words[i])
		}
	}
	return strings.Join(out, " ")
}

func (e *Env) showInTerminal(session string) error {
	if e.InsideTmux {
		return e.tmux().SwitchClient(session)
	}
	if e.tmux().HasClients(session) {
		return e.focusTerminal()
	}
	return e.openTerminal("tmux", "attach-session", "-t", session)
}

func (e *Env) focusTerminal() error {
	if e.GOOS == "darwin" {
		return e.R.Run("", "open", "-a", "Ghostty")
	}
	return nil // no portable focus mechanism; the session is attachable manually
}

// openTerminal opens a new Ghostty window running argv.
func (e *Env) openTerminal(argv ...string) error {
	if e.GOOS == "darwin" {
		args := append([]string{"-na", "Ghostty", "--args", "-e"}, argv...)
		return e.R.Run("", "open", args...)
	}
	return e.R.Run("", "ghostty", append([]string{"-e"}, argv...)...)
}

// AttachRemote opens a local terminal attached (over ssh) to a session on a
// remote host.
func (e *Env) AttachRemote(host, session string) error {
	return e.openTerminal("ssh", "-t", host, "tmux", "attach-session", "-t", session)
}

// Delete tears down the environment t names — the one the cwd is in when t
// is the zero Target. The session is killed last, after the worktree and
// the record are gone: delete may run inside that very session, and dies
// with it.
func (e *Env) Delete(t target.Target, repo string, opts DeleteOptions) (id int, session string, err error) {
	st, err := state.Load(e.StatePath)
	if err != nil {
		return 0, "", err
	}
	var env *state.Env
	if t == (target.Target{}) {
		if env = e.current(st); env == nil {
			return 0, "", fmt.Errorf("%s is not inside a work environment; pass a target", e.Cwd)
		}
	} else {
		env, err = e.lookupRegistry(st, t, repo)
		if err != nil {
			return 0, "", err
		}
	}
	if env == nil {
		killed, err := e.killStray(t)
		if err != nil {
			return 0, "", err
		}
		return 0, killed, nil
	}
	if !opts.KeepWorktree {
		if err := e.teardown(env, opts); err != nil {
			return 0, "", err
		}
		st.Remove(env.ID)
		if err := st.Save(); err != nil {
			return 0, "", err
		}
	}
	return env.ID, env.TmuxSession, e.stopSession(env)
}

// current is the environment whose worktree contains the cwd — the one ls
// marks — or nil. A worktree nested inside another's is the more specific
// answer, so the longest path wins.
func (e *Env) current(st *state.Store) *state.Env {
	var cur *state.Env
	for _, env := range st.Envs {
		if within(env.WorktreePath, e.Cwd) && (cur == nil || len(env.WorktreePath) > len(cur.WorktreePath)) {
			cur = env
		}
	}
	return cur
}

// stopSession kills env's session when it is ours, and removes its running
// marker either way: a session stopped on purpose was not interrupted.
func (e *Env) stopSession(env *state.Env) error {
	_ = os.Remove(e.runningMarker(env.ID))
	if !e.tmux().Has(env.TmuxSession) {
		return nil
	}
	if !e.tmux().IsWorkenv(env.TmuxSession) {
		// Someone else's session, not ours to touch (see Adoption in the
		// design doc).
		fmt.Fprintf(os.Stderr, "we: tmux session %q is not a workenv session; leaving it running\n", env.TmuxSession)
		return nil
	}
	return e.tmux().Kill(env.TmuxSession)
}

// teardown is delete without the registry and the session: it removes
// env's worktree and optionally its branch.
func (e *Env) teardown(env *state.Env, opts DeleteOptions) error {
	if env.WorktreePath == env.RepoPath {
		// The main working tree: git refuses to remove it (even with
		// --force) and removing its branch would leave the repository
		// without a checked-out HEAD, so both steps are skipped.
		fmt.Fprintf(os.Stderr, "we: %s is the repository's main working tree; leaving it and its branch in place\n", env.WorktreePath)
		return nil
	}
	if _, err := os.Stat(env.WorktreePath); err == nil {
		if err := e.git().RemoveWorktree(env.RepoPath, env.WorktreePath, opts.Force); err != nil {
			return err
		}
	} else {
		// Directory already gone: just let git forget it.
		_ = e.git().Prune(env.RepoPath)
	}
	if opts.DeleteBranch && env.Branch != "" {
		return e.git().DeleteBranch(env.RepoPath, env.Branch)
	}
	return nil
}

// killStray is delete's last resort for a target that is not in the
// registry: a live @workenv-tagged tmux session by that name — a lost or
// hand-edited registry — still gets killed, and its name reported back so
// the caller has something to print. Anything else is unknown.
func (e *Env) killStray(t target.Target) (string, error) {
	if t.Kind == target.KindName && e.tmux().Has(t.Name) && e.tmux().IsWorkenv(t.Name) {
		return t.Name, e.tmux().Kill(t.Name)
	}
	return "", notFoundInRegistry(t)
}

// notFoundInRegistry is delete's and show's "nothing matched" message.
func notFoundInRegistry(t target.Target) error {
	return fmt.Errorf("no work environment for %s", t.String())
}

// Show resolves like Delete — the registry and local git only — and reports the same
// Item List would for that environment.
func (e *Env) Show(t target.Target, repo string) (Item, error) {
	st, err := state.Load(e.StatePath)
	if err != nil {
		return Item{}, err
	}
	env, err := e.lookupRegistry(st, t, repo)
	if err != nil {
		return Item{}, err
	}
	if env == nil {
		return Item{}, notFoundInRegistry(t)
	}
	sessions, err := e.tmux().List()
	if err != nil {
		return Item{}, err
	}
	item, _ := e.toItem(env, sessions)
	items := []Item{item}
	e.markDone(items)
	return items[0], nil
}

func (e *Env) List() ([]Item, error) {
	st, err := state.Load(e.StatePath)
	if err != nil {
		return nil, err
	}
	sessions, err := e.tmux().List()
	if err != nil {
		return nil, err
	}
	items := make([]Item, 0, len(st.Envs))
	changed := false
	for _, env := range st.Envs {
		item, refreshed := e.toItem(env, sessions)
		items = append(items, item)
		changed = changed || refreshed
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	e.markDone(items)
	if changed {
		if err := st.Save(); err != nil {
			return nil, err
		}
	}
	return items, nil
}

// toItem builds env's Item, refreshing its branch from the worktree when
// one exists. The bool reports whether that refresh actually changed the
// stored branch, so List can Save once at the end rather than per item;
// Show ignores it, since a single lookup that is not being saved has
// nothing to batch.
func (e *Env) toItem(env *state.Env, sessions []tmuxx.Session) (Item, bool) {
	item := Item{
		ID: env.ID, Project: env.Project, Branch: env.Branch, Session: env.TmuxSession,
		WorktreePath: env.WorktreePath, RepoPath: env.RepoPath,
		Issues: env.Issues, PRs: env.PRs, CreatedAt: env.CreatedAt,
		SessionState: "none",
	}
	for _, s := range sessions {
		if s.Name == env.TmuxSession {
			item.SessionState = "detached"
			if s.Attached {
				item.SessionState = "attached"
			}
			item.PaneCommand = s.Command
			item.ClaudeRunning = claudeRunning(s.Command)
			break
		}
	}
	if item.SessionState == "none" {
		_, err := os.Stat(e.runningMarker(env.ID))
		item.Interrupted = err == nil
	}
	changed := false
	if _, err := os.Stat(env.WorktreePath); err == nil {
		item.Exists = true
		if b := e.git().CurrentBranch(env.WorktreePath); b != "" && b != env.Branch {
			env.Branch = b
			changed = true
		}
		item.Branch = env.Branch
	}
	item.Current = within(env.WorktreePath, e.Cwd)
	return item, changed
}

// markDone sets Done on the items whose environment is finished. ls must
// work without GitHub, so a gh failure leaves the item not done, and stops
// the lookups for the rest: offline, each one would only fail again.
func (e *Env) markDone(items []Item) {
	for i := range items {
		if items[i].Exists || len(items[i].PRs) == 0 {
			continue
		}
		done, err := e.prsFinished(items[i].PRs)
		if err != nil {
			return
		}
		items[i].Done = done
	}
}

// GC drops every finished environment: its worktree is missing and every
// linked PR is merged or closed. Environments without a PR are never
// finished. GitHub is asked about all candidates before anything is
// touched, so a gh failure deletes nothing.
func (e *Env) GC(opts GCOptions) ([]Retired, error) {
	st, err := state.Load(e.StatePath)
	if err != nil {
		return nil, err
	}
	var finished []*state.Env
	for _, env := range st.Envs {
		if len(env.PRs) == 0 {
			continue
		}
		if _, err := os.Stat(env.WorktreePath); err == nil {
			continue
		}
		done, err := e.prsFinished(env.PRs)
		if err != nil {
			return nil, fmt.Errorf("checking the PRs of environment %d: %w", env.ID, err)
		}
		if done {
			finished = append(finished, env)
		}
	}
	retired := make([]Retired, 0, len(finished))
	if opts.DryRun {
		for _, env := range finished {
			retired = append(retired, Retired{ID: env.ID, Session: env.TmuxSession})
		}
		return retired, nil
	}
	var terr error
	var removed []*state.Env
	for _, env := range finished {
		if terr = e.teardown(env, DeleteOptions{DeleteBranch: opts.DeleteBranch}); terr != nil {
			terr = fmt.Errorf("environment %d: %w", env.ID, terr)
			break
		}
		st.Remove(env.ID)
		removed = append(removed, env)
		retired = append(retired, Retired{ID: env.ID, Session: env.TmuxSession})
	}
	if len(retired) > 0 {
		if err := st.Save(); err != nil {
			return nil, err
		}
	}
	// Sessions go last, as in Delete: gc may run in one of them.
	for _, env := range removed {
		if err := e.stopSession(env); err != nil && terr == nil {
			terr = fmt.Errorf("environment %d: %w", env.ID, err)
		}
	}
	return retired, terr
}

// prsFinished reports whether every PR in prs is merged or closed, asking
// gh once per PR and stopping at the first open one.
func (e *Env) prsFinished(prs []string) (bool, error) {
	for _, u := range prs {
		t, err := target.Parse(u)
		if err != nil {
			return false, err
		}
		if t.Kind != target.KindPR {
			return false, fmt.Errorf("%s is not a pull request URL", u)
		}
		s, err := e.github().PRState(t.Owner, t.Repo, t.Number)
		if err != nil {
			return false, err
		}
		if s != "MERGED" && s != "CLOSED" {
			return false, nil
		}
	}
	return true, nil
}

// claudeRunning reports whether the first pane still runs claude. claude
// from the native installer is named after its version (2.1.295), so the
// test is "not a shell" rather than "is claude": the pane drops back to its
// shell once claude exits.
func claudeRunning(command string) bool {
	switch strings.TrimPrefix(command, "-") {
	case "", "zsh", "bash", "sh", "fish", "login":
		return false
	}
	return true
}

// within reports whether child is parent itself or somewhere inside it.
func within(parent, child string) bool {
	if parent == "" || child == "" {
		return false
	}
	parent, child = filepath.Clean(parent), filepath.Clean(child)
	if parent == child {
		return true
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// repoBase is the .repo placement variable: the repository directory's
// basename, without any bare ".git" suffix.
func repoBase(repoPath string) string {
	return strings.TrimSuffix(filepath.Base(repoPath), ".git")
}

// expandHome expands a leading ~ or ~/ to the home directory; anything else
// is returned unchanged.
func expandHome(p string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}
