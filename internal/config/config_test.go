package config

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"workenv/internal/wtpath"
)

func TestDefaults(t *testing.T) {
	home := t.TempDir()
	cfg, err := parse("", home)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if want := filepath.Join(home, "projects"); cfg.ProjectsPath != want {
		t.Errorf("ProjectsPath = %q, want %q", cfg.ProjectsPath, want)
	}
	if cfg.WorktreePath != wtpath.Default {
		t.Errorf("WorktreePath = %q, want %q (default template)", cfg.WorktreePath, wtpath.Default)
	}
	if cfg.ClaudeCmd != "claude" {
		t.Errorf("ClaudeCmd = %q, want claude", cfg.ClaudeCmd)
	}
	if cfg.RemoteWe != "we" {
		t.Errorf("RemoteWe = %q, want we", cfg.RemoteWe)
	}
	if cfg.RemoteControl {
		t.Error("RemoteControl = true, want false by default")
	}
	if cfg.TrustClones {
		t.Error("TrustClones = true, want false by default")
	}
	if len(cfg.TrustOwners) != 0 || cfg.TrustsOwner("") {
		t.Errorf("TrustOwners = %q, want none by default", cfg.TrustOwners)
	}
}

func TestParseOverrides(t *testing.T) {
	home := "/home/u"
	raw := `
# comment
projects_path = "~/src"
worktree_path = "~/worktrees/{{ .project }}/{{ .branch | sanitize }}"
claude_cmd = "claude --dangerously-skip-permissions"
remote_we = "/usr/local/bin/we"
remote_control = true
trust_clones = true
default_owner = "axklim"
`
	cfg, err := parse(raw, home)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if cfg.ProjectsPath != "/home/u/src" {
		t.Errorf("ProjectsPath = %q, want /home/u/src (tilde expanded)", cfg.ProjectsPath)
	}
	if cfg.WorktreePath != "~/worktrees/{{ .project }}/{{ .branch | sanitize }}" {
		t.Errorf("WorktreePath = %q, want verbatim template (no tilde expansion)", cfg.WorktreePath)
	}
	if cfg.ClaudeCmd != "claude --dangerously-skip-permissions" {
		t.Errorf("ClaudeCmd = %q", cfg.ClaudeCmd)
	}
	if cfg.RemoteWe != "/usr/local/bin/we" {
		t.Errorf("RemoteWe = %q", cfg.RemoteWe)
	}
	if !cfg.RemoteControl {
		t.Error("RemoteControl = false, want true")
	}
	if !cfg.TrustClones {
		t.Error("TrustClones = false, want true")
	}
	if cfg.DefaultOwner != "axklim" {
		t.Errorf("DefaultOwner = %q, want axklim", cfg.DefaultOwner)
	}
}

func TestParseRejectsBadDefaultOwner(t *testing.T) {
	if cfg, err := parse(`default_owner = ""`, "/home/u"); err != nil || cfg.DefaultOwner != "" {
		t.Errorf(`parse(default_owner = "") = %q, %v; want unset`, cfg.DefaultOwner, err)
	}
	for _, raw := range []string{`default_owner = "axklim/workenv"`, `default_owner = "a b"`} {
		if _, err := parse(raw, "/home/u"); err == nil || !strings.Contains(err.Error(), "default_owner") {
			t.Errorf("parse(%q) error = %v, want a default_owner error", raw, err)
		}
	}
}

// TestParseTrustOwners: one string of owners separated by spaces, matched
// without case. Anything that is not a plain owner name is a config error:
// a trailing comment or a TOML array must not turn its words into trusted
// owners.
func TestParseTrustOwners(t *testing.T) {
	cfg, err := parse(`trust_owners = "axklim  Other-Org"`, "/home/u")
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if !slices.Equal(cfg.TrustOwners, []string{"axklim", "Other-Org"}) {
		t.Errorf("TrustOwners = %q, want axklim and Other-Org", cfg.TrustOwners)
	}
	for owner, want := range map[string]bool{
		"axklim": true, "AxKlim": true, "other-org": true,
		"axkli": false, "axklim2": false, "other": false, "": false,
	} {
		if got := cfg.TrustsOwner(owner); got != want {
			t.Errorf("TrustsOwner(%q) = %v, want %v", owner, got, want)
		}
	}
	if cfg, err := parse(`trust_owners = ""`, "/home/u"); err != nil || len(cfg.TrustOwners) != 0 {
		t.Errorf(`parse(trust_owners = "") = %q, %v; want unset`, cfg.TrustOwners, err)
	}
	for _, raw := range []string{
		`trust_owners = "axklim/workenv"`,
		`trust_owners = "axklim, other-org"`,
		`trust_owners = ["axklim", "other-org"]`,
		`trust_owners = "axklim" # and friends`,
		`trust_owners = "*"`,
	} {
		if _, err := parse(raw, "/home/u"); err == nil || !strings.Contains(err.Error(), "trust_owners") {
			t.Errorf("parse(%q) error = %v, want a trust_owners error", raw, err)
		}
	}
}

// TestParseRemoteControlIsBoolean pins the value syntax: TOML booleans are
// bare true/false, and anything else is a config error rather than a silent
// false — a typo must not quietly turn Remote Control off.
func TestParseRemoteControlIsBoolean(t *testing.T) {
	for _, raw := range []string{`remote_control = false`, `remote_control = "false"`} {
		cfg, err := parse(raw, "/home/u")
		if err != nil {
			t.Errorf("parse(%q): %v", raw, err)
		} else if cfg.RemoteControl {
			t.Errorf("parse(%q): RemoteControl = true, want false", raw)
		}
	}
	for _, raw := range []string{`remote_control = yes`, `remote_control = 1`, `remote_control = ""`, `trust_clones = yes`} {
		if _, err := parse(raw, "/home/u"); err == nil {
			t.Errorf("parse(%q): expected error for a non-boolean value, got nil", raw)
		}
	}
}

// TestParseRemoteControlName: the template takes {id} and {session}; an
// unknown placeholder is a config error, not a literal in every name.
func TestParseRemoteControlName(t *testing.T) {
	cfg, err := parse(`remote_control_name = "w{id}: {session}"`, "/home/u")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.RemoteControlNameFor(42, "proj-x"); got != "w42: proj-x" {
		t.Errorf("RemoteControlNameFor = %q, want %q", got, "w42: proj-x")
	}
	if got := (Config{}).RemoteControlNameFor(42, "proj-x"); got != "" {
		t.Errorf("RemoteControlNameFor without a template = %q, want empty", got)
	}
	for _, raw := range []string{`remote_control_name = "w{ID}"`, `remote_control_name = "{branch}"`} {
		if _, err := parse(raw, "/home/u"); err == nil || !strings.Contains(err.Error(), "remote_control_name") {
			t.Errorf("parse(%q) error = %v, want a remote_control_name error", raw, err)
		}
	}
}

func TestEmptyPathsFallBackToDefaults(t *testing.T) {
	home := "/home/u"
	raw := `
projects_path = ""
worktree_path = ""
`
	cfg, err := parse(raw, home)
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if want := filepath.Join(home, "projects"); cfg.ProjectsPath != want {
		t.Errorf("empty projects_path: ProjectsPath = %q, want %q (default)", cfg.ProjectsPath, want)
	}
	if cfg.WorktreePath != wtpath.Default {
		t.Errorf("empty worktree_path: WorktreePath = %q, want %q (default)", cfg.WorktreePath, wtpath.Default)
	}
}

func TestParseRejectsRetiredKeys(t *testing.T) {
	if _, err := parse(`projects_dir = "x"`, "/home/u"); err == nil {
		t.Error("expected error for retired projects_dir key, got nil")
	}
	if _, err := parse(`worktrees_dir = "x"`, "/home/u"); err == nil {
		t.Error("expected error for retired worktrees_dir key, got nil")
	}
}

func TestParseRejectsUnknownKey(t *testing.T) {
	if _, err := parse(`nonsense = "x"`, "/home/u"); err == nil {
		t.Error("expected error for unknown key, got nil")
	}
}

func TestParseAliases(t *testing.T) {
	raw := `
projects_path = "~/src"

[aliases]
# comment
infra = "simple-dimple-infra"
[ aliases ]
w_e-2 = "workenv"
`
	cfg, err := parse(raw, "/home/u")
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if cfg.ProjectsPath != "/home/u/src" {
		t.Errorf("ProjectsPath = %q, want /home/u/src", cfg.ProjectsPath)
	}
	want := map[string]string{"infra": "simple-dimple-infra", "w_e-2": "workenv"}
	if !maps.Equal(cfg.Aliases, want) {
		t.Errorf("Aliases = %v, want %v", cfg.Aliases, want)
	}
	if got := cfg.AliasFor("simple-dimple-infra"); got != "infra" {
		t.Errorf("AliasFor(simple-dimple-infra) = %q, want infra", got)
	}
	if got := cfg.AliasFor("trade"); got != "trade" {
		t.Errorf("AliasFor(trade) = %q, want trade (no alias)", got)
	}
}

// TestParseAliasesTableRunsToTheEnd pins TOML's table semantics: a key
// after [aliases] is an alias, never a top-level setting.
func TestParseAliasesTableRunsToTheEnd(t *testing.T) {
	cfg, err := parse("[aliases]\nclaude_cmd = \"x\"\n", "/home/u")
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	if cfg.ClaudeCmd != "claude" || cfg.Aliases["claude_cmd"] != "x" {
		t.Errorf("ClaudeCmd = %q, Aliases = %v; want the key read as an alias", cfg.ClaudeCmd, cfg.Aliases)
	}
}

func TestParseRejectsBadAliases(t *testing.T) {
	for _, raw := range []string{
		"[remotes]\nx = \"y\"",
		"[aliases]\n\"in fra\" = \"simple-dimple-infra\"",
		"[aliases]\nin.fra = \"simple-dimple-infra\"",
		"[aliases]\ninfra = \"\"",
		"[aliases]\ninfra = \"~/src/simple-dimple-infra\"",
		"[aliases]\ninfra = \"axklim/simple-dimple-infra\"",
		"[aliases]\ninfra = \"a\"\ninfra = \"b\"",
		"[aliases]\ninfra = \"simple-dimple-infra\"\nsdi = \"simple-dimple-infra\"",
	} {
		if _, err := parse(raw, "/home/u"); err == nil {
			t.Errorf("parse(%q): expected an error, got nil", raw)
		}
	}
}

func TestParseNoWorkers(t *testing.T) {
	raw := `
[no_workers]
claudestrophobic = "its sessions are chats: use /chat"
cs_2 = ""
[aliases]
infra = "simple-dimple-infra"
[no_workers]
infra = "operator only"
`
	cfg, err := parse(raw, "/home/u")
	if err != nil {
		t.Fatalf("parse error: %v", err)
	}
	want := map[string]string{"claudestrophobic": "its sessions are chats: use /chat", "cs_2": "", "infra": "operator only"}
	if !maps.Equal(cfg.NoWorkers, want) {
		t.Errorf("NoWorkers = %v, want %v", cfg.NoWorkers, want)
	}
	for _, tc := range []struct {
		repo, key, hint string
		ok              bool
	}{
		{"claudestrophobic", "claudestrophobic", "its sessions are chats: use /chat", true},
		{"simple-dimple-infra", "infra", "operator only", true},
		{"trade", "", "", false},
	} {
		key, hint, ok := cfg.NoWorkersFor(tc.repo)
		if key != tc.key || hint != tc.hint || ok != tc.ok {
			t.Errorf("NoWorkersFor(%q) = (%q, %q, %v), want (%q, %q, %v)", tc.repo, key, hint, ok, tc.key, tc.hint, tc.ok)
		}
	}
}

func TestParseRejectsBadNoWorkers(t *testing.T) {
	for _, raw := range []string{
		"[no_workers]\n\"a b\" = \"x\"",
		"[no_workers]\na/b = \"x\"",
		"[no_workers]\na = \"x\"\na = \"y\"",
	} {
		if _, err := parse(raw, "/home/u"); err == nil {
			t.Errorf("parse(%q): expected an error, got nil", raw)
		}
	}
}

func TestPathUsesXDGConfigHome(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "/xdg")
	if got := Path(); got != "/xdg/workenv/config.toml" {
		t.Errorf("Path() = %q, want /xdg/workenv/config.toml", got)
	}
}

func TestPathFallsBackToDotConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", "")
	home, _ := os.UserHomeDir()
	want := filepath.Join(home, ".config", "workenv", "config.toml")
	if got := Path(); got != want {
		t.Errorf("Path() = %q, want %q", got, want)
	}
}
