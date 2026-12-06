// Command git-allowlist-hook is a Claude Code PreToolUse hook that denies any
// Bash-tool command which directly invokes git with a subcommand outside a
// small read-only allowlist. It emits a structured PreToolUse
// permissionDecision JSON document on stdout. Any internal error (malformed
// input, unparseable shell) maps to a deny, so the hook fails closed on
// parsing errors.
//
// # Policy
//
// The bash AST is walked and every command invocation is classified:
//
//   - A direct git call — Args[0] is "git" or any path whose basename is "git"
//     (e.g. "/usr/bin/git") — is checked against the allowlist git-shim
//     enforces too (package policy, internal/policy): its subcommand must be
//     allowed, and the avenues that turn an allowed subcommand into code
//     execution are denied — the global flags `-c key=value`, `--config-env`,
//     `--exec-path`; subcommand-local flags that run a command (`--upload-pack`,
//     `--receive-pack`, `--exec`; rebase `-x`/`-i`; grep `-O`); `git config`,
//     `git remote`, `git branch` and `git tag` write forms; and, here only, an
//     exec-capable environment assignment on the call (`GIT_EXTERNAL_DIFF=cmd
//     git diff`), which the shim strips instead.
//
//   - A git call smuggled behind a command runner is denied. `env`, `sudo`,
//     `doas` and `command` can run git under a reset or non-standard PATH
//     (sudo's secure_path, `command -p`), so any git argument — bare or a
//     slashed path — is denied. PATH-preserving runners (`xargs`, `nice`,
//     `timeout`, `nohup`, `flock`, …) still resolve a bare `git` through the
//     PATH shim, so for them only a *slashed* git path (which skips the shim)
//     is denied — a bare `git` word (e.g. as a grep pattern) is left alone.
//
//   - A command string passed to a shell with -c (`bash -c "/usr/bin/git
//     push"`) or to `eval` is re-parsed and re-checked under the same policy.
//
// Subcommand-specific flags past an allowed subcommand are NOT inspected:
// allowlisting a subcommand trusts all of its flags.
//
// # Relationship to the PATH git shim
//
// This hook and the PATH-based git shim (packages/git/shim) are
// complementary. The shim catches git resolved through PATH and strips
// exec-capable git environment variables at exec time, by virtue of being
// installed first on PATH. The hook catches what the shim cannot see: git
// invoked by an absolute/slashed path (PATH lookup is skipped, so the shim
// never runs), including such a path smuggled behind a wrapper or a `-c`
// string. A bare `git` run by a PATH-preserving wrapper stays the shim's
// responsibility; the hook does not duplicate it (and cannot, without
// re-implementing each wrapper's argument grammar). Not inspected by this hook:
// heredoc bodies, script files (`bash script.sh`), deeper wrapper/shell
// nestings, and dynamic strings whose value is not statically known.
//
// The subcommands it allows on top of the defaults are compiled in, the same
// list as the shim's (main.extras below); package policy describes them.
// `git-allowlist-hook --list` prints every subcommand it allows.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"mvdan.cc/sh/v3/syntax"

	"git-allowlist/internal/policy"
)

// Command runners that can hide a git invocation from the Args[0] check. See
// the package doc "Policy" section for how each class is treated.
var (
	// shimBypassRunners can execute git under a reset or non-standard PATH
	// (sudo's secure_path, `command -p`, `env PATH=…`), so even a bare `git`
	// argument can dodge the PATH shim. Any git argument — bare or slashed — is
	// denied.
	shimBypassRunners = map[string]struct{}{
		"sudo": {}, "doas": {}, "command": {}, "env": {},
	}
	// pathRunners exec their target through a normal PATH lookup, so a bare
	// `git` still resolves to the PATH shim and is caught at exec time. Only a
	// git given as a slashed path (which skips the shim) is denied here; a bare
	// `git` word (e.g. `timeout 5 grep git`) is not a git invocation for them.
	pathRunners = map[string]struct{}{
		"xargs": {}, "nice": {}, "nohup": {}, "timeout": {}, "stdbuf": {},
		"setsid": {}, "ionice": {}, "taskset": {}, "chrt": {}, "flock": {},
		"watch": {}, "time": {}, "exec": {}, "strace": {}, "ltrace": {},
		"unbuffer": {},
	}
	// shellRunners run a command string given with -c. That string is opaque to
	// the outer parser, so it is re-parsed and re-checked (this is what catches
	// `bash -c "/usr/bin/git push"`). `eval` is handled likewise in checkCall.
	shellRunners = map[string]struct{}{
		"sh": {}, "bash": {}, "dash": {}, "zsh": {}, "ksh": {},
		"mksh": {}, "ash": {},
	}
)

type hookInput struct {
	ToolName  string `json:"tool_name"`
	ToolInput struct {
		Command string `json:"command"`
	} `json:"tool_input"`
}

type hookOutput struct {
	HookSpecificOutput hookSpecificOutput `json:"hookSpecificOutput"`
}

type hookSpecificOutput struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision"`
	PermissionDecisionReason string `json:"permissionDecisionReason"`
}

// extras are the subcommands this build allows on top of the defaults,
// comma-separated. Set at build time via `-ldflags "-X main.extras=add,fetch"`.
var extras string

func main() {
	// A list the policy refuses makes every git call a deny, which decide
	// reports; --list reports the refusal itself.
	_ = policy.SetExtras(policy.ParseExtras(extras))
	if len(os.Args) > 1 {
		os.Exit(runArgs(os.Args[1:], os.Stdout, os.Stderr))
	}
	out := decide(os.Stdin)
	if out == nil {
		return
	}
	if err := json.NewEncoder(os.Stdout).Encode(out); err != nil {
		fmt.Fprintln(os.Stderr, "git-allowlist:", err)
		os.Exit(2)
	}
}

// runArgs runs the hook's one command-line form, --list: it writes every
// subcommand allowed, one per line, and returns 0, or 1 when the list built in
// is invalid. Claude Code runs the hook with no arguments; anything else is a
// usage error, 2, which blocks the call it vets.
func runArgs(args []string, stdout, stderr io.Writer) int {
	if len(args) != 1 || args[0] != "--list" {
		_, _ = fmt.Fprintln(stderr, "usage: git-allowlist-hook [--list]")
		return 2
	}
	subs, err := policy.Allowed()
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "git-allowlist: the allowlist built into this binary is invalid: %v\n", err)
		return 1
	}
	if _, err := io.WriteString(stdout, strings.Join(subs, "\n")+"\n"); err != nil {
		_, _ = fmt.Fprintln(stderr, "git-allowlist:", err)
		return 1
	}
	return 0
}

// decide returns nil to allow the tool call, or a deny payload to block it.
// Errors at any layer (input parse, shell parse, policy) are converted to
// denies so the hook fails closed.
func decide(r io.Reader) *hookOutput {
	in, err := parseInput(r)
	if err != nil {
		return denyOutput(fmt.Sprintf("parse hook input: %v", err))
	}
	// Empty tool_name is treated as Bash defensively: an emitter that omits
	// the field shouldn't be able to slip past the allowlist.
	if in.ToolName != "" && in.ToolName != "Bash" {
		return nil
	}
	if err := checkCommand(in.ToolInput.Command); err != nil {
		return denyOutput(err.Error())
	}
	return nil
}

func denyOutput(reason string) *hookOutput {
	return &hookOutput{
		HookSpecificOutput: hookSpecificOutput{
			HookEventName:            "PreToolUse",
			PermissionDecision:       "deny",
			PermissionDecisionReason: "git-allowlist: " + reason,
		},
	}
}

func parseInput(r io.Reader) (hookInput, error) {
	var in hookInput
	if err := json.NewDecoder(r).Decode(&in); err != nil {
		return hookInput{}, err
	}
	return in, nil
}

func checkCommand(cmd string) error {
	if strings.TrimSpace(cmd) == "" {
		return nil
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(cmd), "")
	if err != nil {
		return fmt.Errorf("failed to parse command: %w", err)
	}
	var policyErr error
	syntax.Walk(file, func(n syntax.Node) bool {
		if policyErr != nil {
			return false
		}
		call, ok := n.(*syntax.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		if err := checkCall(call); err != nil {
			policyErr = err
			return false
		}
		return true
	})
	return policyErr
}

// checkCall classifies and checks a single command invocation. A direct git
// call is policy-checked; a git call smuggled behind a command runner (`env`,
// `sudo`, `xargs`, …) or inside a shell `-c` / `eval` string — forms that would
// otherwise slip past the Args[0] check, and, when the git path is slashed,
// past the PATH shim too — is denied or recursively re-checked.
func checkCall(call *syntax.CallExpr) error {
	exe, ok := wordLiteral(call.Args[0])
	if !ok {
		// Dynamic executable (e.g. `$tool push`): nothing to classify
		// statically. Left to the PATH shim, as before.
		return nil
	}
	switch base := path.Base(exe); {
	case base == "git":
		return checkGitCall(call)
	case inSet(shimBypassRunners, base):
		return denyWrappedGit(call, base, false)
	case inSet(pathRunners, base):
		return denyWrappedGit(call, base, true)
	case base == "eval":
		return checkEvalCall(call)
	case inSet(shellRunners, base):
		return checkShellCall(call)
	}
	return nil
}

// denyWrappedGit denies a command runner that carries a git invocation among
// its arguments. When slashedOnly is set the runner preserves PATH, so a bare
// `git` still reaches the PATH shim and only a slashed git path (which skips
// the shim) is treated as a bypass; otherwise any git argument is denied.
func denyWrappedGit(call *syntax.CallExpr, runner string, slashedOnly bool) error {
	for _, arg := range call.Args[1:] {
		tok, ok := wordLiteral(arg)
		if !ok {
			continue
		}
		if path.Base(tok) != "git" {
			continue
		}
		if slashedOnly && !strings.ContainsRune(tok, '/') {
			continue
		}
		return fmt.Errorf("git invoked via %q bypasses the subcommand allowlist and is not allowed", runner)
	}
	return nil
}

// checkEvalCall re-checks the command that `eval` would run: its arguments
// joined by spaces, re-parsed under the same policy. A dynamic argument makes
// the result unknowable, so it is left to the shim (unchanged behaviour).
func checkEvalCall(call *syntax.CallExpr) error {
	parts, ok := literalArgs(call.Args[1:])
	if !ok {
		return nil
	}
	return checkCommand(strings.Join(parts, " "))
}

// checkShellCall re-checks the command string passed to a shell via -c (e.g.
// `bash -c "/usr/bin/git push"`), re-parsing it under the same policy. Only a
// statically literal string is inspected; a dynamic one is left to the shim.
func checkShellCall(call *syntax.CallExpr) error {
	args := call.Args[1:]
	for i, arg := range args {
		tok, ok := wordLiteral(arg)
		if !ok {
			continue
		}
		if !isDashC(tok) {
			continue
		}
		if i+1 >= len(args) {
			return nil
		}
		script, ok := wordLiteral(args[i+1])
		if !ok {
			return nil
		}
		return checkCommand(script)
	}
	return nil
}

// isDashC reports whether tok is a short-option cluster that contains `c`
// (`-c`, `-lc`, `-ec`, …) — the shell flag whose next argument is a command
// string to execute.
func isDashC(tok string) bool {
	if len(tok) < 2 || tok[0] != '-' || tok[1] == '-' {
		return false
	}
	return strings.ContainsRune(tok[1:], 'c')
}

// inSet reports whether k is a member of set.
func inSet(set map[string]struct{}, k string) bool {
	_, ok := set[k]
	return ok
}

// checkGitCall verifies a direct git CallExpr: it rejects exec-capable
// environment assignments and global flags, finds the subcommand past any
// leading global flags, and verifies the subcommand and the arguments after it
// against the policy.
func checkGitCall(call *syntax.CallExpr) error {
	// Exec-capable env assignments on the call itself, e.g.
	// `GIT_EXTERNAL_DIFF=cmd git diff`. The shim strips these for PATH-resolved
	// git, but an absolute-path git never reaches the shim, so deny here.
	for _, a := range call.Assigns {
		if a.Name != nil && policy.DangerousEnv(a.Name.Value) {
			return fmt.Errorf("environment assignment %q can inject command execution into git", a.Name.Value)
		}
	}

	args := call.Args[1:]
	i := 0
	for i < len(args) {
		name, hasValue, ok := wordFlag(args[i])
		if !ok {
			break // not a statically-known flag → subcommand position
		}
		// A safe global flag with a *separate* value (`--git-dir DIR`) consumes
		// the next token too. An attached value — `--git-dir=X`, or a dynamic
		// one embedded in the same word (`--git-dir="$D"`) — consumes only this
		// token. Reading the name from the leading literal is what lets a safe
		// flag with a variable value be skipped without stalling subcommand
		// resolution, while an exec-injecting flag is still caught by name.
		n, err := policy.GlobalFlag(name, hasValue)
		if err != nil {
			return err
		}
		i += n
	}
	if i >= len(args) {
		return policy.ErrNoSubcommand
	}
	sub, ok := wordLiteral(args[i])
	if !ok {
		return errors.New("cannot statically resolve git subcommand")
	}
	rest := make([]policy.Arg, 0, len(args)-i-1)
	for _, w := range args[i+1:] {
		flag, _, _ := wordFlag(w)
		value, known := wordLiteral(w)
		rest = append(rest, policy.Arg{Flag: flag, Value: value, Known: known})
	}
	return policy.CheckSubcommand(sub, rest)
}

// wordFlag inspects a word that begins with a literal dash and returns the flag
// name (the part before any `=`) and whether it carries an attached value. It
// handles fully literal words (including quoted `--flag=x`) and words whose
// value is an expansion (`--upload-pack=$x`, `--git-dir="$D"`, `-C"$D"`): the
// name is read from the leading literal, and a value expansion inside the same
// word counts as attached. So a flag cannot hide its name behind quoting or a
// variable, and a safe global flag with a dynamic value can be skipped without
// stalling subcommand resolution. ok is false when the word does not begin with
// a literal `-`.
func wordFlag(w *syntax.Word) (name string, hasValue, ok bool) {
	if s, lit := wordLiteral(w); lit {
		if !strings.HasPrefix(s, "-") {
			return "", false, false
		}
		name, _, hasValue = strings.Cut(s, "=")
		return name, hasValue, true
	}
	if len(w.Parts) > 0 {
		if lit, isLit := w.Parts[0].(*syntax.Lit); isLit && strings.HasPrefix(lit.Value, "-") {
			// The value expansion lives inside this same word, so it is attached.
			name, _, _ = strings.Cut(lit.Value, "=")
			return name, true, true
		}
	}
	return "", false, false
}

// literalArgs resolves a slice of words to their literal string values. ok is
// false if any word contains an expansion, so its value cannot be statically
// known.
func literalArgs(words []*syntax.Word) ([]string, bool) {
	out := make([]string, 0, len(words))
	for _, w := range words {
		s, ok := wordLiteral(w)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

// wordLiteral returns the static string value of a Word when every part is a
// literal (raw, single-quoted, or double-quoted with no expansions). It
// returns false if the word contains any parameter, command, or arithmetic
// expansion — in which case the value cannot be known without executing the
// shell.
func wordLiteral(w *syntax.Word) (string, bool) {
	var b strings.Builder
	for _, part := range w.Parts {
		switch p := part.(type) {
		case *syntax.Lit:
			b.WriteString(p.Value)
		case *syntax.SglQuoted:
			b.WriteString(p.Value)
		case *syntax.DblQuoted:
			for _, inner := range p.Parts {
				lit, ok := inner.(*syntax.Lit)
				if !ok {
					return "", false
				}
				b.WriteString(lit.Value)
			}
		default:
			return "", false
		}
	}
	return b.String(), true
}
