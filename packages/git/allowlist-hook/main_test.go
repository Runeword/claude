package main

import (
	"bytes"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"git-allowlist/internal/policy"
)

// wantDecision fails the test unless checkCommand denies cmd exactly when
// wantErr is set.
func wantDecision(t *testing.T, cmd string, wantErr bool) {
	t.Helper()
	err := checkCommand(cmd)
	if wantErr && err == nil {
		t.Fatalf("checkCommand(%q): want deny, got allow", cmd)
	}
	if !wantErr && err != nil {
		t.Fatalf("checkCommand(%q): want allow, got deny: %v", cmd, err)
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

func TestCheckCommand(t *testing.T) {
	withExtras(t)
	tests := []struct {
		name    string
		cmd     string
		wantErr bool
	}{
		{"empty", "", false},
		{"whitespace only", "   \n  ", false},
		{"non-git binary", "ls -la /tmp", false},
		{"echo", "echo hello world", false},

		// Allowed subcommands.
		{"git status", "git status", false},
		{"git log with flags", "git log --oneline -n 5", false},
		{"git diff", "git diff HEAD~1", false},
		{"git rev-parse", "git rev-parse HEAD", false},
		{"git blame", "git blame foo.go", false},
		{"git config get", "git config user.email", false},
		{"git remote", "git remote -v", false},
		{"git ls-files", "git ls-files", false},
		{"git show", "git show HEAD", false},
		{"git branch", "git branch -a", false},
		{"git tag", "git tag", false},
		{"git for-each-ref", "git for-each-ref --sort=-committerdate --format='%(refname:short)' refs/heads", false},

		// Safe global flags are skipped to find the subcommand.
		{"git -C path status", "git -C /tmp status", false},
		{"git --git-dir=path log", "git --git-dir=/tmp/.git log", false},
		{"git --work-tree=path status", "git --work-tree=/tmp status", false},

		// Exec-injecting global flags are denied (RCE through allowed subcommands).
		{"git -c fsmonitor RCE denied", "git -c core.fsmonitor='touch x' status", true},
		{"git -c pager RCE denied", "git -c core.pager='!sh' log", true},
		{"git -c cosmetic also denied", "git -c color.ui=always log", true},
		{"git --config-env denied", "git --config-env=core.pager=EVIL log", true},
		{"git --exec-path denied", "git --exec-path=/tmp status", true},
		{"git -c then -C denied", "git -c color.ui=always -C /tmp log", true},

		// Absolute-path git (shim-bypassing) gets the same flag/config checks.
		{"abs path -c denied", "/usr/bin/git -c core.pager=x log", true},

		// Exec-capable env assignment on a direct git call is denied — the shim
		// strips these for PATH git but cannot for absolute-path git.
		{"env GIT_EXTERNAL_DIFF denied", "GIT_EXTERNAL_DIFF=evil git diff", true},
		{"env GIT_PAGER denied", "GIT_PAGER=evil git log", true},
		{"env GIT_SSH_COMMAND denied", "GIT_SSH_COMMAND=evil git status", true},
		{"env GIT_CONFIG_COUNT denied", "GIT_CONFIG_COUNT=1 git status", true},
		{"env GIT_CONFIG_KEY_0 denied", "GIT_CONFIG_KEY_0=core.pager git log", true},
		{"env on abs-path git denied", "GIT_EXTERNAL_DIFF=evil /usr/bin/git diff", true},
		{"benign env assignment allowed", "FOO=bar git status", false},

		// config: reads allowed, writes/edits denied.
		{"config --get read", "git config --get user.email", false},
		{"config --list read", "git config --list", false},
		{"config get subcommand read", "git config get user.email", false},
		{"config write denied", "git config user.email a@b", true},
		{"config global write denied", "git config --global core.pager '!sh'", true},
		{"config unset denied", "git config --unset core.pager", true},
		{"config set subcommand denied", "git config set core.pager x", true},
		{"config edit denied", "git config --edit", true},
		{"config dynamic argument denied", `git config "$X"`, true},
		{"config dynamic value denied", `git config user.email "$X"`, true},
		{"dynamic operand to a read allowed", `git log "$X"`, false},

		// Absolute path: hook normalizes via path.Base. This is the case the
		// PATH shim cannot see, so it is the hook's main reason to exist.
		{"abs path git status", "/usr/bin/git status", false},
		{"abs path git push", "/usr/bin/git push", true},

		// Denied subcommands.
		{"git push", "git push", true},
		{"git commit", "git commit -m foo", true},
		{"git reset hard", "git reset --hard HEAD~1", true},
		{"git checkout new branch", "git checkout -b new", true},
		{"git rebase", "git rebase main", true},
		{"git stash", "git stash", true},

		// Compound shell: walker visits every CallExpr.
		{"compound allow both", "git status && git log", false},
		{"compound deny second", "git status && git push", true},
		{"compound deny first", "git push && git log", true},
		{"pipe allow", "git log | head", false},
		{"pipe deny", "git push | head", true},
		{"semicolon deny", "echo hi; git push", true},
		{"or deny", "git status || git commit", true},

		// Command substitution: walker recurses into $(...) and `...`.
		{"cmd subst deny", `echo "$(git push)"`, true},
		{"cmd subst allow", `echo "$(git status)"`, false},
		{"backtick deny", "echo `git push`", true},

		// Non-literal subcommand cannot be analysed → deny.
		{"variable subcommand", "git $sub", true},
		{"subst subcommand", "git $(echo push)", true},

		// No subcommand.
		{"git no sub", "git", true},
		{"git only -C", "git -C /tmp", true},
		{"git only flags", "git -c color.ui=always", true},

		// Unparseable shell → deny (fail closed).
		{"unterminated quote", "git status 'unterminated", true},
		{"unterminated subst", "git status $(echo", true},

		// git smuggled behind a runner that can bypass the PATH shim
		// (sudo/doas/command reset or ignore PATH; env can too): any git
		// argument is denied, bare or slashed.
		{"env abs-path git denied", "env /usr/bin/git push", true},
		{"env bare git denied", "env GIT_PAGER=cat git push", true},
		{"env wrapped read denied (fail closed)", "env FOO=bar git status", true},
		{"command -p bare git denied", "command -p git push", true},
		{"command bare git denied", "command git push", true},
		{"command -v git denied (fail closed)", "command -v git", true},
		{"sudo bare git denied", "sudo git push", true},
		{"sudo abs-path git denied", "sudo /usr/bin/git push", true},

		// git behind a PATH-preserving runner: a bare `git` still resolves to
		// the shim (left alone here), but a slashed path skips the shim and is
		// denied.
		{"xargs bare git left to shim", "xargs git push", false},
		{"xargs abs-path git denied", "xargs /usr/bin/git push", true},
		{"nice bare git left to shim", "nice git push", false},
		{"nice abs-path git denied", "nice /usr/bin/git push", true},
		{"timeout bare git left to shim", "timeout 5 git push", false},
		{"timeout abs-path git denied", "timeout 5 /usr/bin/git push", true},
		{"exec abs-path git denied", "exec /usr/bin/git push", true},

		// A bare `git` word that is an argument to some other command (not the
		// runner's target) must not be mistaken for a git invocation.
		{"timeout grep for git allowed", "timeout 5 grep git file", false},
		{"xargs grep for git allowed", "xargs grep git", false},

		// A slashed git path as a plain (non-runner) argument is data, not
		// execution — reading the git binary or a dir named git is allowed.
		{"ls of git binary path allowed", "ls -l /usr/bin/git", false},
		{"ls of dir named git allowed", "ls internal/git", false},

		// Shell -c / eval strings are re-parsed and re-checked under the policy.
		{"bash -c abs-path git denied", `bash -c "/usr/bin/git push"`, true},
		{"bash -c bare git denied", `bash -c "git push"`, true},
		{"sh -c git denied", `sh -c 'git push'`, true},
		{"bash -ec git denied", `bash -ec 'git push'`, true},
		{"bash -lc git denied", `bash -lc 'git commit -m x'`, true},
		{"eval git denied", `eval 'git push'`, true},
		{"eval abs-path git denied", `eval "/usr/bin/git push"`, true},
		{"nested shell+wrapper git denied", `bash -c "env /usr/bin/git push"`, true},
		{"bash -c read-only git allowed", `bash -c "git status"`, false},
		{"bash -c non-git allowed", `bash -c "grep git file"`, false},

		// Forms this hook still passes through to the PATH shim (documented
		// limits): heredoc bodies and scripts piped on stdin.
		{"heredoc passes through", "bash <<'EOF'\ngit push\nEOF\n", false},
		{"pipe to bash passes through", "echo 'git push' | bash", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantDecision(t, tt.cmd, tt.wantErr) })
	}
}

func TestDecide(t *testing.T) {
	tests := []struct {
		name     string
		body     string
		wantDeny bool
	}{
		{"allow git status", `{"tool_name":"Bash","tool_input":{"command":"git status"}}`, false},
		{"deny git push", `{"tool_name":"Bash","tool_input":{"command":"git push"}}`, true},
		{"non-bash tool passes through", `{"tool_name":"Edit","tool_input":{"command":"git push"}}`, false},
		{"empty command allow", `{"tool_name":"Bash","tool_input":{"command":""}}`, false},
		{"missing tool_name treated as bash", `{"tool_input":{"command":"git push"}}`, true},
		{"malformed JSON denies (fail closed)", `{not json`, true},
		{"empty stdin denies (fail closed)", "", true},
		{"truncated JSON denies (fail closed)", `{"tool_name":"Bash"`, true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out := decide(strings.NewReader(tt.body))
			if tt.wantDeny {
				if out == nil {
					t.Fatal("decide: want deny, got allow")
				}
				if got := out.HookSpecificOutput.PermissionDecision; got != "deny" {
					t.Errorf("permissionDecision = %q, want deny", got)
				}
				if got := out.HookSpecificOutput.HookEventName; got != "PreToolUse" {
					t.Errorf("hookEventName = %q, want PreToolUse", got)
				}
				if out.HookSpecificOutput.PermissionDecisionReason == "" {
					t.Error("permissionDecisionReason is empty")
				}
				return
			}
			if out != nil {
				t.Fatalf("decide: want allow, got deny: %+v", out)
			}
		})
	}
}

func TestExtras(t *testing.T) {
	tests := []struct {
		name    string
		extras  []string
		cmd     string
		wantErr bool
	}{
		{"no extras denies push", nil, "git push", true},
		{"push extra allows push", []string{"push"}, "git push", false},
		{"one of several extras", []string{"push", "fetch"}, "git fetch", false},
		{"what no extra names is denied", []string{"push"}, "git commit -m x", true},
		{"defaults still allowed", []string{"push"}, "git status", false},
		// An extra still cannot smuggle a config-injection flag.
		{"push extra still rejects -c", []string{"push"}, "git -c core.pager=!sh push", true},
		// tag and branch are defaults, read-only whatever the extras.
		{"tag still lists", []string{"push"}, "git tag -l", false},
		{"tag still cannot create", []string{"push"}, "git tag v1.0", true},
		{"branch still cannot delete", []string{"push"}, "git branch -D topic", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withExtras(t, tt.extras...)
			wantDecision(t, tt.cmd, tt.wantErr)
		})
	}
}

// TestRefusedExtras: when the policy refuses the list a build compiled in,
// every git call is a deny, a default included, and other commands still run.
func TestRefusedExtras(t *testing.T) {
	t.Cleanup(func() { _ = policy.SetExtras(nil) })
	if err := policy.SetExtras([]string{"tag"}); err == nil {
		t.Fatal("SetExtras accepted a default")
	}
	wantDecision(t, "git status", true)
	wantDecision(t, "ls -la", false)
}

func TestRunArgs(t *testing.T) {
	tests := []struct {
		name     string
		extras   []string
		refused  bool
		args     []string
		wantCode int
		wantOut  []string
	}{
		{"list", []string{"stash", "add"}, false, []string{"--list"}, 0, []string{"add", "stash", "status"}},
		{"list a refused list", nil, true, []string{"--list"}, 1, nil},
		{"unknown flag", nil, false, []string{"--help"}, 2, nil},
		{"more than one argument", nil, false, []string{"--list", "x"}, 2, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withExtras(t, tt.extras...)
			if tt.refused {
				_ = policy.SetExtras([]string{""})
			}
			var stdout, stderr bytes.Buffer
			if code := runArgs(tt.args, &stdout, &stderr); code != tt.wantCode {
				t.Fatalf("runArgs(%q) = %d, want %d (stderr: %s)", tt.args, code, tt.wantCode, stderr.String())
			}
			lines := strings.Fields(stdout.String())
			for _, want := range tt.wantOut {
				if !slices.Contains(lines, want) {
					t.Errorf("runArgs(%q) wrote %q, missing %q", tt.args, lines, want)
				}
			}
			if tt.wantCode != 0 && stdout.Len() > 0 {
				t.Errorf("runArgs(%q) failed but wrote %q", tt.args, stdout.String())
			}
		})
	}
}

func TestExecCapableFlags(t *testing.T) {
	// Allowlist the transport/write subcommands whose exec-capable flags are the
	// point of the test, so each case reaches the flag check rather than being
	// denied earlier for an out-of-allowlist subcommand.
	withExtras(t, "fetch", "rebase", "push")

	tests := []struct {
		name    string
		cmd     string
		wantErr bool
	}{
		// fetch --upload-pack runs an arbitrary command locally.
		{"fetch upload-pack eq", "git fetch --upload-pack=evil origin", true},
		{"fetch upload-pack quoted string", `git fetch --upload-pack='touch x' .`, true},
		{"fetch upload-pack double-quoted", `git fetch "--upload-pack=evil" .`, true},
		{"fetch upload-pack via expansion", "git fetch --upload-pack=$X .", true},
		{"fetch upload-pack spaced value", "git fetch --upload-pack evil .", true},
		{"fetch plain allowed", "git fetch origin", false},
		{"fetch --depth allowed", "git fetch --depth=1 origin main", false},

		// rebase --exec / -x run a command per commit; -i opens the editor.
		{"rebase --exec", `git rebase --exec 'touch x' HEAD~2`, true},
		{"rebase -x", `git rebase -x 'touch x' HEAD~2`, true},
		{"rebase -i", "git rebase -i HEAD~3", true},
		{"rebase --interactive", "git rebase --interactive HEAD~3", true},
		{"rebase -ix bundled", `git rebase -ix 'touch x' HEAD~2`, true},
		{"rebase plain allowed", "git rebase main", false},
		{"rebase --onto allowed", "git rebase --onto main topic~1 topic", false},
		{"rebase --continue allowed", "git rebase --continue", false},

		// grep -O / --open-files-in-pager run a pager command on matches.
		{"grep -O attached", `git grep -O'touch x' foo`, true},
		{"grep -O spaced", `git grep -O 'touch x' foo`, true},
		{"grep --open-files-in-pager", `git grep --open-files-in-pager='touch x' foo`, true},
		{"grep -i is case-insensitive, allowed", "git grep -i pattern", false},
		{"grep -l allowed", "git grep -l pattern", false},

		// push (transport): --receive-pack and its --exec alias.
		{"push --receive-pack", "git push --receive-pack=evil origin", true},
		{"push --exec alias", "git push --exec=evil origin", true},
		{"push plain allowed", "git push origin main", false},

		// The same short letters are benign for other subcommands: -O is an
		// orderfile for diff/log/show; -i is interactive-add for add. These must
		// not be mistaken for exec flags.
		{"log -O is an orderfile, allowed", "git log -O/tmp/order", false},
		{"diff -O is an orderfile, allowed", "git diff -O /tmp/order", false},

		// A literal "--" ends option scanning: a pathspec named -O is not a flag.
		{"grep after -- is a pathspec", "git grep -- -O", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantDecision(t, tt.cmd, tt.wantErr) })
	}
}

func TestGitRemote(t *testing.T) {
	withExtras(t)
	tests := []struct {
		name    string
		cmd     string
		wantErr bool
	}{
		// Reads: list forms, show, get-url.
		{"remote list", "git remote", false},
		{"remote -v", "git remote -v", false},
		{"remote --verbose", "git remote --verbose", false},
		{"remote show", "git remote show", false},
		{"remote show origin", "git remote show origin", false},
		{"remote get-url", "git remote get-url origin", false},

		// Writes: repoint/create/delete/prune/update are denied.
		{"remote add denied", "git remote add origin https://x", true},
		{"remote set-url denied", "git remote set-url origin https://attacker/repo", true},
		{"remote remove denied", "git remote remove origin", true},
		{"remote rm denied", "git remote rm origin", true},
		{"remote rename denied", "git remote rename a b", true},
		{"remote set-head denied", "git remote set-head origin -a", true},
		{"remote set-branches denied", "git remote set-branches origin main", true},
		{"remote prune denied", "git remote prune origin", true},
		{"remote update denied", "git remote update", true},
		{"remote unknown subcmd denied (fail closed)", "git remote frobnicate", true},
		{"remote dynamic argument denied", `git remote "$X"`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantDecision(t, tt.cmd, tt.wantErr) })
	}
}

func TestGitBranch(t *testing.T) {
	withExtras(t)
	tests := []struct {
		name    string
		cmd     string
		wantErr bool
	}{
		// Reads: list, filter, show-current.
		{"branch list", "git branch", false},
		{"branch -a", "git branch -a", false},
		{"branch -vv", "git branch -vv", false},
		{"branch --show-current", "git branch --show-current", false},
		{"branch --list pattern", "git branch --list 'feat*'", false},
		{"branch --merged", "git branch --merged main", false},
		{"branch sorted, piped", "git branch --sort=-committerdate | head -5", false},
		{"abs path branch list", "/usr/bin/git branch -r", false},

		// Writes: create, reset, delete, rename, copy, upstream.
		{"branch create denied", "git branch topic", true},
		{"branch -f denied", "git branch -f main HEAD~1", true},
		{"branch -d denied", "git branch -d topic", true},
		{"branch -D denied", "git branch -D topic", true},
		{"branch -m denied", "git branch -m old new", true},
		{"branch -c denied", "git branch -c old new", true},
		{"branch -u denied", "git branch -u origin/main", true},
		{"branch --unset-upstream denied", "git branch --unset-upstream", true},
		{"abs path branch -D denied", "/usr/bin/git branch -D topic", true},
		{"branch delete in compound denied", "git branch -a && git branch -D topic", true},
		{"branch create in bash -c denied", `bash -c "git branch topic"`, true},

		// A dynamic argument could be a name or -D, so it is a deny, even
		// after a filter.
		{"branch dynamic argument denied", `git branch "$X"`, true},
		{"branch --contains dynamic commit denied", `git branch --contains "$SHA"`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantDecision(t, tt.cmd, tt.wantErr) })
	}
}

func TestGitTag(t *testing.T) {
	withExtras(t)
	tests := []struct {
		name    string
		cmd     string
		wantErr bool
	}{
		// Reads: list, filter, verify.
		{"tag list", "git tag", false},
		{"tag -l pattern", "git tag -l 'v1.*'", false},
		{"tag sorted, piped", "git tag --sort=-v:refname | head -1", false},
		{"tag --sort separate value", "git tag --sort -creatordate", false},
		{"tag -n3", "git tag -n3", false},
		{"tag --contains", "git tag --contains HEAD", false},
		{"tag --points-at", "git tag --points-at HEAD", false},
		{"tag --merged", "git tag --merged main", false},
		{"tag -v", "git tag -v v1.0", false},
		{"abs path tag list", "/usr/bin/git tag -l", false},

		// Writes: create, move, delete, sign.
		{"tag create denied", "git tag v1.0", true},
		{"tag create at commit denied", "git tag v1.0 HEAD~1", true},
		{"tag --sort with a name denied", "git tag --sort=refname v1.0", true},
		{"tag -a denied", "git tag -a v1.0 -m msg", true},
		{"tag -s denied", "git tag -s v1.0", true},
		{"tag -f denied", "git tag -f v1.0 HEAD", true},
		{"tag -d denied", "git tag -d v1.0", true},
		{"tag --delete denied", "git tag --delete v1.0", true},
		{"abs path tag -d denied", "/usr/bin/git tag -d v1.0", true},
		{"tag create in compound denied", "git tag -l && git tag v2.0", true},
		{"tag create in bash -c denied", `bash -c "git tag v1.0"`, true},

		// A dynamic argument could be a name or -d, so it is a deny, even
		// after -l.
		{"tag dynamic argument denied", `git tag "$X"`, true},
		{"tag -l dynamic pattern denied", `git tag -l "$X"`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantDecision(t, tt.cmd, tt.wantErr) })
	}
}

func TestGlobalFlagDynamicValue(t *testing.T) {
	withExtras(t)
	tests := []struct {
		name    string
		cmd     string
		wantErr bool
	}{
		// Safe global flags with a variable value no longer stall subcommand
		// resolution — the dotfiles bare-repo pattern.
		{"git-dir dynamic + status", `git --git-dir="$D" status`, false},
		{"git-dir + work-tree dynamic + status", `git --git-dir="$D" --work-tree="$HOME" status`, false},
		{"git-dir dynamic + log flags", `git --git-dir="$D" log --oneline -n 5`, false},
		{"attached -C dynamic + status", `git -C"$D" status`, false},
		{"separate -C dynamic + status", `git -C "$D" status`, false},
		{"separate git-dir dynamic + status", `git --git-dir "$D" status`, false},
		{"literal git-dir + status", "git --git-dir=/srv/.dotfiles status", false},

		// The subcommand is still enforced past a dynamic flag value.
		{"git-dir dynamic + push denied", `git --git-dir="$D" push`, true},
		{"git-dir dynamic + commit denied", `git --git-dir="$D" commit -m x`, true},
		{"git-dir dynamic + dynamic subcommand denied", `git --git-dir="$D" "$sub"`, true},

		// Exec-injecting global flags are still caught by name, dynamic value or not.
		{"-c dynamic value denied", `git -c core.pager="$X" status`, true},
		{"--exec-path dynamic denied", `git --exec-path="$X" status`, true},
		{"--config-env dynamic denied", `git --config-env="$X" log`, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) { wantDecision(t, tt.cmd, tt.wantErr) })
	}
}

func TestEmittedJSONShape(t *testing.T) {
	var buf bytes.Buffer
	if err := json.NewEncoder(&buf).Encode(denyOutput("test reason")); err != nil {
		t.Fatal(err)
	}
	want := `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"git-allowlist: test reason"}}` + "\n"
	if got := buf.String(); got != want {
		t.Errorf("encoded JSON =\n  got: %s\n want: %s", got, want)
	}
}
