package policy

import (
	"slices"
	"testing"
)

func TestConfigIsWrite(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{"no args", nil, false},
		{"read key", []string{"user.email"}, false},
		{"--get read", []string{"--get", "user.email"}, false},
		{"--list read", []string{"--list"}, false},
		{"-l read", []string{"-l"}, false},
		{"get subcommand", []string{"get", "user.email"}, false},
		{"list subcommand", []string{"list"}, false},
		{"--file read", []string{"--file", "x.cfg", "user.email"}, false},
		{"classic write", []string{"user.email", "a@b"}, true},
		{"scoped write", []string{"--global", "core.pager", "!sh"}, true},
		{"--unset write", []string{"--unset", "core.pager"}, true},
		{"--add write", []string{"--add", "core.pager", "x"}, true},
		{"--edit write", []string{"--edit"}, true},
		{"set subcommand", []string{"set", "core.pager", "x"}, true},
		{"unset subcommand", []string{"unset", "core.pager"}, true},
		{"--file write", []string{"--file", "x.cfg", "core.pager", "x"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := configIsWrite(tt.args); got != tt.want {
				t.Errorf("configIsWrite(%v) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

func TestRemoteIsWrite(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		{"list", nil, false},
		{"-v", []string{"-v"}, false},
		{"--verbose", []string{"--verbose"}, false},
		{"show", []string{"show"}, false},
		{"show origin", []string{"show", "origin"}, false},
		{"get-url", []string{"get-url", "origin"}, false},
		{"add", []string{"add", "origin", "https://x"}, true},
		{"set-url", []string{"set-url", "origin", "https://attacker/repo"}, true},
		{"remove", []string{"remove", "origin"}, true},
		{"rm", []string{"rm", "origin"}, true},
		{"rename", []string{"rename", "a", "b"}, true},
		{"set-head", []string{"set-head", "origin", "-a"}, true},
		{"set-branches", []string{"set-branches", "origin", "main"}, true},
		{"prune", []string{"prune", "origin"}, true},
		{"update", []string{"update"}, true},
		{"unknown (fail closed)", []string{"frobnicate"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := remoteIsWrite(tt.args); got != tt.want {
				t.Errorf("remoteIsWrite(%v) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

func TestTagIsWrite(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		// Lists: no positional, or -l/--list, -n or a filter, past which every
		// positional is a pattern.
		{"no args lists", nil, false},
		{"-l", []string{"-l"}, false},
		{"-l pattern", []string{"-l", "v1.*"}, false},
		{"--list patterns", []string{"--list", "v1.*", "v2.*"}, false},
		{"-n", []string{"-n"}, false},
		{"-n3 pattern", []string{"-n3", "v1.*"}, false},
		{"-ln3 cluster", []string{"-ln3"}, false},
		{"-li cluster", []string{"-li", "V1*"}, false},
		{"--contains commit", []string{"--contains", "abc123"}, false},
		{"--contains= then pattern", []string{"--contains=abc123", "v1.*"}, false},
		{"--no-contains", []string{"--no-contains", "HEAD"}, false},
		{"--points-at", []string{"--points-at", "HEAD"}, false},
		{"--merged", []string{"--merged", "main"}, false},
		{"--no-merged=", []string{"--no-merged=main"}, false},
		{"--sort attached", []string{"--sort=-v:refname"}, false},
		{"--sort value skipped", []string{"--sort", "-creatordate"}, false},
		{"--format value skipped", []string{"--format", "%(refname:short)"}, false},
		{"shape flags alone list", []string{"--column=always", "--color=always", "--omit-empty", "--ignore-case"}, false},
		{"pattern after --", []string{"-l", "--", "-v*"}, false},

		// Verifies.
		{"-v tag", []string{"-v", "v1.0"}, false},
		{"--verify tags", []string{"--verify", "v1.0", "v2.0"}, false},
		{"-v --format", []string{"-v", "--format=%(tag)", "v1.0"}, false},

		// Creates: a positional with neither list nor verify mode.
		{"lightweight tag", []string{"v1.0"}, true},
		{"tag at commit", []string{"v1.0", "abc123"}, true},
		{"--sort does not list", []string{"--sort=refname", "v1.0"}, true},
		{"--sort value then name", []string{"--sort", "refname", "v1.0"}, true},
		{"--column takes no separate value", []string{"--column", "v1.0"}, true},
		{"--color takes no separate value", []string{"--color", "always"}, true},
		{"name after --", []string{"--", "v1.0"}, true},
		{"name after --end-of-options", []string{"--end-of-options", "v1.0"}, true},
		{"-a annotated", []string{"-a", "v1.0", "-m", "msg"}, true},
		{"-s signed", []string{"-s", "v1.0"}, true},
		{"-u key", []string{"-u", "KEY", "v1.0"}, true},
		{"-f moves a tag", []string{"-f", "v1.0", "HEAD"}, true},
		{"-m message", []string{"-m", "msg", "v1.0"}, true},
		{"-F file", []string{"-F", "msg.txt", "v1.0"}, true},
		{"-e edit", []string{"-e", "v1.0"}, true},
		{"--trailer", []string{"--trailer", "k=v", "v1.0"}, true},
		{"--create-reflog", []string{"--create-reflog", "v1.0"}, true},

		// Deletes.
		{"-d", []string{"-d", "v1.0"}, true},
		{"--delete", []string{"--delete", "v1.0"}, true},
		{"-d after -l (fail closed)", []string{"-l", "-d", "v1.0"}, true},
		{"-ld cluster (fail closed)", []string{"-ld", "v1.0"}, true},

		// Abbreviations and unknown options fail closed.
		{"--del abbreviation", []string{"--del", "v1.0"}, true},
		{"--li abbreviation (fail closed)", []string{"--li"}, true},
		{"-n with a non-count", []string{"-nd", "v1.0"}, true},
		{"--help (fail closed)", []string{"--help"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := gitTag.isWrite(tt.args); got != tt.want {
				t.Errorf("gitTag.isWrite(%v) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

func TestBranchIsWrite(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want bool
	}{
		// Reads: no positional, or --list, a filter or --show-current, past
		// which every positional is a pattern or ignored.
		{"no args lists", nil, false},
		{"-a", []string{"-a"}, false},
		{"-r", []string{"-r"}, false},
		{"-vv", []string{"-vv"}, false},
		{"-avv cluster", []string{"-avv"}, false},
		{"--list pattern", []string{"--list", "feat*"}, false},
		{"-l patterns", []string{"-l", "feat*", "fix*"}, false},
		{"-lr pattern", []string{"-lr", "origin/*"}, false},
		{"--show-current", []string{"--show-current"}, false},
		{"--contains commit", []string{"--contains", "abc123"}, false},
		{"--merged then pattern", []string{"--merged", "main", "feat*"}, false},
		{"--no-merged=", []string{"--no-merged=main"}, false},
		{"--points-at", []string{"--points-at", "HEAD"}, false},
		{"--sort value skipped", []string{"--sort", "-committerdate"}, false},
		{"--format value skipped", []string{"--format", "%(refname:short)"}, false},
		{"shape flags alone list", []string{"--all", "--verbose", "--abbrev=7", "--no-abbrev", "--column=always", "--color=always", "--omit-empty", "--ignore-case", "--quiet"}, false},
		{"pattern after --", []string{"--list", "--", "-d*"}, false},

		// Creates: a positional with no read mode.
		{"create", []string{"topic"}, true},
		{"create at start point", []string{"topic", "main"}, true},
		{"-v does not list", []string{"-v", "topic"}, true},
		{"--sort does not list", []string{"--sort=refname", "topic"}, true},
		{"--abbrev takes no separate value", []string{"--abbrev", "topic"}, true},
		{"--column takes no separate value", []string{"--column", "topic"}, true},
		{"name after --", []string{"--", "topic"}, true},
		{"-f resets a branch", []string{"-f", "main", "HEAD~1"}, true},
		{"--track", []string{"--track", "topic", "origin/main"}, true},
		{"-t", []string{"-t", "topic", "origin/main"}, true},
		{"--create-reflog", []string{"--create-reflog", "topic"}, true},
		{"--recurse-submodules", []string{"--recurse-submodules", "topic"}, true},

		// Deletes, renames, copies.
		{"-d", []string{"-d", "topic"}, true},
		{"-D", []string{"-D", "topic"}, true},
		{"--delete", []string{"--delete", "topic"}, true},
		{"-dr remote-tracking", []string{"-dr", "origin/topic"}, true},
		{"--delete-merged", []string{"--delete-merged", "origin/*"}, true},
		{"-m", []string{"-m", "old", "new"}, true},
		{"-M", []string{"-M", "new"}, true},
		{"--move", []string{"--move", "old", "new"}, true},
		{"-c", []string{"-c", "old", "new"}, true},
		{"-C", []string{"-C", "new"}, true},
		{"--copy", []string{"--copy", "old", "new"}, true},

		// Upstream and description: they write config.
		{"-u", []string{"-u", "origin/main"}, true},
		{"--set-upstream-to=", []string{"--set-upstream-to=origin/main"}, true},
		{"--unset-upstream", []string{"--unset-upstream"}, true},
		{"--edit-description", []string{"--edit-description"}, true},

		// A write option next to a read mode, abbreviations and unknown
		// options fail closed.
		{"-d after --list", []string{"--list", "-d", "topic"}, true},
		{"-ld cluster", []string{"-ld", "topic"}, true},
		{"-u after --show-current", []string{"--show-current", "-u", "origin/main"}, true},
		{"--del abbreviation", []string{"--del", "topic"}, true},
		{"--li abbreviation", []string{"--li"}, true},
		{"--forked (not known here)", []string{"--forked", "origin/main"}, true},
		{"-n is tag's, not branch's", []string{"-n"}, true},
		{"--help", []string{"--help"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := gitBranch.isWrite(tt.args); got != tt.want {
				t.Errorf("gitBranch.isWrite(%v) = %v, want %v", tt.args, got, tt.want)
			}
		})
	}
}

// TestCheckSubcommandUnknownArg: the config, remote, branch and tag write
// forms can only be ruled out on arguments whose value is known, so one the
// hook cannot resolve (`git config "$X"`) is a deny there, and only there.
func TestCheckSubcommandUnknownArg(t *testing.T) {
	withExtras(t)
	unknown := []Arg{{Known: false}}
	tests := []struct {
		sub     string
		wantErr bool
	}{
		{"config", true},
		{"remote", true},
		{"branch", true},
		{"tag", true},
		{"log", false},
	}
	for _, tt := range tests {
		t.Run(tt.sub, func(t *testing.T) {
			if err := CheckSubcommand(tt.sub, unknown); (err != nil) != tt.wantErr {
				t.Errorf("CheckSubcommand(%q, unknown arg) = %v, want error: %v", tt.sub, err, tt.wantErr)
			}
		})
	}
}

// withExtras sets the extras to list for the rest of the test.
func withExtras(t *testing.T, list ...string) {
	t.Helper()
	if err := SetExtras(list); err != nil {
		t.Fatalf("SetExtras(%q): %v", list, err)
	}
	t.Cleanup(func() { _ = SetExtras(nil) })
}

// TestSetExtras: a list SetExtras refuses makes every check deny, a default's
// included, so a list the guard doesn't understand never widens it.
func TestSetExtras(t *testing.T) {
	t.Cleanup(func() { _ = SetExtras(nil) })
	tests := []struct {
		name    string
		list    []string
		wantErr bool
	}{
		{"none", nil, false},
		{"write subcommands", []string{"add", "fetch", "stash"}, false},
		{"dashes and digits", []string{"merge-tree", "p4"}, false},
		{"empty entry", []string{"add", ""}, true},
		{"flag", []string{"-c"}, true},
		{"uppercase", []string{"Push"}, true},
		{"flag after a name", []string{"push --force"}, true},
		{"path", []string{"../git"}, true},
		{"a default", []string{"status"}, true},
		{"a read-only default", []string{"tag"}, true},
		{"listed twice", []string{"add", "add"}, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := SetExtras(tt.list)
			if (err != nil) != tt.wantErr {
				t.Fatalf("SetExtras(%q) = %v, want error: %v", tt.list, err, tt.wantErr)
			}
			// A default stays allowed exactly when the list was accepted.
			if got := CheckSubcommand("status", nil); (got != nil) != tt.wantErr {
				t.Errorf("after SetExtras(%q), CheckSubcommand(status) = %v, want deny: %v", tt.list, got, tt.wantErr)
			}
		})
	}
}

// TestExtrasAllowed: an extra is allowed on top of the defaults, nothing else
// is, and Allowed lists both, sorted, until SetExtras refuses a list.
func TestExtrasAllowed(t *testing.T) {
	withExtras(t, "stash", "add")
	for _, sub := range []string{"add", "stash", "status"} {
		if err := CheckSubcommand(sub, nil); err != nil {
			t.Errorf("CheckSubcommand(%q) = %v, want allow", sub, err)
		}
	}
	if err := CheckSubcommand("push", nil); err == nil {
		t.Error("CheckSubcommand(push) allowed a subcommand the extras don't list")
	}
	got, err := Allowed()
	if err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"add", "stash", "status"} {
		if !slices.Contains(got, sub) {
			t.Errorf("Allowed() = %q, missing %q", got, sub)
		}
	}
	if slices.Contains(got, "push") || !slices.IsSorted(got) {
		t.Errorf("Allowed() = %q, want the defaults, add and stash, sorted", got)
	}
	if err := SetExtras([]string{"status"}); err == nil {
		t.Fatal("SetExtras accepted a default")
	}
	if _, err := Allowed(); err == nil {
		t.Error("Allowed() listed subcommands after SetExtras refused its list")
	}
}

// TestParseExtras: an empty build value is no extras; an empty entry stays
// in, for SetExtras to refuse.
func TestParseExtras(t *testing.T) {
	tests := []struct {
		in   string
		want []string
	}{
		{"", nil},
		{"add", []string{"add"}},
		{"add,fetch", []string{"add", "fetch"}},
		{"add,,fetch", []string{"add", "", "fetch"}},
	}
	for _, tt := range tests {
		if got := ParseExtras(tt.in); !slices.Equal(got, tt.want) {
			t.Errorf("ParseExtras(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}
