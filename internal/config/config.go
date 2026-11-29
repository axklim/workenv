// Package config loads workenv settings from the XDG config directory
// ($XDG_CONFIG_HOME/workenv/config.toml, defaulting to ~/.config). Only a
// line-based TOML subset is supported — key = "value" lines and the
// [aliases] and [no_workers] table headers — which is enough for every setting we has and
// needs no TOML library.
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"workenv/internal/naming"
	"workenv/internal/wtpath"
)

type Config struct {
	// ProjectsPath is where project repositories live (and get cloned to).
	ProjectsPath string
	// WorktreePath is a template for worktree placement, rendered per environment.
	// Defaults to wtpath.Default if not set.
	WorktreePath string
	// ClaudeCmd is the command started in the first tmux window.
	ClaudeCmd string
	// RemoteWe is the path of the we binary on remote hosts.
	RemoteWe string
	// RemoteControl also starts claude with --remote-control <session>.
	RemoteControl bool
	// RemoteControlName is the template of the name claude is given for
	// Remote Control, with {id} and {session} placeholders; empty means
	// the session name.
	RemoteControlName string
	// TrustClones pre-accepts claude's trust dialog for a repository open
	// or new clones.
	TrustClones bool
	// TrustOwners are the GitHub owners whose repositories have claude's
	// trust dialog pre-accepted before a session starts in them.
	TrustOwners []string
	// DefaultOwner is the GitHub owner `we new <name> <branch>` clones a
	// bare repository name from when it is not in ProjectsPath.
	DefaultOwner string
	// Aliases maps a short name to a repository name in ProjectsPath; the
	// alias is the project name of every environment created in it.
	Aliases map[string]string
	// NoWorkers maps a repository, by name or alias, to the hint given when
	// a work environment would be created in it.
	NoWorkers map[string]string
}

// NoWorkersFor reports whether the repository named repo takes no work
// environments, with the key it is listed under and its hint. The key may
// be the repository name or its alias.
func (c Config) NoWorkersFor(repo string) (key, hint string, ok bool) {
	for _, k := range []string{repo, c.AliasFor(repo)} {
		if hint, ok := c.NoWorkers[k]; ok {
			return k, hint, true
		}
	}
	return "", "", false
}

// RemoteControlNameFor renders RemoteControlName for environment id in
// session, or returns "" when no template is set.
func (c Config) RemoteControlNameFor(id int, session string) string {
	if c.RemoteControlName == "" {
		return ""
	}
	return strings.NewReplacer("{id}", strconv.Itoa(id), "{session}", session).Replace(c.RemoteControlName)
}

// TrustsOwner reports whether owner is listed in trust_owners. GitHub
// compares owner names without case.
func (c Config) TrustsOwner(owner string) bool {
	return slices.ContainsFunc(c.TrustOwners, func(o string) bool { return strings.EqualFold(o, owner) })
}

// AliasFor returns the alias of the repository named repo, or repo itself
// when it has none.
func (c Config) AliasFor(repo string) string {
	for alias, name := range c.Aliases {
		if name == repo {
			return alias
		}
	}
	return repo
}

// Path returns the config file location following XDG notation.
func Path() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "."
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "workenv", "config.toml")
}

// Load reads the config file if present; a missing file yields defaults.
func Load() (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, err
	}
	raw, err := os.ReadFile(Path())
	if err != nil {
		if os.IsNotExist(err) {
			return parse("", home)
		}
		return Config{}, err
	}
	return parse(string(raw), home)
}

func parse(raw, home string) (Config, error) {
	cfg := Config{
		ClaudeCmd:    "claude",
		RemoteWe:     "we",
		WorktreePath: wtpath.Default,
	}
	var projectsPath, worktreePathOverride, table string
	for i, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// As in TOML, a table header opens a table that runs to the next
		// header, so top-level keys must come before it.
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			table = strings.TrimSpace(line[1 : len(line)-1])
			if table != "aliases" && table != "no_workers" {
				return Config{}, fmt.Errorf("config line %d: unknown table [%s]", i+1, table)
			}
			continue
		}
		key, val, ok := strings.Cut(line, "=")
		if !ok {
			return Config{}, fmt.Errorf("config line %d: expected key = \"value\"", i+1)
		}
		key = strings.TrimSpace(key)
		val = strings.Trim(strings.TrimSpace(val), `"`)
		if table == "aliases" {
			if err := cfg.addAlias(key, val); err != nil {
				return Config{}, fmt.Errorf("config line %d: %w", i+1, err)
			}
			continue
		}
		if table == "no_workers" {
			if err := cfg.addNoWorkers(key, val); err != nil {
				return Config{}, fmt.Errorf("config line %d: %w", i+1, err)
			}
			continue
		}
		switch key {
		case "projects_path":
			projectsPath = val
		case "worktree_path":
			worktreePathOverride = val
		case "claude_cmd":
			cfg.ClaudeCmd = val
		case "remote_we":
			cfg.RemoteWe = val
		case "default_owner":
			if strings.ContainsAny(val, "/\\ ") {
				return Config{}, fmt.Errorf("config line %d: default_owner %q must be a GitHub user or organization", i+1, val)
			}
			cfg.DefaultOwner = val
		case "trust_owners":
			// Stricter than default_owner: space is the separator here, so
			// anything that is not a name would become a trusted owner.
			owners := strings.Fields(val)
			if slices.ContainsFunc(owners, func(o string) bool { return naming.Sanitize(o) != o }) {
				return Config{}, fmt.Errorf("config line %d: trust_owners %q must be GitHub users or organizations, separated by spaces", i+1, val)
			}
			cfg.TrustOwners = owners
		case "remote_control_name":
			if m := placeholder.FindAllString(val, -1); slices.ContainsFunc(m, func(p string) bool { return p != "{id}" && p != "{session}" }) {
				return Config{}, fmt.Errorf("config line %d: remote_control_name %q: only {id} and {session} can be used", i+1, val)
			}
			cfg.RemoteControlName = val
		case "remote_control", "trust_clones":
			b, err := parseBool(val)
			if err != nil {
				return Config{}, fmt.Errorf("config line %d: %s %w", i+1, key, err)
			}
			if key == "remote_control" {
				cfg.RemoteControl = b
			} else {
				cfg.TrustClones = b
			}
		case "projects_dir", "worktrees_dir":
			return Config{}, fmt.Errorf("config line %d: key %q is retired (use %q instead)", i+1, key, retiredKeyMap[key])
		default:
			return Config{}, fmt.Errorf("config line %d: unknown key %q", i+1, key)
		}
	}
	if projectsPath == "" {
		projectsPath = filepath.Join(home, "projects")
	}
	cfg.ProjectsPath = expandHome(projectsPath, home)
	if worktreePathOverride != "" {
		cfg.WorktreePath = worktreePathOverride
	}
	return cfg, nil
}

// addAlias records alias -> repo. The alias becomes a session prefix, so it
// keeps to TOML's bare-key characters, which are the ones session names
// keep; the value is a repository name, looked up in projects_path. One
// repository has at most one alias, so its project name is unambiguous.
func (c *Config) addAlias(alias, repo string) error {
	if alias == "" || naming.Sanitize(alias) != alias {
		return fmt.Errorf("alias %q: use letters, digits, - and _", alias)
	}
	if repo == "" || strings.ContainsAny(repo, "/\\") || strings.HasPrefix(repo, "~") {
		return fmt.Errorf("alias %s: %q must be a repository name in projects_path", alias, repo)
	}
	if _, dup := c.Aliases[alias]; dup {
		return fmt.Errorf("alias %s is defined twice", alias)
	}
	for other, name := range c.Aliases {
		if name == repo {
			return fmt.Errorf("aliases %s and %s both name %s", other, alias, repo)
		}
	}
	if c.Aliases == nil {
		c.Aliases = map[string]string{}
	}
	c.Aliases[alias] = repo
	return nil
}

// addNoWorkers records that repo, a repository name or alias, takes no work
// environments; hint may be empty.
func (c *Config) addNoWorkers(repo, hint string) error {
	if repo == "" || naming.Sanitize(repo) != repo {
		return fmt.Errorf("no_workers %q: use a repository name or alias", repo)
	}
	if _, dup := c.NoWorkers[repo]; dup {
		return fmt.Errorf("no_workers %s is defined twice", repo)
	}
	if c.NoWorkers == nil {
		c.NoWorkers = map[string]string{}
	}
	c.NoWorkers[repo] = hint
	return nil
}

func parseBool(val string) (bool, error) {
	switch val {
	case "true":
		return true, nil
	case "false":
		return false, nil
	}
	return false, fmt.Errorf("must be true or false, got %q", val)
}

var placeholder = regexp.MustCompile(`\{[^{}]*\}`)

var retiredKeyMap = map[string]string{
	"projects_dir":  "projects_path",
	"worktrees_dir": "worktree_path",
}

func expandHome(p, home string) string {
	if p == "~" {
		return home
	}
	if strings.HasPrefix(p, "~/") {
		return filepath.Join(home, p[2:])
	}
	return p
}
