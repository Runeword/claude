package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	idD = "dddddddd-4444-4444-8444-dddddddddddd"
	idE = "eeeeeeee-5555-4555-8555-eeeeeeeeeeee"
	idF = "ffffffff-6666-4666-8666-ffffffffffff"
	idG = "abababab-7777-4777-8777-abababababab"
	idH = "cdcdcdcd-8888-4888-8888-cdcdcdcdcdcd"
)

// proc is a process of a fake /proc tree: what backup reads of it.
type proc struct {
	pid, ppid int
	comm      string
	state     byte // 'S' when unset
	tty       int
	env       []string
	args      []string
	cwd       string
	kids      []int
}

// addProc writes p into the fake /proc at root.
func addProc(t *testing.T, root string, p proc) {
	t.Helper()
	dir := filepath.Join(root, strconv.Itoa(p.pid))
	if err := os.MkdirAll(filepath.Join(dir, "task", strconv.Itoa(p.pid)), 0o755); err != nil {
		t.Fatal(err)
	}
	if p.state == 0 {
		p.state = 'S'
	}
	kids := make([]string, len(p.kids))
	for i, k := range p.kids {
		kids[i] = strconv.Itoa(k) + " "
	}
	files := map[string]string{
		"stat":    fmt.Sprintf("%d (%s) %c %d %d %d %d -1 4194560 0 0\n", p.pid, p.comm, p.state, p.ppid, p.pid, p.pid, p.tty),
		"environ": strings.Join(p.env, "\x00") + "\x00",
		"cmdline": strings.Join(p.args, "\x00") + "\x00",
		filepath.Join("task", strconv.Itoa(p.pid), "children"): strings.Join(kids, ""),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if p.cwd != "" {
		_ = os.Remove(filepath.Join(dir, "cwd"))
		if err := os.Symlink(p.cwd, filepath.Join(dir, "cwd")); err != nil {
			t.Fatal(err)
		}
	}
}

// conversation writes session id's transcript to profile config, for the
// directory cwd, titled by a prompt.
func conversation(t *testing.T, config, cwd, id, prompt string) string {
	t.Helper()
	path := filepath.Join(config, "projects", dirName(cwd), id+".jsonl")
	write(t, path, `{"type":"user","entrypoint":"cli","message":{"content":"`+prompt+`"},"sessionId":"`+id+`"}`)
	return path
}

// machine is a fake host: two profiles, the directories sessions run in, and
// a /proc of claudes in every state backup tells apart. At the first wait,
// each claude still running starts a process; one starts it before it
// exec's, and only names its session at the second.
type machine struct {
	h         host
	home      string
	a, b, c   string // directories
	waits     int
	fullTable bool // whether claudes list no children, as without CONFIG_PROC_CHILDREN
}

func newMachine(t *testing.T) *machine {
	t.Helper()
	m := &machine{home: t.TempDir()}
	m.a, m.b, m.c = filepath.Join(m.home, "work", "a"), filepath.Join(m.home, "work", "b"), filepath.Join(m.home, "work", "c")
	for _, d := range []string{m.a, m.b, m.c} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	one, two := filepath.Join(m.home, ".claude-1"), filepath.Join(m.home, ".claude-2")
	conversation(t, one, m.a, idA, "fix the build")
	conversation(t, two, m.b, idC, "rename the module")
	root := filepath.Join(m.home, "proc")
	claude := func(pid, ppid int, cwd string, env ...string) proc {
		return proc{pid: pid, ppid: ppid, comm: ".claude-wrapped", tty: 34816, cwd: cwd, env: env, args: []string{"claude"}}
	}
	procs := []proc{
		// The sandbox launcher execs bwrap in the tmux pane, whose child,
		// PID 1 of the namespace, starts claude; claude's MCP server was
		// started for a session /clear has replaced since.
		{pid: 10, ppid: 1, comm: "bwrap", tty: 34816},
		{pid: 11, ppid: 10, comm: "bwrap", tty: 34816},
		func() proc {
			p := claude(12, 11, m.a, "CLAUDE_CONFIG_DIR="+one, "CLAUDE_SANDBOX_ALLOW_GH=1", "CLAUDE_SANDBOX_ALLOW_JIRA=0", "CLAUDE_SANDBOX_NET_ALLOW=api.example.com")
			p.args = []string{"claude", "--settings", "s.json", "--plugin-dir", "/p/nix-lsp", "--plugin-dir=/p/figma-mcp", "--resume", idB}
			p.kids = []int{13}
			return p
		}(),
		{pid: 13, ppid: 12, comm: "node", tty: 34816, env: []string{sessionVar + "=" + idB}},
		// A claude started by a claude: `claude -p` in the Bash tool.
		{pid: 30, ppid: 13, comm: "claude", tty: 34816, cwd: m.a, env: []string{"CLAUDE_CONFIG_DIR=" + one}},
		// The background agents' daemon has no terminal.
		{pid: 40, ppid: 1, comm: "claude", cwd: m.a, env: []string{"CLAUDE_CONFIG_DIR=" + one}},
		claude(20, 1, m.b, "CLAUDE_CONFIG_DIR="+two+"/"),
		func() proc { p := claude(50, 1, m.c, "CLAUDE_CONFIG_DIR="+one); p.state = 'T'; return p }(),
		claude(60, 1, m.c), // no CLAUDE_CONFIG_DIR: ~/.claude
		claude(70, 1, m.c, "CLAUDE_CONFIG_DIR="+one),
		claude(80, 1, m.c, "CLAUDE_CONFIG_DIR="+one),
		{pid: 90, ppid: 1, comm: "zsh", tty: 34816, cwd: m.c},
	}
	for _, p := range procs {
		addProc(t, root, p)
	}
	m.h = host{
		proc:  root,
		uid:   uint32(os.Getuid()),
		home:  m.home,
		looks: 4,
		panes: func() map[int]pane { return map[int]pane{10: {session: "work", window: 3}} },
	}
	m.h.wait = func() {
		m.waits++
		started := map[int]proc{
			12: {pid: 14, ppid: 12, comm: "claude-statusline", env: []string{sessionVar + "=" + idA}},
			20: {pid: 21, ppid: 20, comm: "claude-statusline", env: []string{"PATH=/bin"}}, // not exec'd yet
			60: {pid: 61, ppid: 60, comm: "claude-statusline", env: []string{sessionVar + "=" + idD}},
			70: {pid: 71, ppid: 70, comm: "zsh", env: []string{sessionVar + "=" + idE}},
		}
		switch m.waits {
		case 1:
			for parent, kid := range started {
				p, err := readStat(root, parent)
				if err != nil {
					continue // the test took it away
				}
				addProc(t, root, kid)
				kids := []int{kid.pid}
				if parent == 12 {
					kids = []int{13, 14}
				}
				addProc(t, root, proc{pid: parent, ppid: p.ppid, comm: p.comm, tty: p.tty, env: envOf(t, root, parent), args: argsOf(t, root, parent), kids: kids})
			}
		case 2:
			addProc(t, root, proc{pid: 21, ppid: 20, comm: "claude-statusline", env: []string{sessionVar + "=" + idC}})
		}
		if m.fullTable {
			m.dropChildren()
		}
	}
	return m
}

// dropChildren removes every process's list of children, as a kernel
// without CONFIG_PROC_CHILDREN has none.
func (m *machine) dropChildren() {
	for _, e := range must(os.ReadDir(m.h.proc)) {
		_ = os.Remove(filepath.Join(m.h.proc, e.Name(), "task", e.Name(), "children"))
	}
}

// leave takes every process but pids out of the machine's /proc.
func (m *machine) leave(t *testing.T, pids ...int) {
	t.Helper()
	for _, e := range must(os.ReadDir(m.h.proc)) {
		if pid, err := strconv.Atoi(e.Name()); err == nil && !slices.Contains(pids, pid) {
			if err := os.RemoveAll(filepath.Join(m.h.proc, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func envOf(t *testing.T, root string, pid int) []string {
	t.Helper()
	data := string(must(os.ReadFile(filepath.Join(root, strconv.Itoa(pid), "environ"))))
	return strings.Split(strings.TrimSuffix(data, "\x00"), "\x00")
}

func argsOf(t *testing.T, root string, pid int) []string {
	t.Helper()
	args, err := cmdline(root, pid)
	if err != nil {
		t.Fatal(err)
	}
	return args
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func (m *machine) want() []savedSession {
	return []savedSession{
		{
			ID: idA, Config: filepath.Join(m.home, ".claude-1"), Cwd: m.a, Title: "fix the build",
			Connections: []string{"gh"}, NetAllow: "api.example.com", Plugins: []string{"nix-lsp", "figma-mcp"},
			TmuxSession: "work", TmuxWindow: 3,
		},
		{ID: idC, Config: filepath.Join(m.home, ".claude-2"), Cwd: m.b, Title: "rename the module"},
	}
}

func (m *machine) wantNotes() []string {
	return []string{
		"claude 50 in ~/work/c: it is stopped; bring it back (fg), then back up again",
		"claude 60 in ~/work/c: its profile ~/.claude is not one __claude starts (~/.claude-<n>)",
		"claude 70 in ~/work/c: session " + idE + " has no conversation to resume yet",
		"claude 80 in ~/work/c: it started no process in 5s that names its session (its status line runs every refreshInterval)",
	}
}

func TestOpenSessions(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full table %v", full), func(t *testing.T) {
			m := newMachine(t)
			if m.fullTable = full; full {
				m.dropChildren()
			}
			sessions, panes, notes, err := m.h.openSessions()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(sessions, m.want()) || panes != nil {
				t.Errorf("sessions =\n%+v\nwant\n%+v\nand panes %+v, want none: no stack", sessions, m.want(), panes)
			}
			if !reflect.DeepEqual(notes, m.wantNotes()) {
				t.Errorf("notes =\n%q\nwant\n%q", notes, m.wantNotes())
			}
			if m.waits != m.h.looks-1 {
				t.Errorf("waited %d times, want %d: claude 80 is looked at to the end", m.waits, m.h.looks-1)
			}
		})
	}
}

func TestOpenSessionsAreThisUsers(t *testing.T) {
	m := newMachine(t)
	m.h.uid++
	sessions, panes, notes, err := m.h.openSessions()
	if err != nil || len(sessions)+len(panes)+len(notes) != 0 || m.waits != 0 {
		t.Errorf("another user's machine: sessions %v, panes %v, notes %q, %d waits, %v", sessions, panes, notes, m.waits, err)
	}
}

func TestSessionIDsStopsWhenAllAreFound(t *testing.T) {
	m := newMachine(t)
	m.h.looks = 1000
	ids := m.h.sessionIDs([]int{12, 20})
	if want := map[int]string{12: idA, 20: idC}; !reflect.DeepEqual(ids, want) {
		t.Errorf("sessionIDs = %v, want %v", ids, want)
	}
	if m.waits != 2 {
		t.Errorf("waited %d times, want 2", m.waits)
	}
}

func TestNoProc(t *testing.T) {
	h := host{proc: filepath.Join(t.TempDir(), "none")}
	if _, _, _, err := h.openSessions(); err == nil || !strings.Contains(err.Error(), "finding the open sessions reads") {
		t.Errorf("openSessions without /proc: %v", err)
	}
}

func TestReadStat(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "7"), 0o755); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		stat string
		want procStat
		ok   bool
	}{
		{"7 (claude) S 1 7 7 34816 -1", procStat{comm: "claude", state: 'S', ppid: 1, tty: 34816}, true},
		{"7 (a) b (c) R 3 7 7 0 -1", procStat{comm: "a) b (c", state: 'R', ppid: 3}, true},
		{"7 (claude) S 1", procStat{}, false},
		{"7 claude S 1 7 7 0 -1", procStat{}, false},
	}
	for _, tt := range tests {
		if err := os.WriteFile(filepath.Join(root, "7", "stat"), []byte(tt.stat), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := readStat(root, 7)
		if (err == nil) != tt.ok || got != tt.want {
			t.Errorf("readStat(%q) = %+v, %v; want %+v, ok %v", tt.stat, got, err, tt.want, tt.ok)
		}
	}
}

func TestPluginsOf(t *testing.T) {
	args := []string{
		"claude", "--plugin-dir", "/p/nix-lsp", "--model", "x", "--plugin-dir=/q/figma-mcp/",
		"--plugin-dir", "/r/nix-lsp", "--plugin-dir", "/p/a,b", "--plugin-dir",
	}
	if got, want := pluginsOf(args), []string{"nix-lsp", "figma-mcp"}; !reflect.DeepEqual(got, want) {
		t.Errorf("pluginsOf = %q, want %q", got, want)
	}
}

func TestInstance(t *testing.T) {
	tests := []struct {
		config, want string
		ok           bool
	}{
		{"/h/.claude-1", "1", true},
		{"/h/.claude-12/", "12", true},
		{"/h/.claude", "", false},
		{"/h/.claude-", "", false},
		{"/h/.claude-x", "", false},
		{"/h/.claude-1/x", "", false},
		{"/g/.claude-1", "", false},
	}
	for _, tt := range tests {
		if got, ok := instance("/h", tt.config); got != tt.want || ok != tt.ok {
			t.Errorf("instance(%q) = %q, %v; want %q, %v", tt.config, got, ok, tt.want, tt.ok)
		}
	}
}

func TestTilde(t *testing.T) {
	for in, want := range map[string]string{"/h": "~", "/h/x": "~/x", "/hx": "/hx", "/g/h": "/g/h"} {
		if got := tilde("/h", in); got != want {
			t.Errorf("tilde(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBackup(t *testing.T) {
	m := newMachine(t)
	dir := filepath.Join(m.home, "state", "backups")
	now := time.Date(2026, 10, 16, 22, 30, 15, 0, time.UTC)
	// Twenty older backups, and files that aren't backups.
	for i := 0; i < maxBackups; i++ {
		write(t, filepath.Join(dir, backupName(now.Add(-time.Duration(i+1)*time.Hour))), "{}")
	}
	for _, name := range []string{".backup-1", "notes.txt", backupName(now.Add(-48*time.Hour)) + ".bak"} {
		write(t, filepath.Join(dir, name), "x")
	}
	var out, notes bytes.Buffer
	if err := backup(&out, &notes, m.h, dir, now); err != nil {
		t.Fatal(err)
	}
	wantOut := "backed up 2 sessions to ~/state/backups/20261016T223015Z.json\n" +
		"  ~/work/a  gh         fix the build\n" +
		"  ~/work/b  profile 2  rename the module\n"
	if out.String() != wantOut {
		t.Errorf("out =\n%s\nwant\n%s", out.String(), wantOut)
	}
	var wantNotes strings.Builder
	for _, n := range m.wantNotes() {
		wantNotes.WriteString("claude-sessions: skipped " + n + "\n")
	}
	if notes.String() != wantNotes.String() {
		t.Errorf("notes =\n%s\nwant\n%s", notes.String(), wantNotes.String())
	}
	var b backupFile
	if err := json.Unmarshal(must(os.ReadFile(filepath.Join(dir, backupName(now)))), &b); err != nil {
		t.Fatal(err)
	}
	if b.Version != 1 || !b.Time.Equal(now) || !reflect.DeepEqual(b.Sessions, m.want()) {
		t.Errorf("backup file = %+v", b)
	}
	names := must(backups(dir))
	if len(names) != maxBackups || names[len(names)-1] != backupName(now) || slices.Contains(names, backupName(now.Add(-maxBackups*time.Hour))) {
		t.Errorf("backups after pruning = %q", names)
	}
	for _, name := range []string{".backup-1", "notes.txt"} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Errorf("pruning removed %s", name)
		}
	}
	if st := must(os.Stat(filepath.Join(dir, backupName(now)))); st.Mode().Perm() != 0o600 {
		t.Errorf("backup mode = %v", st.Mode().Perm())
	}
}

func TestBackupWithNothingOpenKeepsTheLastOne(t *testing.T) {
	home := t.TempDir()
	h := host{proc: filepath.Join(home, "proc"), uid: uint32(os.Getuid()), home: home, looks: 4, wait: func() {}, panes: func() map[int]pane { return nil }}
	addProc(t, h.proc, proc{pid: 90, ppid: 1, comm: "zsh", tty: 34816, cwd: home})
	dir := filepath.Join(home, "backups")
	var out, notes bytes.Buffer
	if err := backup(&out, &notes, h, dir, time.Now()); err != nil {
		t.Fatal(err)
	}
	if out.String() != "no session to back up: the last backup stays\n" || notes.Len() != 0 {
		t.Errorf("out = %q, notes = %q", out.String(), notes.String())
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("backup with nothing open made its directory")
	}
}

// backupAt writes a backup made at t, holding sessions, to dir, and returns
// its name.
func backupAt(t *testing.T, dir string, at time.Time, sessions ...savedSession) string {
	t.Helper()
	name := backupName(at)
	write(t, filepath.Join(dir, name), string(must(json.Marshal(backupFile{Version: 1, Time: at, Sessions: sessions}))))
	return name
}

// registryMachine is a host as macOS has it: no /proc, so the sessions come
// from Claude Code's registry in each profile and ps's table, and the
// credentials from what claude-launch recorded of each (launchConnections).
// Its claudes are in every state backup tells apart.
func registryMachine(t *testing.T) (host, *machine) {
	t.Helper()
	m := &machine{home: t.TempDir()}
	m.a, m.b, m.c = filepath.Join(m.home, "work", "a"), filepath.Join(m.home, "work", "b"), filepath.Join(m.home, "work", "c")
	for _, d := range []string{m.a, m.b, m.c} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	one, two, plain := filepath.Join(m.home, ".claude-1"), filepath.Join(m.home, ".claude-2"), filepath.Join(m.home, ".claude")
	conversation(t, one, m.a, idA, "fix the build")
	conversation(t, two, m.b, idC, "rename the module")
	conversation(t, plain, m.c, idD, "plain claude")
	entry := func(config string, pid int, fields string) {
		write(t, filepath.Join(config, "sessions", strconv.Itoa(pid)+".json"), fmt.Sprintf(`{"pid":%d,%s}`, pid, fields))
	}
	live := func(id, cwd, start string) string {
		return fmt.Sprintf(`"sessionId":%q,"cwd":%q,"kind":"interactive","procStart":%q,"status":"idle"`, id, cwd, start)
	}
	entry(one, 101, live(idA, m.a, "Wed Oct  7 08:23:45 2026")) // in tmux, with credentials
	entry(two, 202, live(idC, m.b, "Sat Oct 17 09:00:00 2026")) // outside tmux
	entry(plain, 303, live(idD, m.c, "Sat Oct 17 09:00:00 2026"))
	entry(one, 404, live(idB, m.a, "Sat Oct 17 07:00:00 2026")) // its PID runs another process now
	entry(one, 505, live(idB, m.a, "Sat Oct 17 09:00:00 2026")) // gone
	entry(one, 606, strings.Replace(live(idB, m.a, "Sat Oct 17 09:00:00 2026"), `"interactive"`, `"bg"`, 1))
	entry(one, 707, live(idB, m.a, "Sat Oct 17 09:00:00 2026")+`,"spare":true`)
	entry(filepath.Join(m.home, ".claude-1.bak"), 808, live(idB, m.a, "Sat Oct 17 09:00:00 2026"))
	entry(one, 909, fmt.Sprintf(`"sessionId":%q,"cwd":%q`, idE, m.c)) // no procStart: runs a claude
	entry(one, 910, fmt.Sprintf(`"sessionId":%q,"cwd":%q`, idB, m.c)) // no procStart: runs vim
	write(t, filepath.Join(one, "sessions", "911.json"), `{"pid":1,"sessionId":"`+idB+`"}`)
	entry(one, 912, live("", m.c, "Sat Oct 17 09:00:00 2026"))
	entry(one, 913, live(idF, "", "Sat Oct 17 09:00:00 2026"))
	write(t, filepath.Join(one, "sessions", "notes.txt"), "x")
	table := strings.Join([]string{
		"    1     0 Sat Oct 17 06:00:00 2026 /sbin/launchd",
		"  101     1 Wed Oct  7 08:23:45 2026 claude --settings s.json --plugin-dir /p/nix-lsp --plugin-dir=/p/figma-mcp --resume " + idB,
		"  200     1 Sat Oct 17 08:59:00 2026 -zsh",
		"  202   200 Sat Oct 17 09:00:00 2026 claude --settings s.json",
		"  300     1 Sat Oct 17 08:59:00 2026 -zsh",
		"  303   300 Sat Oct 17 09:00:00 2026 claude",
		"  404     1 Sat Oct 17 09:30:00 2026 claude",
		"  606     1 Sat Oct 17 09:00:00 2026 claude --bg",
		"  707     1 Sat Oct 17 09:00:00 2026 claude",
		"  808     1 Sat Oct 17 09:00:00 2026 claude",
		"  909   300 Sat Oct 17 09:00:00 2026 claude",
		"  910     1 Sat Oct 17 09:00:00 2026 vim notes",
		"  911     1 Sat Oct 17 09:00:00 2026 claude",
		"  912   300 Sat Oct 17 09:00:00 2026 claude",
		"  913   300 Sat Oct 17 09:00:00 2026 claude",
		"garbage",
	}, "\n") + "\n"
	// What claude-launch recorded: claude 101 was handed jira and firebase,
	// recorded just after it started (claude-launch execs claude-macos, which
	// execs claude, all one process); 202's record is an earlier process's,
	// one that had its PID, recorded before 202 started.
	launches := filepath.Join(m.home, "state", "claude-sessions", "launches")
	record := func(pid int, at time.Time, names ...string) {
		t.Helper()
		path := filepath.Join(launches, strconv.Itoa(pid))
		write(t, path, names...)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	record(101, time.Date(2026, time.October, 7, 8, 23, 46, 0, time.UTC), "jira", "firebase")
	record(202, time.Date(2026, time.October, 17, 8, 0, 0, 0, time.UTC), "gh")
	h := host{
		home:     m.home,
		ps:       func() ([]byte, error) { return []byte(table), nil },
		launches: launches,
		panes: func() map[int]pane {
			return map[int]pane{
				101: {session: "work", window: 3},
				300: {session: "other", window: 1},
			}
		},
	}
	return h, m
}

func TestRegistryOpenSessions(t *testing.T) {
	h, m := registryMachine(t)
	sessions, _, notes, err := h.openSessions()
	if err != nil {
		t.Fatal(err)
	}
	want := []savedSession{
		{
			ID: idA, Config: filepath.Join(m.home, ".claude-1"), Cwd: m.a, Title: "fix the build",
			Connections: []string{"jira", "firebase"}, Plugins: []string{"nix-lsp", "figma-mcp"},
			TmuxSession: "work", TmuxWindow: 3,
		},
		{ID: idC, Config: filepath.Join(m.home, ".claude-2"), Cwd: m.b, Title: "rename the module"},
	}
	if !reflect.DeepEqual(sessions, want) {
		t.Errorf("sessions =\n%+v\nwant\n%+v", sessions, want)
	}
	wantNotes := []string{
		"claude 303 in ~/work/c: its profile ~/.claude is not one __claude starts (~/.claude-<n>)",
		"claude 909 in ~/work/c: session " + idE + " has no conversation to resume yet",
		"claude 912 in ~/work/c: its registry entry names no session",
		"claude 913: its registry entry names no directory",
	}
	if !reflect.DeepEqual(notes, wantNotes) {
		t.Errorf("notes =\n%q\nwant\n%q", notes, wantNotes)
	}
}

func TestRegistryWithoutPS(t *testing.T) {
	h := host{home: t.TempDir(), ps: func() ([]byte, error) { return nil, errors.New("no ps") }}
	if _, _, _, err := h.openSessions(); err == nil || err.Error() != "finding the open sessions runs ps: no ps" {
		t.Errorf("openSessions without ps: %v", err)
	}
}

func TestRestoreLeavesOutWhatTheRegistrySaysIsOpen(t *testing.T) {
	h, m := registryMachine(t)
	one := filepath.Join(m.home, ".claude-1")
	conversation(t, one, m.b, idB, "closed")
	dir := filepath.Join(m.home, "backups")
	now := time.Now()
	backupAt(t, dir, now, savedSession{ID: idA, Config: one, Cwd: m.a, Title: "open"}, savedSession{ID: idB, Config: one, Cwd: m.b, Title: "closed"})
	rows, notes := restoreAll(t, h, dir, now)
	if !strings.HasPrefix(rows, idB+"\t1\t"+m.b+"\t") || strings.Count(rows, "\n") != 1 ||
		!strings.Contains(notes, `left out "open" (~/work/a): it is open`) {
		t.Errorf("rows = %q, notes = %q", rows, notes)
	}
}

// TestLaunchConnections reads what claude-launch recorded of the claude it
// started: the connections its file names, in the order connections has them,
// when the file was written once the process had started. An earlier
// process's file, which had the same PID, says nothing; nor does anything but
// a regular file, a name it doesn't know, or a start ps didn't write.
func TestLaunchConnections(t *testing.T) {
	dir := t.TempDir()
	start := "Wed Oct 7 08:23:45 2026" // as parsePS joins ps's lstart
	began := time.Date(2026, time.October, 7, 8, 23, 45, 0, time.UTC)
	record := func(pid int, at time.Time, names ...string) {
		t.Helper()
		path := filepath.Join(dir, strconv.Itoa(pid))
		write(t, path, names...)
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	record(1, began.Add(time.Second), "firebase", "gh", "jira")
	record(2, began, "slack", "jira")
	record(3, began.Add(-time.Second), "gh")
	record(4, began.Add(time.Second))
	if err := os.Mkdir(filepath.Join(dir, "5"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "1"), filepath.Join(dir, "6")); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name  string
		dir   string
		pid   int
		start string
		want  []string
	}{
		{"recorded after the process started", dir, 1, start, []string{"gh", "jira", "firebase"}},
		{"recorded the second it started, with a name it doesn't know", dir, 2, start, []string{"jira"}},
		{"recorded before the process started", dir, 3, start, nil},
		{"recorded with none", dir, 4, start, nil},
		{"a directory", dir, 5, start, nil},
		{"a symlink", dir, 6, start, nil},
		{"not recorded", dir, 7, start, nil},
		{"a start ps didn't write", dir, 1, "yesterday", nil},
		{"no directory", "", 1, start, nil},
	} {
		if got := launchConnections(tt.dir, tt.pid, tt.start); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("%s: launchConnections = %q, want %q", tt.name, got, tt.want)
		}
	}
}

// TestPruneLaunches removes the record of a process that no longer runs, and
// what else a launch left there, once it is staleAfter old, and keeps a
// running process's record however old, and one just written, whose process
// ps may not have listed yet.
func TestPruneLaunches(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	old := now.Add(-2 * staleAfter)
	for name, at := range map[string]time.Time{"101": old, "202": old, "303": now, ".303.tmp": old, ".404.tmp": now} {
		path := filepath.Join(dir, name)
		write(t, path, "gh")
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	pruneLaunches(dir, map[int]string{101: "Wed Oct 7 08:23:45 2026"}, now)
	var left []string
	files, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		left = append(left, f.Name())
	}
	if want := []string{".404.tmp", "101", "303"}; !reflect.DeepEqual(left, want) {
		t.Errorf("left %q, want %q", left, want)
	}
	pruneLaunches("", nil, now) // no directory: nothing to prune
}

func TestParsePS(t *testing.T) {
	ps, started, commands := parsePS([]byte("  101     1 Wed Oct  7 08:23:45 2026 claude --plugin-dir /p/a b\n" +
		"1 0 Thu Jan  1 00:00:00 1970\n" +
		"x 1 Thu Jan  1 00:00:00 1970 nope\n" +
		"7 1 Thu Jan\n"))
	if want := map[int]procStat{101: {ppid: 1}, 1: {}}; !reflect.DeepEqual(ps, want) {
		t.Errorf("table = %v, want %v", ps, want)
	}
	if want := map[int]string{101: "Wed Oct 7 08:23:45 2026", 1: "Thu Jan 1 00:00:00 1970"}; !reflect.DeepEqual(started, want) {
		t.Errorf("started = %q, want %q", started, want)
	}
	if want := map[int]string{101: "claude --plugin-dir /p/a b", 1: ""}; !reflect.DeepEqual(commands, want) {
		t.Errorf("commands = %q, want %q", commands, want)
	}
}

// TestRegistryFindsARealProcess runs ps as backup does, against an entry whose
// procStart is what Claude Code records: `ps -o lstart=` for the process, in
// the C locale and UTC, trimmed. Without a ps (a build sandbox) it can't run.
func TestRegistryFindsARealProcess(t *testing.T) {
	if _, err := exec.LookPath("ps"); err != nil {
		t.Skip("no ps")
	}
	sleep := exec.Command("sleep", "30")
	if err := sleep.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sleep.Process.Kill(); _ = sleep.Wait() }()
	pid := sleep.Process.Pid
	lstart := exec.Command("ps", "-o", "lstart=", "-p", strconv.Itoa(pid))
	lstart.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	start, err := lstart.Output()
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	one := filepath.Join(home, ".claude-1")
	conversation(t, one, home, idA, "hello")
	h := host{home: home, ps: psTable, panes: func() map[int]pane { return nil }}
	for _, tt := range []struct {
		procStart string
		want      int
	}{
		{strings.TrimSpace(string(start)), 1},
		{"Thu Jan  1 00:00:00 1970", 0},
	} {
		write(t, filepath.Join(one, "sessions", strconv.Itoa(pid)+".json"),
			fmt.Sprintf(`{"pid":%d,"sessionId":%q,"cwd":%q,"kind":"interactive","procStart":%q}`, pid, idA, home, tt.procStart))
		_, found, err := h.claudes()
		if err != nil || len(found) != tt.want || tt.want == 1 && (found[0].pid != pid || found[0].id != idA) {
			t.Errorf("procStart %q: found %+v, %v", tt.procStart, found, err)
		}
	}
}

// TestParsePanes reads tmux's list of panes: a pane in a stack takes its
// header's session and window, folded away into the stacks session or open
// under the header, and its place in the stack; a pane whose header is gone,
// or doesn't hold it, is in no stack. Each takes its directory from a list of
// their own, whole though it holds a tab, but none when listed twice, as a
// directory holding a newline can make it, or not listed.
func TestParsePanes(t *testing.T) {
	out := strings.Join([]string{
		// A pane alone.
		"10\t1\t1\t%1\t\t\t",
		// A stack in window 2 of session work: its header, the open pane
		// under it, and two panes folded away into the stacks session.
		"20\t2\twork\t%20\t\t%22 %21 %23\t%21",
		"21\t2\twork\t%21\t%20\t\t",
		"22\t1\tstacks\t%22\t%20\t\t",
		"23\t2\tstacks\t%23\t%20\t\t",
		// Folded away, its header gone.
		"30\t3\tstacks\t%30\t%99\t\t",
		// Naming a header that doesn't hold it.
		"40\t3\twork\t%40\t%20\t\t",
		"garbage",
		"",
	}, "\n")
	dirs := strings.Join([]string{
		"%1\t/w/a\tb",
		"%20\t/w",
		"%21\t/w/x",
		"%22\t/w/y",
		// Its directory holds a newline, then what passes for %23's line.
		"%30\t/odd",
		"%23\t/w/planted",
		"%23\t/w/z",
		"garbage",
		"",
	}, "\n")
	want := map[int]pane{
		10: {session: "1", window: 1, cwd: "/w/a\tb"},
		20: {session: "work", window: 2, cwd: "/w"},
		21: {session: "work", window: 2, cwd: "/w/x", stack: "%20", place: 2, open: true},
		22: {session: "work", window: 2, cwd: "/w/y", stack: "%20", place: 1},
		23: {session: "work", window: 2, stack: "%20", place: 3},
		30: {session: "stacks", window: 3, cwd: "/odd"},
		40: {session: "work", window: 3},
	}
	if got := parsePanes(out, dirs); !reflect.DeepEqual(got, want) {
		t.Errorf("parsePanes =\n%+v\nwant\n%+v", got, want)
	}
}

// TestOpenSessionsInAStack saves the sessions of a stack's panes where the
// stack is, after the other sessions of its window, in their order in the
// stack, each with the stack and whether it is the open one, and the stack's
// other pane, a shell between them; a stack that holds no session isn't
// saved. The claudes come from the registry, as on macOS (registryMachine).
func TestOpenSessionsInAStack(t *testing.T) {
	home := t.TempDir()
	one, work := filepath.Join(home, ".claude-1"), filepath.Join(home, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	start := "Sat Oct 17 09:00:00 2026"
	var table []string
	for i, id := range []string{idA, idB, idC, idD} {
		pid := 101 + i
		conversation(t, one, work, id, "session "+string(rune('a'+i)))
		write(t, filepath.Join(one, "sessions", strconv.Itoa(pid)+".json"),
			fmt.Sprintf(`{"pid":%d,"sessionId":%q,"cwd":%q,"kind":"interactive","procStart":%q,"status":"idle"}`, pid, id, work, start))
		table = append(table, fmt.Sprintf("  %d     1 %s claude", pid, start))
	}
	h := host{
		home: home,
		ps:   func() ([]byte, error) { return []byte(strings.Join(table, "\n") + "\n"), nil },
		panes: func() map[int]pane {
			return map[int]pane{
				101: {session: "1", window: 2, stack: "%20", place: 3},
				102: {session: "1", window: 2, stack: "%20", place: 1, open: true},
				103: {session: "1", window: 2},
				104: {session: "1", window: 1},
				201: {session: "1", window: 2, cwd: work, stack: "%20", place: 2},
				202: {session: "1", window: 4, cwd: work, stack: "%40", place: 1, open: true},
			}
		},
	}
	sessions, panes, notes, err := h.openSessions()
	if err != nil {
		t.Fatal(err)
	}
	if want := []savedPane{{Cwd: work, TmuxSession: "1", TmuxWindow: 2, TmuxStack: "%20", TmuxStackPlace: 2}}; !reflect.DeepEqual(panes, want) {
		t.Errorf("panes =\n%+v\nwant\n%+v", panes, want)
	}
	var got []string
	for _, s := range sessions {
		got = append(got, fmt.Sprintf("%s: %s:%d %q %d %t", s.Title, s.TmuxSession, s.TmuxWindow, s.TmuxStack, s.TmuxStackPlace, s.TmuxStackOpen))
	}
	want := []string{
		`session d: 1:1 "" 0 false`,
		`session c: 1:2 "" 0 false`,
		`session b: 1:2 "%20" 1 true`,
		`session a: 1:2 "%20" 3 false`,
	}
	if !reflect.DeepEqual(got, want) || len(notes) > 0 {
		t.Errorf("sessions =\n%q\nwant\n%q\nnotes %q", got, want, notes)
	}
}

// TestStackPanes saves the panes of the stacks sessions were in, but the
// sessions' own, in tmux's order: each with its stack's session and window,
// its place and whether it was the open one, and its directory unless tmux
// had none, a relative one or one a row can't hold. A stack that held no
// session, and a pane in none, aren't saved.
func TestStackPanes(t *testing.T) {
	sessions := []savedSession{
		{ID: idA, TmuxSession: "1", TmuxWindow: 2, TmuxStack: "%20", TmuxStackPlace: 1, TmuxStackOpen: true},
		{ID: idB, TmuxSession: "1", TmuxWindow: 2, TmuxStack: "%20", TmuxStackPlace: 3},
		{ID: idC, TmuxSession: "2", TmuxWindow: 1, TmuxStack: "%50", TmuxStackPlace: 2},
		{ID: idD, TmuxSession: "2", TmuxWindow: 1},
	}
	panes := map[int]pane{
		// The sessions' own panes.
		11: {session: "1", window: 2, cwd: "/w/a", stack: "%20", place: 1, open: true},
		13: {session: "1", window: 2, cwd: "/w/b", stack: "%20", place: 3},
		22: {session: "2", window: 1, cwd: "/w/c", stack: "%50", place: 2},
		// The others of those stacks.
		12: {session: "1", window: 2, cwd: "/w/shell", stack: "%20", place: 2},
		14: {session: "1", window: 2, cwd: "/w/x\x1by", stack: "%20", place: 4},
		15: {session: "1", window: 2, cwd: "w/relative", stack: "%20", place: 5},
		21: {session: "2", window: 1, stack: "%50", place: 1, open: true},
		// A stack that held no session, and a pane in none.
		31: {session: "3", window: 1, cwd: "/w/d", stack: "%60", place: 1, open: true},
		32: {session: "2", window: 1, cwd: "/w/e"},
	}
	want := []savedPane{
		{Cwd: "/w/shell", TmuxSession: "1", TmuxWindow: 2, TmuxStack: "%20", TmuxStackPlace: 2},
		{TmuxSession: "1", TmuxWindow: 2, TmuxStack: "%20", TmuxStackPlace: 4},
		{TmuxSession: "1", TmuxWindow: 2, TmuxStack: "%20", TmuxStackPlace: 5},
		{TmuxSession: "2", TmuxWindow: 1, TmuxStack: "%50", TmuxStackPlace: 1, TmuxStackOpen: true},
	}
	if got := stackPanes(sessions, panes); !reflect.DeepEqual(got, want) {
		t.Errorf("stackPanes =\n%+v\nwant\n%+v", got, want)
	}
}

// TestBackupSavesTheStacksOtherPanes backs up a session in a stack with a
// shell opened under it: the backup saves the shell too, and says so.
func TestBackupSavesTheStacksOtherPanes(t *testing.T) {
	m := newMachine(t)
	m.h.panes = func() map[int]pane {
		return map[int]pane{
			10: {session: "work", window: 3, stack: "%9", place: 1, open: true},
			90: {session: "work", window: 3, cwd: m.c, stack: "%9", place: 2},
		}
	}
	dir := filepath.Join(m.home, "backups")
	now := time.Date(2026, 10, 16, 22, 30, 15, 0, time.UTC)
	var out, notes bytes.Buffer
	if err := backup(&out, &notes, m.h, dir, now); err != nil {
		t.Fatal(err)
	}
	if want := "backed up 2 sessions, and 1 pane stacked with them, to ~/backups/20261016T223015Z.json\n"; !strings.HasPrefix(out.String(), want) {
		t.Errorf("out =\n%s\nwant it to start\n%s", out.String(), want)
	}
	b := must(readBackup(m.home, filepath.Join(dir, backupName(now))))
	if s := b.Sessions[0]; s.ID != idA || s.TmuxStack != "%9" || s.TmuxStackPlace != 1 || !s.TmuxStackOpen {
		t.Errorf("session A saved as %+v, want it first in stack %%9, open", s)
	}
	if want := []savedPane{{Cwd: m.c, TmuxSession: "work", TmuxWindow: 3, TmuxStack: "%9", TmuxStackPlace: 2}}; !reflect.DeepEqual(b.Panes, want) {
		t.Errorf("panes =\n%+v\nwant\n%+v", b.Panes, want)
	}
}
