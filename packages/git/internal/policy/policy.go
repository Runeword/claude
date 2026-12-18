// Package policy is the git subcommand allowlist that git-shim and
// git-allowlist-hook both enforce: the shim on every git found through PATH,
// the hook on a git that a Bash command runs by path, which never reaches the
// shim. Each front end walks the global flags with GlobalFlag and hands the
// subcommand and the arguments after it to CheckSubcommand, so the rules, and
// the reason each denial gives, are decided here once.
//
// A subcommand must be in a small read-only default set, or among the extras
// the binary's build compiled in (SetExtras). On top of that, the avenues that
// turn an allowed subcommand into arbitrary code execution are closed:
//
//   - Global flags that inject config or relocate git's helper search path
//     (`-c key=value`, `--config-env`, `--exec-path`) are rejected. They let
//     `git -c core.fsmonitor=<cmd> status` run <cmd> through a read subcommand.
//   - Subcommand-local flags that run a command are denied even for an allowed
//     subcommand: --upload-pack/--receive-pack/--exec (any subcommand, e.g.
//     `git fetch --upload-pack=<cmd>` runs <cmd>), rebase `-x`/`-i`, grep `-O`.
//   - `git config` and `git remote` are permitted for reads only: a single
//     `git config core.pager '!cmd'` plants persistent code execution that
//     fires on the next allowed read.
//   - `git branch` and `git tag` are permitted for reads only too: they list
//     (and tag verifies), and never create, move, rename, copy, delete or sign
//     a ref, nor set a branch's upstream.
//   - Exec-capable environment variables (DangerousEnv): the shim strips them
//     before exec, the hook denies them as an assignment on the call.
//
// Other subcommand-specific flags past the subcommand are NOT inspected:
// allowlisting a subcommand trusts the rest of its flags (e.g. allowing `push`
// allows `push --force`).
//
// # Extras
//
// The subcommands allowed on top of the defaults are compiled into each
// binary: its build passes them with -ldflags, and the binary hands them to
// SetExtras before it checks anything. Nothing at run time can change them,
// neither a file nor the environment of whatever runs git. SetExtras refuses
// a list it doesn't understand, and every check then denies, so such a list
// never widens what is allowed; the build runs the binaries on their list, so
// it fails rather than ship one.
package policy

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

var (
	// The subcommands every build allows: those that only read. config,
	// remote, branch and tag are restricted to their read forms
	// (CheckSubcommand), and grep loses -O.
	defaultAllowed = map[string]struct{}{
		"status": {}, "diff": {}, "log": {}, "show": {}, "branch": {},
		"rev-parse": {}, "config": {}, "remote": {}, "ls-files": {}, "blame": {},
		"tag": {}, "version": {}, "rev-list": {}, "merge-base": {}, "ls-tree": {},
		"cat-file": {}, "check-ignore": {}, "grep": {}, "patch-id": {},
		"for-each-ref": {},
	}
	// Global flags that consume the next argument as their value but are safe
	// (they relocate the repo/cwd, they do not execute anything). They are
	// skipped so the subcommand check sees the subcommand, not the flag's
	// value; their values are not inspected.
	globalFlagsWithArg = map[string]struct{}{
		"-C": {}, "--git-dir": {}, "--work-tree": {}, "--namespace": {},
	}
	// Global flags that can inject command execution: `-c name=value` sets an
	// arbitrary config key (e.g. core.fsmonitor=<cmd>), `--config-env` does the
	// same sourcing the value from an env var, and `--exec-path` redirects where
	// git looks for its helper programs. None has a legitimate use in a
	// read-only allowlist, so any of them is a deny.
	execInjectingFlags = map[string]struct{}{
		"-c": {}, "--config-env": {}, "--exec-path": {},
	}
	// Subcommand-local flags that run an arbitrary command under every
	// subcommand that accepts them, denied after any allowed subcommand:
	// --upload-pack/--receive-pack name the program that "serves" a fetch/push
	// (git fetch --upload-pack=<cmd> runs <cmd> locally); --exec is rebase's
	// per-commit exec and push's --receive-pack alias.
	execFlagNames = map[string]struct{}{
		"--upload-pack": {}, "--receive-pack": {}, "--exec": {},
	}
	// Flags that are exec-capable only for a specific subcommand and benign
	// elsewhere (grep -i is case-insensitive, diff -O is an orderfile), matched
	// per subcommand. Letters match inside a short-flag cluster (-ix, -Ocmd).
	execFlagNamesBySub = map[string]map[string]struct{}{
		"rebase": {"--interactive": {}},
		"grep":   {"--open-files-in-pager": {}},
	}
	execFlagLettersBySub = map[string]string{
		"rebase": "xi", // -x runs a command per commit; -i opens the editor
		"grep":   "O",  // -O opens matches in an arbitrary pager command
	}
)

// git config read/write classification (see configIsWrite).
var (
	gitConfigWriteSubcommands = map[string]struct{}{
		"set": {}, "unset": {}, "unset-all": {}, "add": {}, "replace-all": {},
		"rename-section": {}, "remove-section": {}, "edit": {},
	}
	gitConfigReadSubcommands = map[string]struct{}{
		"get": {}, "get-all": {}, "get-regexp": {}, "get-urlmatch": {}, "list": {},
	}
	gitConfigWriteFlags = map[string]struct{}{
		"--add": {}, "--replace-all": {}, "--unset": {}, "--unset-all": {},
		"--rename-section": {}, "--remove-section": {}, "--edit": {}, "-e": {},
	}
	// config flags that consume the next token as a value; tracked so the value
	// is not miscounted as a positional argument (which would flip the
	// read-vs-write classification).
	gitConfigValueFlags = map[string]struct{}{
		"--file": {}, "-f": {}, "--blob": {}, "--default": {}, "--type": {}, "-t": {},
	}
)

// gitRemoteReadSubcommands are the `git remote` subcommands that only read.
// Everything else (add/remove/rename/set-url/set-head/set-branches/prune/
// update, or anything unrecognised) mutates a remote or refs — see
// remoteIsWrite.
var gitRemoteReadSubcommands = map[string]struct{}{
	"show": {}, "get-url": {},
}

// A listingCmd describes a subcommand that lists unless it is given a name, as
// git branch and git tag do: their first positional names a ref to create,
// unless an option chose a mode that only reads (listing, tag's verify,
// branch's --show-current). isWrite classifies a call against it. An option
// it does not know counts as a write: the ones that create, move, copy,
// delete or sign a ref or set an upstream, and any abbreviation git would
// expand.
type listingCmd struct {
	// modes are the long options that choose a mode that only reads: --list,
	// the filters that imply it, and the subcommand's other read modes. Past
	// one of them every positional is a pattern or a name to read, so a
	// filter's value needs no skipping.
	modes map[string]struct{}
	// values shape the output, and take the next token as their value unless
	// it is attached with "="; tracked so the value is not miscounted as a
	// positional.
	values map[string]struct{}
	// shapes shape the output and take a value only after "=", so the next
	// token stays a positional: `git tag --column v1` creates v1.
	shapes map[string]struct{}
	// modeLetters and shapeLetters are the short options of those classes.
	// count, when set, is a mode letter whose optional number is attached to
	// it (tag's -n, -n3).
	modeLetters, shapeLetters string
	count                     byte
}

var (
	// gitBranch lists, filters with --contains/--merged/--points-at and their
	// negations, and shows the current branch.
	gitBranch = listingCmd{
		modes: map[string]struct{}{
			"--list": {}, "--show-current": {}, "--contains": {}, "--no-contains": {},
			"--merged": {}, "--no-merged": {}, "--points-at": {},
		},
		values: map[string]struct{}{"--sort": {}, "--format": {}},
		shapes: map[string]struct{}{
			"--all": {}, "--remotes": {}, "--verbose": {}, "--quiet": {},
			"--abbrev": {}, "--no-abbrev": {}, "--column": {}, "--no-column": {},
			"--color": {}, "--no-color": {}, "--ignore-case": {}, "--omit-empty": {},
		},
		modeLetters:  "l",
		shapeLetters: "arvqi",
	}
	// gitTag lists, filters with --contains/--merged/--points-at and their
	// negations, and verifies; -n lists with each tag's message.
	gitTag = listingCmd{
		modes: map[string]struct{}{
			"--list": {}, "--verify": {}, "--contains": {}, "--no-contains": {},
			"--merged": {}, "--no-merged": {}, "--points-at": {},
		},
		values: map[string]struct{}{"--sort": {}, "--format": {}},
		shapes: map[string]struct{}{
			"--column": {}, "--no-column": {}, "--color": {}, "--no-color": {},
			"--ignore-case": {}, "--omit-empty": {},
		},
		modeLetters:  "lv",
		shapeLetters: "i",
		count:        'n',
	}
)

// dangerousGitEnv are environment variables that let git execute arbitrary
// commands (editors, pagers, diff/ssh/proxy/askpass helpers) or inject config
// (GIT_CONFIG_*).
var dangerousGitEnv = map[string]struct{}{
	"GIT_EXTERNAL_DIFF":     {},
	"GIT_SSH":               {},
	"GIT_SSH_COMMAND":       {},
	"GIT_PROXY_COMMAND":     {},
	"GIT_ASKPASS":           {},
	"GIT_EDITOR":            {},
	"GIT_SEQUENCE_EDITOR":   {},
	"GIT_PAGER":             {},
	"PAGER":                 {},
	"GIT_CONFIG":            {},
	"GIT_CONFIG_GLOBAL":     {},
	"GIT_CONFIG_SYSTEM":     {},
	"GIT_CONFIG_COUNT":      {},
	"GIT_CONFIG_PARAMETERS": {},
}

// dangerousGitEnvPrefixes covers the numbered GIT_CONFIG_KEY_<n> /
// GIT_CONFIG_VALUE_<n> family, which is equivalent to a string of `-c` flags.
var dangerousGitEnvPrefixes = []string{
	"GIT_CONFIG_KEY_",
	"GIT_CONFIG_VALUE_",
}

// ErrNoSubcommand denies a git call that holds nothing past its global flags.
var ErrNoSubcommand = errors.New("git invoked without a subcommand")

// GlobalFlag vets one global flag ahead of the subcommand, given its name (the
// part before any `=`) and whether its value is attached to it. It returns
// how many arguments the flag takes up: 2 for a safe flag whose value is the
// next argument (`--git-dir DIR`), else 1. A flag that can inject command
// execution is an error.
func GlobalFlag(name string, hasValue bool) (int, error) {
	if _, bad := execInjectingFlags[name]; bad {
		return 0, fmt.Errorf("global flag %q can inject command execution and is not allowed", name)
	}
	if _, takesArg := globalFlagsWithArg[name]; takesArg && !hasValue {
		return 2, nil
	}
	return 1, nil
}

// Arg is what a front end knows about one argument after the subcommand.
type Arg struct {
	// Flag is the name (the part before any `=`) of an argument that starts
	// with a literal `-`, and empty for any other argument.
	Flag string
	// Value is the whole argument, when Known.
	Value string
	// Known is false for an argument whose value depends on an expansion the
	// front end cannot resolve.
	Known bool
}

// LiteralArg is the Arg of an argument whose value is known, as every argv
// entry is.
func LiteralArg(s string) Arg {
	a := Arg{Value: s, Known: true}
	if strings.HasPrefix(s, "-") {
		a.Flag, _, _ = strings.Cut(s, "=")
	}
	return a
}

// CheckSubcommand verifies sub against the allowlist, and the arguments after
// it against the flags that run a command and the write forms of config,
// remote, branch and tag. Those write forms can only be ruled out on known
// arguments, so an unknown one makes a config, remote, branch or tag call a
// deny.
func CheckSubcommand(sub string, args []Arg) error {
	if extrasErr != nil {
		return fmt.Errorf("the allowlist built into this binary is invalid, so it allows nothing: %w", extrasErr)
	}
	if !allowed(sub) {
		return fmt.Errorf("%q is not in the allowlist", "git "+sub)
	}
	if flag, bad := execCapableFlag(sub, args); bad {
		return fmt.Errorf("git %s flag %q runs an arbitrary command and is not allowed", sub, flag)
	}
	switch sub {
	case "config":
		if values, ok := knownValues(args); !ok || configIsWrite(values) {
			return errors.New(`"git config" write/edit forms are not allowed (read-only config only)`)
		}
	case "remote":
		if values, ok := knownValues(args); !ok || remoteIsWrite(values) {
			return errors.New(`"git remote" write forms (add/remove/rename/set-url/…) are not allowed (read-only remote only)`)
		}
	case "branch":
		if values, ok := knownValues(args); !ok || gitBranch.isWrite(values) {
			return errors.New(`"git branch" write forms (a branch name without --list, -d, -D, -m, -c, -f, -u, …) are not allowed (read-only branch only: list or --show-current)`)
		}
	case "tag":
		if values, ok := knownValues(args); !ok || gitTag.isWrite(values) {
			return errors.New(`"git tag" write forms (a tag name without -l, -d, -a, -s, -f, …) are not allowed (read-only tag only: list or verify)`)
		}
	}
	return nil
}

// DangerousEnv reports whether an environment variable name is one of the
// exec-capable / config-injecting git variables.
func DangerousEnv(name string) bool {
	if _, ok := dangerousGitEnv[name]; ok {
		return true
	}
	for _, p := range dangerousGitEnvPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// execCapableFlag reports the first subcommand-local flag that would turn an
// (already-allowlisted) subcommand into arbitrary command execution — the
// surface the global -c/--exec-path check does not cover. It is why an
// otherwise-useful subcommand on the allowlist (fetch's --upload-pack, rebase's
// --exec, grep's -O) does not hand back the execution the allowlist removes.
// A standalone "--" ends option scanning; the rest are operands.
func execCapableFlag(sub string, args []Arg) (string, bool) {
	names := execFlagNamesBySub[sub]
	letters := execFlagLettersBySub[sub]
	for _, a := range args {
		name := a.Flag
		if name == "" {
			continue
		}
		if name == "--" {
			break
		}
		if _, bad := execFlagNames[name]; bad {
			return name, true
		}
		if _, bad := names[name]; bad {
			return name, true
		}
		if letters != "" && isShortCluster(name) && strings.ContainsAny(name[1:], letters) {
			return name, true
		}
	}
	return "", false
}

// isShortCluster reports whether name is a short-flag token (`-x`, `-ix`) as
// opposed to a long flag (`--foo`) or a non-flag.
func isShortCluster(name string) bool {
	return len(name) >= 2 && name[0] == '-' && name[1] != '-'
}

// knownValues returns the values of args, or false if any of them is not
// known.
func knownValues(args []Arg) ([]string, bool) {
	values := make([]string, 0, len(args))
	for _, a := range args {
		if !a.Known {
			return nil, false
		}
		values = append(values, a.Value)
	}
	return values, true
}

// configIsWrite reports whether a `git config` invocation (args are the
// tokens after "config") would create, change, delete, or open-in-editor any
// configuration — i.e. anything other than a pure read. Classification errs
// toward "write" when ambiguous, since a write is the dangerous case.
func configIsWrite(args []string) bool {
	positionals := 0
	firstPositional := ""
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if strings.HasPrefix(tok, "-") {
			name, _, hasValue := strings.Cut(tok, "=")
			if _, ok := gitConfigWriteFlags[name]; ok {
				return true
			}
			if _, ok := gitConfigValueFlags[name]; ok && !hasValue {
				i++ // skip the value so it is not counted as a positional
			}
			continue
		}
		if positionals == 0 {
			firstPositional = tok
		}
		positionals++
	}
	if _, ok := gitConfigWriteSubcommands[firstPositional]; ok {
		return true
	}
	if _, ok := gitConfigReadSubcommands[firstPositional]; ok {
		return false
	}
	// Classic form: `git config <name>` reads, `git config <name> <value>` writes.
	return positionals >= 2
}

// remoteIsWrite reports whether a `git remote` invocation (args are the
// tokens after "remote") would create, delete, rename, or repoint a remote (or
// prune/update refs). `git remote` and `git remote -v` list; `show` and
// `get-url` read; every other first positional — add, remove, rm, rename,
// set-url, set-head, set-branches, prune, update, or anything unrecognised — is
// treated as a write (fail closed).
func remoteIsWrite(args []string) bool {
	for _, tok := range args {
		if strings.HasPrefix(tok, "-") {
			continue // -v / --verbose and other list flags
		}
		_, read := gitRemoteReadSubcommands[tok]
		return !read // first positional decides
	}
	return false // no subcommand → lists remotes, read-only
}

// isWrite reports whether a call (args are the tokens after the subcommand)
// would create, move, copy, delete or sign a ref, or set an upstream — i.e.
// anything other than reading. It reads when no positional is given, or when
// an option chose a mode that only reads; otherwise its first positional names
// a ref to create. Any option c does not know counts as a write, so
// classification errs toward "write" when ambiguous.
func (c listingCmd) isWrite(args []string) bool {
	reads, positionals := false, 0
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if tok == "--" || tok == "--end-of-options" {
			positionals += len(args) - i - 1 // the rest are operands
			break
		}
		if !strings.HasPrefix(tok, "-") || tok == "-" {
			positionals++
			continue
		}
		if strings.HasPrefix(tok, "--") {
			name, _, hasValue := strings.Cut(tok, "=")
			switch {
			case inSet(c.modes, name):
				reads = true
			case inSet(c.values, name):
				if !hasValue {
					i++ // skip the value so it is not counted as a positional
				}
			case !inSet(c.shapes, name):
				return true // writes, or is unknown
			}
			continue
		}
		// A cluster of short options (-l, -avv, -ln3): any letter c does not
		// know — -d, -D, -m, -c, -f, -u, -a for tag, … — counts as a write.
		for j := 1; j < len(tok); j++ {
			switch l := tok[j]; {
			case c.count != 0 && l == c.count:
				if strings.Trim(tok[j+1:], "0123456789") != "" {
					return true
				}
				reads, j = true, len(tok) // the rest of the cluster is the count
			case strings.IndexByte(c.modeLetters, l) >= 0:
				reads = true
			case strings.IndexByte(c.shapeLetters, l) < 0:
				return true
			}
		}
	}
	return !reads && positionals > 0
}

// inSet reports whether k is a member of set.
func inSet(set map[string]struct{}, k string) bool {
	_, ok := set[k]
	return ok
}

// extras are the subcommands allowed on top of defaultAllowed, as the last
// SetExtras call accepted them; extrasErr is why it refused its list instead,
// which makes every check deny.
var (
	extras    map[string]struct{}
	extrasErr error
)

// ParseExtras splits the comma-separated list a build compiles in. An empty
// string is no extras; an empty entry stays in, for SetExtras to refuse.
func ParseExtras(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

// SetExtras sets the subcommands allowed on top of the defaults: each binary
// passes it the list its build compiled in, before it checks anything. Each
// entry must be a subcommand name that the defaults don't already allow,
// listed once. On a list it refuses, SetExtras returns why, and every check
// denies until it accepts another: a list the guard doesn't understand never
// widens what it allows.
func SetExtras(list []string) error {
	set := make(map[string]struct{}, len(list))
	for _, sub := range list {
		err := extraError(sub)
		if err == nil && inSet(set, sub) {
			err = fmt.Errorf("%q is listed twice", sub)
		}
		if err != nil {
			extras, extrasErr = nil, err
			return err
		}
		set[sub] = struct{}{}
	}
	extras, extrasErr = set, nil
	return nil
}

// extraError reports why sub can't be an extra, or nil when it can.
func extraError(sub string) error {
	if !isSubcommandName(sub) {
		return fmt.Errorf("%q is not a git subcommand name", sub)
	}
	if inSet(defaultAllowed, sub) {
		return fmt.Errorf("%q is allowed by default, so listing it adds nothing", sub)
	}
	return nil
}

// isSubcommandName reports whether s has the shape of a git subcommand: a
// lowercase letter, then lowercase letters, digits and dashes. It keeps
// flags, paths, spaces and empty entries out of the extras.
func isSubcommandName(s string) bool {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}

// Allowed returns every subcommand allowed, the defaults and the extras,
// sorted, or the error SetExtras refused its list with.
func Allowed() ([]string, error) {
	if extrasErr != nil {
		return nil, extrasErr
	}
	subs := make([]string, 0, len(defaultAllowed)+len(extras))
	for sub := range defaultAllowed {
		subs = append(subs, sub)
	}
	for sub := range extras {
		subs = append(subs, sub)
	}
	slices.Sort(subs)
	return subs, nil
}

// allowed reports whether sub is a default subcommand or an extra.
func allowed(sub string) bool {
	return inSet(defaultAllowed, sub) || inSet(extras, sub)
}
