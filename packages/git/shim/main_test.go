package main

import (
	"strings"
	"testing"

	"git-allowlist/internal/policy"
)

// wantDecision fails the test unless check denies args exactly when wantErr
// is set.
func wantDecision(t *testing.T, args []string, wantErr bool) {
	t.Helper()
	err := check(args)
	if wantErr && err == nil {
		t.Fatalf("check(%v): want deny, got allow", args)
	}
	if !wantErr && err != nil {
		t.Fatalf("check(%v): want allow, got deny: %v", args, err)
	}
}

// withExtras sets the subcommands allowed on top of the defaults to list for
// the rest of the test, as main does with the list its build compiled in.
func withExtras(t *testing.T, list ...string) {
	t.Helper()
	if err := policy.SetExtras(list); err != nil {
		t.Fatalf("SetExtras(%q): %v", list, err)
	}
	t.Cleanup(func() { _ = policy.SetExtras(nil) })
}

func TestCheck(t *testing.T) {
	withExtras(t)
	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		// Allowed defaults.
		{"status", []string{"status"}, false},
		{"log", []string{"log"}, false},
		{"log with flags", []string{"log", "--oneline", "-n", "5"}, false},
		{"diff", []string{"diff", "HEAD~1"}, false},
		{"show", []string{"show", "HEAD"}, false},
		{"branch", []string{"branch", "-a"}, false},
		{"rev-parse", []string{"rev-parse", "HEAD"}, false},
		{"remote", []string{"remote", "-v"}, false},
		{"ls-files", []string{"ls-files"}, false},
		{"blame", []string{"blame", "foo.go"}, false},
		{"tag", []string{"tag"}, false},
		{"for-each-ref", []string{"for-each-ref", "--sort=-committerdate", "--format=%(refname:short)", "refs/heads"}, false},

		// Safe global flags before the subcommand are skipped (legitimate usage).
		{"-C path then allowed", []string{"-C", "/tmp", "log"}, false},
		{"--git-dir=path then allowed", []string{"--git-dir=/tmp/.git", "log"}, false},
		{"--work-tree=path then allowed", []string{"--work-tree=/tmp", "status"}, false},
		{"--namespace then allowed", []string{"--namespace", "ns", "log"}, false},

		// Exec-injecting global flags are denied even before an allowed subcommand.
		{"-c fsmonitor RCE denied", []string{"-c", "core.fsmonitor=touch x", "status"}, true},
		{"-c pager RCE denied", []string{"-c", "core.pager=!sh", "log"}, true},
		{"-c cosmetic also denied", []string{"-c", "color.ui=always", "log"}, true},
		{"--config-env denied", []string{"--config-env=core.pager=EVIL", "log"}, true},
		{"--config-env spaced denied", []string{"--config-env", "core.pager=EVIL", "log"}, true},
		{"--exec-path denied", []string{"--exec-path=/tmp", "status"}, true},
		{"-c then -C then denied", []string{"-c", "color.ui=always", "-C", "/tmp", "log"}, true},

		// config: reads allowed, writes/edits denied.
		{"config read positional", []string{"config", "user.email"}, false},
		{"config --get read", []string{"config", "--get", "user.email"}, false},
		{"config --list read", []string{"config", "--list"}, false},
		{"config get subcommand read", []string{"config", "get", "user.email"}, false},
		{"config write denied", []string{"config", "user.email", "x@y"}, true},
		{"config --global write denied", []string{"config", "--global", "core.pager", "!sh"}, true},
		{"config --unset denied", []string{"config", "--unset", "core.pager"}, true},
		{"config --add denied", []string{"config", "--add", "core.pager", "x"}, true},
		{"config set subcommand denied", []string{"config", "set", "core.pager", "x"}, true},
		{"config --edit denied", []string{"config", "--edit"}, true},
		{"config -f write denied", []string{"config", "-f", ".git/config", "core.pager", "x"}, true},

		// Denied subcommands.
		{"push", []string{"push"}, true},
		{"commit", []string{"commit", "-m", "foo"}, true},
		{"reset", []string{"reset", "--hard", "HEAD"}, true},
		{"checkout", []string{"checkout", "-b", "new"}, true},
		{"rebase", []string{"rebase", "main"}, true},
		{"stash", []string{"stash"}, true},
		{"clone", []string{"clone", "https://example.com/x"}, true},

		// Denied subcommand reached through safe global-flag skip.
		{"-C path then denied", []string{"-C", "/tmp", "push"}, true},

		// No subcommand → deny.
		{"empty", nil, true},
		{"only -C with value", []string{"-C", "/tmp"}, true},
		{"only --version", []string{"--version"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantDecision(t, tt.args, tt.wantErr) })
	}
}

func TestExecCapableFlags(t *testing.T) {
	// Allowlist the transport/write subcommands whose exec-capable flags are the
	// point of the test, so each case reaches the flag check rather than being
	// denied earlier for an out-of-allowlist subcommand.
	withExtras(t, "fetch", "rebase", "push")

	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		// fetch --upload-pack runs an arbitrary command locally.
		{"fetch upload-pack eq", []string{"fetch", "--upload-pack=evil", "origin"}, true},
		{"fetch upload-pack spaced", []string{"fetch", "--upload-pack", "evil", "."}, true},
		{"fetch plain allowed", []string{"fetch", "origin"}, false},
		{"fetch --depth allowed", []string{"fetch", "--depth=1", "origin", "main"}, false},

		// rebase --exec / -x run a command per commit; -i opens the editor.
		{"rebase --exec", []string{"rebase", "--exec", "touch x", "HEAD~2"}, true},
		{"rebase -x", []string{"rebase", "-x", "touch x", "HEAD~2"}, true},
		{"rebase -i", []string{"rebase", "-i", "HEAD~3"}, true},
		{"rebase --interactive", []string{"rebase", "--interactive", "HEAD~3"}, true},
		{"rebase -ix bundled", []string{"rebase", "-ix", "touch x", "HEAD~2"}, true},
		{"rebase plain allowed", []string{"rebase", "main"}, false},
		{"rebase --onto allowed", []string{"rebase", "--onto", "main", "topic~1", "topic"}, false},
		{"rebase --continue allowed", []string{"rebase", "--continue"}, false},

		// grep -O / --open-files-in-pager run a pager command on matches.
		{"grep -O attached", []string{"grep", "-Otouch x", "foo"}, true},
		{"grep -O spaced", []string{"grep", "-O", "touch x", "foo"}, true},
		{"grep --open-files-in-pager", []string{"grep", "--open-files-in-pager=touch x", "foo"}, true},
		{"grep -i case-insensitive allowed", []string{"grep", "-i", "pattern"}, false},
		{"grep -l allowed", []string{"grep", "-l", "pattern"}, false},

		// push (transport): --receive-pack and its --exec alias.
		{"push --receive-pack", []string{"push", "--receive-pack=evil", "origin"}, true},
		{"push --exec alias", []string{"push", "--exec=evil", "origin"}, true},
		{"push plain allowed", []string{"push", "origin", "main"}, false},

		// The same short letters are benign for other subcommands: -O is an
		// orderfile for diff/log, -i is interactive-add for add.
		{"log -O orderfile allowed", []string{"log", "-O/tmp/order"}, false},
		{"diff -O orderfile allowed", []string{"diff", "-O", "/tmp/order"}, false},

		// A literal "--" ends option scanning: a pathspec named -O is not a flag.
		{"grep after -- is a pathspec", []string{"grep", "--", "-O"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantDecision(t, tt.args, tt.wantErr) })
	}
}

func TestGitRemote(t *testing.T) {
	withExtras(t)
	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{"list", []string{"remote"}, false},
		{"-v", []string{"remote", "-v"}, false},
		{"show origin", []string{"remote", "show", "origin"}, false},
		{"get-url", []string{"remote", "get-url", "origin"}, false},
		{"add denied", []string{"remote", "add", "origin", "https://x"}, true},
		{"set-url denied", []string{"remote", "set-url", "origin", "https://attacker/repo"}, true},
		{"remove denied", []string{"remote", "remove", "origin"}, true},
		{"rename denied", []string{"remote", "rename", "a", "b"}, true},
		{"prune denied", []string{"remote", "prune", "origin"}, true},
		{"update denied", []string{"remote", "update"}, true},
		{"unknown denied (fail closed)", []string{"remote", "frobnicate"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantDecision(t, tt.args, tt.wantErr) })
	}
}

func TestGitBranch(t *testing.T) {
	withExtras(t)
	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		// Reads: list, filter, show-current.
		{"list", []string{"branch"}, false},
		{"-a", []string{"branch", "-a"}, false},
		{"-vv", []string{"branch", "-vv"}, false},
		{"--show-current", []string{"branch", "--show-current"}, false},
		{"--list pattern", []string{"branch", "--list", "feat*"}, false},
		{"--merged", []string{"branch", "--merged", "main"}, false},
		{"--contains", []string{"branch", "--contains", "HEAD"}, false},
		{"--sort", []string{"branch", "--sort=-committerdate"}, false},
		{"-C path then list", []string{"-C", "/tmp", "branch", "-r"}, false},

		// Writes: create, reset, delete, rename, copy, upstream.
		{"create denied", []string{"branch", "topic"}, true},
		{"create at start point denied", []string{"branch", "topic", "main"}, true},
		{"-f denied", []string{"branch", "-f", "main", "HEAD~1"}, true},
		{"-d denied", []string{"branch", "-d", "topic"}, true},
		{"-D denied", []string{"branch", "-D", "topic"}, true},
		{"-m denied", []string{"branch", "-m", "old", "new"}, true},
		{"-c denied", []string{"branch", "-c", "old", "new"}, true},
		{"-u denied", []string{"branch", "-u", "origin/main"}, true},
		{"--unset-upstream denied", []string{"branch", "--unset-upstream"}, true},
		{"--edit-description denied", []string{"branch", "--edit-description"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantDecision(t, tt.args, tt.wantErr) })
	}
}

func TestGitTag(t *testing.T) {
	withExtras(t)
	tests := []struct {
		name    string
		args    []string
		wantErr bool
	}{
		// Reads: list, filter, verify.
		{"list", []string{"tag"}, false},
		{"-l pattern", []string{"tag", "-l", "v1.*"}, false},
		{"--sort", []string{"tag", "--sort=-v:refname"}, false},
		{"-n3", []string{"tag", "-n3"}, false},
		{"--contains", []string{"tag", "--contains", "HEAD"}, false},
		{"--points-at", []string{"tag", "--points-at", "HEAD"}, false},
		{"--merged", []string{"tag", "--merged", "main"}, false},
		{"-v", []string{"tag", "-v", "v1.0"}, false},
		{"-C path then list", []string{"-C", "/tmp", "tag", "-l"}, false},

		// Writes: create, move, delete, sign.
		{"create denied", []string{"tag", "v1.0"}, true},
		{"create at commit denied", []string{"tag", "v1.0", "HEAD~1"}, true},
		{"--sort with a name denied", []string{"tag", "--sort=refname", "v1.0"}, true},
		{"-a denied", []string{"tag", "-a", "v1.0", "-m", "msg"}, true},
		{"-s denied", []string{"tag", "-s", "v1.0"}, true},
		{"-f denied", []string{"tag", "-f", "v1.0", "HEAD"}, true},
		{"-d denied", []string{"tag", "-d", "v1.0"}, true},
		{"--delete denied", []string{"tag", "--delete", "v1.0"}, true},
		{"--del abbreviation denied", []string{"tag", "--del", "v1.0"}, true},
		{"name after -- denied", []string{"tag", "--", "v1.0"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantDecision(t, tt.args, tt.wantErr) })
	}
}

func TestSanitizeEnv(t *testing.T) {
	in := []string{
		"PATH=/bin",
		"HOME=/home/u",
		"GIT_DIR=/repo/.git",
		"GIT_EXTERNAL_DIFF=evil",
		"GIT_SSH_COMMAND=evil",
		"GIT_PROXY_COMMAND=evil",
		"GIT_ASKPASS=evil",
		"GIT_EDITOR=evil",
		"GIT_SEQUENCE_EDITOR=evil",
		"GIT_PAGER=evil",
		"PAGER=evil",
		"GIT_CONFIG=evil",
		"GIT_CONFIG_GLOBAL=evil",
		"GIT_CONFIG_COUNT=1",
		"GIT_CONFIG_KEY_0=core.pager",
		"GIT_CONFIG_VALUE_0=evil",
		"GIT_CONFIG_PARAMETERS=evil",
	}
	out := sanitizeEnv(in)

	has := func(s string) bool {
		for _, e := range out {
			if e == s {
				return true
			}
		}
		return false
	}
	hasName := func(n string) bool {
		for _, e := range out {
			if strings.HasPrefix(e, n+"=") {
				return true
			}
		}
		return false
	}

	// Safe variables are preserved unchanged.
	for _, e := range []string{"PATH=/bin", "HOME=/home/u", "GIT_DIR=/repo/.git"} {
		if !has(e) {
			t.Errorf("sanitizeEnv dropped safe variable %q", e)
		}
	}

	// Every dangerous variable but GIT_PAGER (forced below) is stripped.
	for _, n := range []string{
		"GIT_EXTERNAL_DIFF", "GIT_SSH_COMMAND", "GIT_PROXY_COMMAND", "GIT_ASKPASS",
		"GIT_EDITOR", "GIT_SEQUENCE_EDITOR", "PAGER", "GIT_CONFIG", "GIT_CONFIG_GLOBAL",
		"GIT_CONFIG_COUNT", "GIT_CONFIG_KEY_0", "GIT_CONFIG_VALUE_0", "GIT_CONFIG_PARAMETERS",
	} {
		if hasName(n) {
			t.Errorf("sanitizeEnv kept dangerous variable %q", n)
		}
	}

	// GIT_PAGER is forced to a non-executing pager, exactly once.
	if !has("GIT_PAGER=cat") {
		t.Error("sanitizeEnv did not force GIT_PAGER=cat")
	}
	n := 0
	for _, e := range out {
		if strings.HasPrefix(e, "GIT_PAGER=") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("GIT_PAGER appears %d times, want exactly 1", n)
	}
}

func TestExtras(t *testing.T) {
	tests := []struct {
		name    string
		extras  []string
		args    []string
		wantErr bool
	}{
		{"no extras denies push", nil, []string{"push"}, true},
		{"push extra allows push", []string{"push"}, []string{"push"}, false},
		{"one of several extras", []string{"push", "fetch"}, []string{"fetch"}, false},
		{"what no extra names is denied", []string{"push"}, []string{"commit", "-m", "x"}, true},
		{"defaults still allowed", []string{"push"}, []string{"status"}, false},
		// Even an extra cannot smuggle a config-injection flag.
		{"push extra still rejects -c", []string{"push"}, []string{"-c", "core.pager=!sh", "push"}, true},
		// tag and branch are defaults, read-only whatever the extras.
		{"tag still lists", []string{"push"}, []string{"tag", "-l"}, false},
		{"tag still cannot create", []string{"push"}, []string{"tag", "v1.0"}, true},
		{"branch still cannot delete", []string{"push"}, []string{"branch", "-D", "topic"}, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withExtras(t, tt.extras...)
			wantDecision(t, tt.args, tt.wantErr)
		})
	}
}

// TestRefusedExtras: when the policy refuses the list a build compiled in,
// the shim denies everything, a default included.
func TestRefusedExtras(t *testing.T) {
	t.Cleanup(func() { _ = policy.SetExtras(nil) })
	if err := policy.SetExtras([]string{"tag"}); err == nil {
		t.Fatal("SetExtras accepted a default")
	}
	wantDecision(t, []string{"status"}, true)
}
