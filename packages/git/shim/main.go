// Command git is a PATH shim that denies any git invocation whose subcommand
// is not in the allowlist, and otherwise exec's the real git binary. It is
// installed first on PATH for the Claude Code session by the claude wrapper,
// so any PATH-resolved `git` call (from bash, Python subprocess, Make, …)
// passes through the shim before reaching the real binary.
//
// # Policy
//
// The first non-flag positional argument is the subcommand. The allowlist and
// the rules on top of it are package policy's (internal/policy), shared with
// git-allowlist-hook, which builds with the same extras (main.extras below):
// the subcommand must be allowed; global flags that inject
// config (`-c`, `--config-env`, `--exec-path`) and subcommand-local flags that
// run a command are rejected; `git config`, `git remote`, `git branch` and
// `git tag` are read-only.
// The shim adds what only an exec can: the exec-capable environment variables
// (GIT_EXTERNAL_DIFF, GIT_SSH_COMMAND, GIT_PAGER, GIT_CONFIG_*, editors,
// askpass, …) are stripped from the environment before exec, and GIT_PAGER is
// forced to `cat` so neither the environment nor a malicious core.pager in
// on-disk config can run a pager command.
//
// Residual, out of scope here: an attacker who can already write files can
// plant exec-capable keys in a repo's own .git/config, or invoke an
// absolute-path git through a wrapper the shim never sees
// (`env … /usr/bin/git …`); those require a separate write/exec primitive.
package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"

	"git-allowlist/internal/policy"
)

// realGit is the absolute path to the real git binary. Set at build time via
// `-ldflags "-X main.realGit=${pkgs.git}/bin/git"`.
var realGit string

// extras are the subcommands this build allows on top of the defaults,
// comma-separated. Set at build time via `-ldflags "-X main.extras=add,fetch"`.
var extras string

func main() {
	if realGit == "" {
		fmt.Fprintln(os.Stderr, "git-shim: realGit not configured at build time")
		os.Exit(128)
	}
	if err := policy.SetExtras(policy.ParseExtras(extras)); err != nil {
		fmt.Fprintf(os.Stderr, "git-shim: denied: the allowlist built into this binary is invalid: %v\n", err)
		os.Exit(128)
	}
	args := os.Args[1:]
	if err := check(args); err != nil {
		fmt.Fprintf(os.Stderr, "git-shim: denied: %v\n", err)
		os.Exit(128)
	}
	env := sanitizeEnv(os.Environ())
	if err := syscall.Exec(realGit, append([]string{"git"}, args...), env); err != nil {
		fmt.Fprintf(os.Stderr, "git-shim: exec %s: %v\n", realGit, err)
		os.Exit(128)
	}
}

// check finds the subcommand past any leading global flags, rejecting any
// exec-injecting global flag along the way, and verifies the subcommand and
// the arguments after it against the policy.
func check(args []string) error {
	i := 0
	for i < len(args) && strings.HasPrefix(args[i], "-") {
		name, _, hasValue := strings.Cut(args[i], "=")
		n, err := policy.GlobalFlag(name, hasValue)
		if err != nil {
			return err
		}
		i += n
	}
	if i >= len(args) {
		return policy.ErrNoSubcommand
	}
	rest := make([]policy.Arg, 0, len(args)-i-1)
	for _, a := range args[i+1:] {
		rest = append(rest, policy.LiteralArg(a))
	}
	return policy.CheckSubcommand(args[i], rest)
}

// sanitizeEnv returns env with the exec-capable git variables removed and
// GIT_PAGER forced to a non-executing pager. GIT_PAGER=cat is the
// highest-precedence pager source, so it also overrides a malicious core.pager
// set in any on-disk config.
func sanitizeEnv(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); !policy.DangerousEnv(name) {
			out = append(out, kv)
		}
	}
	return append(out, "GIT_PAGER=cat")
}
