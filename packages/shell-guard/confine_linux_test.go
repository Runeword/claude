package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"unsafe"
)

const (
	childHomeVar = "CLAUDE_SHELL_GUARD_TEST_HOME"
	// childUnlistableVar has the child leave only home listable first.
	childUnlistableVar = "CLAUDE_SHELL_GUARD_TEST_UNLISTABLE"
	// noLandlock is the child's exit status when the kernel has no Landlock.
	noLandlock = 3
	// accessReadDir is Landlock's right to list a folder (linux/landlock.h),
	// which the guard leaves alone.
	accessReadDir = 1 << 3
)

// TestConfine runs this test binary again as a child that confines itself and
// tries writes in and beside a protected folder: once where it can list every
// folder, and once where it can list only home and what it holds, as in an
// OpenShell sandbox, whose Landlock domain leaves / and /home unlistable.
func TestConfine(t *testing.T) {
	if home := os.Getenv(childHomeVar); home != "" {
		os.Exit(child(home, os.Getenv(childUnlistableVar) != ""))
	}
	want := []struct{ op, listable, unlistable string }{
		{"read a memory file", "allowed", "allowed"},
		{"write a memory file", "denied", "denied"},
		{"create a memory file", "denied", "denied"},
		{"remove a memory file", "denied", "denied"},
		{"create a project", "denied", "denied"},
		{"move a file into memory", "denied", "denied"},
		{"write a repo file", "allowed", "allowed"},
		{"create a repo file", "allowed", "allowed"},
		{"write a file in the profile", "allowed", "allowed"},
		{"create a file in the profile", "denied", "denied"},
		{"create a file in the working directory", "allowed", "allowed"},
		{"create a temporary file", "allowed", "allowed"},
		{"write /dev/null", "allowed", "allowed"},
		{"create a file beside home", "allowed", "denied"},
	}
	for _, unlistable := range []bool{false, true} {
		name := "listable"
		if unlistable {
			name = "unlistable"
		}
		t.Run(name, func(t *testing.T) {
			got := runChild(t, unlistable)
			for _, w := range want {
				verdict := w.listable
				if unlistable {
					verdict = w.unlistable
				}
				if got[w.op] != verdict {
					t.Errorf("%s: %q, want %q", w.op, got[w.op], verdict)
				}
			}
		})
	}
}

// runChild lays out a folder that holds home, the working directory, the
// temporary folder and another folder, runs the child there, and returns what
// it printed: each operation and its verdict.
func runChild(t *testing.T, unlistable bool) map[string]string {
	t.Helper()
	root := tempDir(t)
	home := filepath.Join(root, "home")
	mkdirs(t, root, "home/.claude-1/projects/p/memory", "home/repo", "work", "tmp", "other")
	touch(t, home, ".claude-1/projects/p/memory/MEMORY.md", ".claude-1/settings.json", "repo/main.go")
	cmd := exec.Command(os.Args[0], "-test.run=^TestConfine$")
	cmd.Env = append(os.Environ(), childHomeVar+"="+home, "TMPDIR="+filepath.Join(root, "tmp"))
	if unlistable {
		cmd.Env = append(cmd.Env, childUnlistableVar+"=1")
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == noLandlock {
		t.Skipf("no Landlock here: %s", stderr.String())
	}
	if err != nil {
		t.Fatalf("child: %v\n%s%s", err, out, stderr.String())
	}
	got := make(map[string]string)
	scanner := bufio.NewScanner(bytes.NewReader(out))
	for scanner.Scan() {
		if name, verdict, ok := strings.Cut(scanner.Text(), ": "); ok {
			got[name] = verdict
		}
	}
	return got
}

// child confines itself as the guard does, with home's .claude-1 as the
// profile and the work folder beside home as its working directory, then tries
// each operation and prints whether it was allowed. Unlistable, it first
// leaves only home and what it holds listable.
func child(home string, unlistable bool) int {
	runtime.LockOSThread()
	root := filepath.Dir(home)
	if err := os.Chdir(filepath.Join(root, "work")); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	var err error
	if unlistable {
		err = listOnlyBeneath(home)
	}
	if err == nil {
		err = confine(protectedDirs(home, filepath.Join(home, ".claude-1")), shellPaths())
	}
	if errors.Is(err, errUnavailable) {
		fmt.Fprintln(os.Stderr, err)
		return noLandlock
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	memory := filepath.Join(home, ".claude-1/projects/p/memory")
	write := func(path string) func() error {
		return func() error { return os.WriteFile(path, []byte("y\n"), 0o600) }
	}
	ops := []struct {
		name string
		do   func() error
	}{
		{"read a memory file", func() error { _, err := os.ReadFile(filepath.Join(memory, "MEMORY.md")); return err }},
		{"write a memory file", write(filepath.Join(memory, "MEMORY.md"))},
		{"create a memory file", write(filepath.Join(memory, "new.md"))},
		{"remove a memory file", func() error { return os.Remove(filepath.Join(memory, "MEMORY.md")) }},
		{"create a project", func() error { return os.Mkdir(filepath.Join(home, ".claude-1/projects/q"), 0o700) }},
		{"move a file into memory", func() error {
			return os.Rename(filepath.Join(home, "repo/main.go"), filepath.Join(memory, "main.go"))
		}},
		{"write a repo file", write(filepath.Join(home, "repo/main.go"))},
		{"create a repo file", write(filepath.Join(home, "repo/new.go"))},
		{"write a file in the profile", write(filepath.Join(home, ".claude-1/settings.json"))},
		{"create a file in the profile", write(filepath.Join(home, ".claude-1/new.json"))},
		{"create a file in the working directory", write(filepath.Join(root, "work/new"))},
		{"create a temporary file", write(filepath.Join(root, "tmp/new"))},
		{"write /dev/null", write(os.DevNull)},
		{"create a file beside home", write(filepath.Join(root, "other/new"))},
	}
	for _, op := range ops {
		fmt.Printf("%s: %s\n", op.name, verdict(op.do()))
	}
	return 0
}

// listOnlyBeneath leaves every folder but dir and what it holds unlistable,
// with a Landlock domain that handles listing alone, as OpenShell's lets a
// sandbox list only the folders its policy names.
func listOnlyBeneath(dir string) error {
	attr := rulesetAttr{handledAccessFS: accessReadDir}
	ruleset, _, errno := syscall.Syscall(sysLandlockCreateRuleset, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr), 0)
	if errno != 0 {
		return fmt.Errorf("%w: %v", errUnavailable, errno)
	}
	defer func() { _ = syscall.Close(int(ruleset)) }()
	allow(int(ruleset), dir, accessReadDir)
	if _, _, errno := syscall.RawSyscall(syscall.SYS_PRCTL, prSetNoNewPrivs, 1, 0); errno != 0 {
		return fmt.Errorf("setting no_new_privs: %w", errno)
	}
	if _, _, errno := syscall.Syscall(sysLandlockRestrictSelf, ruleset, 0, 0); errno != 0 {
		return fmt.Errorf("enforcing the Landlock ruleset: %w", errno)
	}
	return nil
}

func verdict(err error) string {
	switch {
	case err == nil:
		return "allowed"
	case errors.Is(err, fs.ErrPermission), errors.Is(err, syscall.EXDEV):
		return "denied"
	}
	return "failed: " + err.Error()
}
