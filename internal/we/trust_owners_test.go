package we

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"workenv/internal/execx"
	"workenv/internal/state"
)

// trustOwnersEnv is newTestEnv with trust_owners set, proj's origin
// scripted and claude's config at a path where no file exists yet. key is
// what claude keys proj by, and trustedAtStart reads that key at the moment
// the session is created.
func trustOwnersEnv(t *testing.T, origin execx.FakeResponse, owners []string, responses ...execx.FakeResponse) (env *Env, fake *execx.Fake, key string, trustedAtStart *any) {
	t.Helper()
	origin.Prefix = "git remote get-url origin"
	fake = &execx.Fake{Responses: append([]execx.FakeResponse{origin}, responses...)}
	env, repo := newTestEnv(t, fake)
	env.Cfg.TrustOwners = owners
	env.ClaudeConfig = filepath.Join(t.TempDir(), ".claude.json")
	key, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	trustedAtStart = new(any)
	env.R = watchRunner{Fake: fake, before: func(cmd string) {
		if strings.HasPrefix(cmd, "tmux new-session") {
			*trustedAtStart = claudeTrusted(t, env.ClaudeConfig, key)
		}
	}}
	return env, fake, key, trustedAtStart
}

// TestOpenTrustsOwnerRepository: with trust_owners, a repository that was
// on disk already is marked trusted before its session starts when its
// origin is a github.com remote of a listed owner, in either URL form and
// without regard to case. Nothing else is: the target names no owner here,
// so the answer can only come from origin.
func TestOpenTrustsOwnerRepository(t *testing.T) {
	for _, tc := range []struct {
		name    string
		origin  execx.FakeResponse
		owners  []string
		trusted bool
	}{
		{"ssh origin, another case", execx.FakeResponse{Out: "git@github.com:Acme/proj.git\n"}, []string{"other-org", "acme"}, true},
		{"https origin", execx.FakeResponse{Out: "https://github.com/acme/proj.git\n"}, []string{"acme"}, true},
		{"another owner", execx.FakeResponse{Out: "git@github.com:someone/proj.git\n"}, []string{"acme"}, false},
		{"owner is only a prefix", execx.FakeResponse{Out: "git@github.com:acme-labs/proj.git\n"}, []string{"acme"}, false},
		{"another host", execx.FakeResponse{Out: "git@gitlab.com:acme/proj.git\n"}, []string{"acme"}, false},
		{"github.com is only a prefix", execx.FakeResponse{Out: "https://github.com.example.org/acme/proj.git\n"}, []string{"acme"}, false},
		{"no origin", execx.FakeResponse{Err: errFake}, []string{"acme"}, false},
		{"trust_owners unset", execx.FakeResponse{Out: "git@github.com:acme/proj.git\n"}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env, fake, key, atStart := trustOwnersEnv(t, tc.origin, tc.owners, newBranchResponses...)

			res, err := env.Open(OpenOptions{Target: name("x"), Repo: "proj", NoTerminal: true})
			if err != nil {
				t.Fatalf("Open error: %v", err)
			}
			if res.TrustErr != nil {
				t.Errorf("TrustErr = %v", res.TrustErr)
			}
			if !res.Created || !hasCall(fake, "tmux new-session") {
				t.Fatalf("expected a new environment with a session: %+v", res)
			}
			if hasCall(fake, "gh repo clone") {
				t.Error("proj is on disk; nothing should be cloned")
			}
			if tc.trusted {
				if *atStart != true {
					t.Errorf("hasTrustDialogAccepted when the session started = %v, want true", *atStart)
				}
				if got := claudeTrusted(t, env.ClaudeConfig, res.WorktreePath); got != nil {
					t.Errorf("worktree %s got its own entry %v; it shares the repository's", res.WorktreePath, got)
				}
				return
			}
			if _, err := os.Stat(env.ClaudeConfig); err == nil {
				t.Errorf("claude's config was written; %s = %v", key, claudeTrusted(t, env.ClaudeConfig, key))
			}
		})
	}
}

// TestTrustOwnersKeepsAnAnswer: a no already in claude's config stays a no.
func TestTrustOwnersKeepsAnAnswer(t *testing.T) {
	env, _, key, _ := trustOwnersEnv(t, execx.FakeResponse{Out: "git@github.com:acme/proj.git"}, []string{"acme"}, newBranchResponses...)
	orig := `{"projects": {"` + key + `": {"hasTrustDialogAccepted": false}}}`
	if err := os.WriteFile(env.ClaudeConfig, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := env.Open(OpenOptions{Target: name("x"), Repo: "proj", NoTerminal: true})
	if err != nil || res.TrustErr != nil {
		t.Fatalf("Open = %v, TrustErr = %v", err, res.TrustErr)
	}
	if raw, _ := os.ReadFile(env.ClaudeConfig); string(raw) != orig {
		t.Errorf("an existing answer was rewritten:\n%s", raw)
	}
}

// TestTrustOwnersFailureIsReported: a claude config that cannot be parsed
// is left as it is and does not fail open; the reason reaches the result.
func TestTrustOwnersFailureIsReported(t *testing.T) {
	env, fake, _, _ := trustOwnersEnv(t, execx.FakeResponse{Out: "git@github.com:acme/proj.git"}, []string{"acme"}, newBranchResponses...)
	env.R = fake // the helper's reader stops the test on a malformed file
	if err := os.WriteFile(env.ClaudeConfig, []byte(`{"projects": `), 0o600); err != nil {
		t.Fatal(err)
	}
	res, err := env.Open(OpenOptions{Target: name("x"), Repo: "proj", NoTerminal: true})
	if err != nil {
		t.Fatalf("Open error: %v", err)
	}
	if res.TrustErr == nil {
		t.Error("TrustErr = nil, want the parse error")
	}
	if !hasCall(fake, "tmux new-session") {
		t.Error("the session must still start")
	}
	if raw, _ := os.ReadFile(env.ClaudeConfig); string(raw) != `{"projects": ` {
		t.Errorf("malformed config rewritten:\n%s", raw)
	}
}

// TestTrustOwnersWhenASessionStarts: an existing environment whose session
// is recreated, by open or attach, is trusted like a new one; a session
// that is already live starts nothing, so nothing is written.
func TestTrustOwnersWhenASessionStarts(t *testing.T) {
	origin := execx.FakeResponse{Out: "git@github.com:acme/proj.git"}
	seedEnv := func(t *testing.T, env *Env, key string) {
		t.Helper()
		wt := mkdir(t, filepath.Join(env.Cwd, "wt"))
		seed(t, env, &state.Env{Project: "proj", Branch: "main", TmuxSession: "proj-main", WorktreePath: wt, RepoPath: key})
	}
	for _, attach := range []bool{false, true} {
		env, _, key, atStart := trustOwnersEnv(t, origin, []string{"acme"},
			noLiveSession, execx.FakeResponse{Prefix: "git symbolic-ref --short -q HEAD", Out: "main"})
		seedEnv(t, env, key)
		res, err := env.Open(OpenOptions{Target: name("proj-main"), AttachOnly: attach, NoTerminal: true})
		if err != nil || res.Created || res.TrustErr != nil {
			t.Fatalf("attach=%v: Open = %+v, %v", attach, res, err)
		}
		if *atStart != true {
			t.Errorf("attach=%v: hasTrustDialogAccepted when the session was recreated = %v, want true", attach, *atStart)
		}
	}

	env, fake, key, _ := trustOwnersEnv(t, origin, []string{"acme"},
		execx.FakeResponse{Prefix: "tmux show-options -t proj-main @workenv", Out: "@workenv 1"},
		execx.FakeResponse{Prefix: "git symbolic-ref --short -q HEAD", Out: "main"})
	seedEnv(t, env, key)
	if _, err := env.Open(OpenOptions{Target: name("proj-main"), NoTerminal: true}); err != nil {
		t.Fatalf("Open error: %v", err)
	}
	if hasCall(fake, "tmux new-session") {
		t.Fatal("the live session must be reused")
	}
	if _, err := os.Stat(env.ClaudeConfig); err == nil {
		t.Error("claude's config was written although no session started")
	}
}

// TestNewTrustsOwnerRepository: new starts its session through the same
// repair, so a repository it found on disk is trusted the same way.
func TestNewTrustsOwnerRepository(t *testing.T) {
	env, _, _, atStart := trustOwnersEnv(t, execx.FakeResponse{Out: "https://github.com/acme/proj"}, []string{"ACME"}, newBranchResponses...)
	p, err := env.PlanNew([]string{"proj", "x"})
	if err != nil {
		t.Fatal(err)
	}
	res, err := env.New(p, OpenOptions{NoTerminal: true})
	if err != nil || !res.Created || res.TrustErr != nil {
		t.Fatalf("New = %+v, %v", res, err)
	}
	if *atStart != true {
		t.Errorf("hasTrustDialogAccepted when the session started = %v, want true", *atStart)
	}
}
