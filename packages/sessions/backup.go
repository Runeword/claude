package main

// backup saves the sessions open on this machine, for
// __claude_sessions_restore to start each again as it was started: in its
// profile and directory, with its connections and plugins, in its tmux
// session. The restore's picker (restore.go) lists the backups and the
// sessions of theirs that can be resumed.
//
// Claude Code keeps a registry of the sessions it runs, sessions/<pid>.json in
// each profile: the session each claude has open, rewritten as /clear and
// /resume change it, its directory, and when the process started, which tells
// a live entry from one a claude left behind. On macOS backup reads it
// (registryClaudes). On Linux it can't: the registry names each entry after
// the PID claude has in its own PID namespace, and every claude the sandbox
// launcher starts is PID 2 in a namespace of its own, so the sessions
// overwrite one another's entry and `claude agents --json` lists none of them.
// There backup asks the processes, through /proc (procClaudes): every claude
// this user runs in a terminal, its profile, its directory and how it was
// launched. Which session one has open no file there says, but claude starts
// each process with it, as CLAUDE_CODE_SESSION_ID: the status line every
// refreshInterval (2s in sources/.claude/settings.json), hooks, the Bash
// tool's shell. backup watches for one.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

const (
	// sessionVar names the session in the environment of what claude starts.
	sessionVar = "CLAUDE_CODE_SESSION_ID"
	// lookFor is how long backup watches for a claude to start a process,
	// and lookEvery how often it looks: the status line runs for a few
	// milliseconds every refreshInterval.
	lookFor   = 5 * time.Second
	lookEvery = 5 * time.Millisecond
	// maxBackups is how many backups backup keeps, the newest.
	maxBackups = 20
	// none stands for an empty field in a row of picked (restore.go): the
	// shell's read merges a run of tabs into one, which would shift the
	// fields after it.
	none = "-"
)

// backupFile is a backup: when it was made, the sessions open then, and the
// other panes of the stacks they were in.
type backupFile struct {
	Version  int            `json:"version"`
	Time     time.Time      `json:"time"`
	Sessions []savedSession `json:"sessions"`
	Panes    []savedPane    `json:"panes,omitempty"`
}

// savedSession is an open session and how __claude started it: its profile
// (CLAUDE_CONFIG_DIR, $HOME/.claude-<n>), its directory, the credentials the
// sandbox launcher handed it (gh, jira, firebase), the hosts its network
// filter added (CLAUDE_SANDBOX_NET_ALLOW), its plugins by name, and the tmux
// session and window its pane was in. A pane in a stack (the terminal's
// tmux.conf, Stacked panes) has its stack's session and window, even folded
// away into the stacks session, and the stack, by its header pane's id, the
// pane's place in it from 1 and whether it was the stack's open pane, which
// the restore builds the stack again from.
type savedSession struct {
	ID             string   `json:"id"`
	Config         string   `json:"config"`
	Cwd            string   `json:"cwd"`
	Title          string   `json:"title"`
	Connections    []string `json:"connections,omitempty"`
	NetAllow       string   `json:"netAllow,omitempty"`
	Plugins        []string `json:"plugins,omitempty"`
	TmuxSession    string   `json:"tmuxSession,omitempty"`
	TmuxWindow     int      `json:"tmuxWindow,omitempty"`
	TmuxStack      string   `json:"tmuxStack,omitempty"`
	TmuxStackPlace int      `json:"tmuxStackPlace,omitempty"`
	TmuxStackOpen  bool     `json:"tmuxStackOpen,omitempty"`
}

// savedPane is a pane of a stack a saved session was in that holds no saved
// session itself: a shell M-h opened under a claude, an editor, a claude
// whose session couldn't be saved. It has its stack's session and window, the
// stack, its place in it and whether it was the open pane, as a session in a
// stack has, and its directory as tmux saw it, none when tmux couldn't say or
// a row can't hold it. The restore opens a shell there, in its place, so that
// the stack comes back whole.
type savedPane struct {
	Cwd            string `json:"cwd,omitempty"`
	TmuxSession    string `json:"tmuxSession,omitempty"`
	TmuxWindow     int    `json:"tmuxWindow,omitempty"`
	TmuxStack      string `json:"tmuxStack,omitempty"`
	TmuxStackPlace int    `json:"tmuxStackPlace,omitempty"`
	TmuxStackOpen  bool   `json:"tmuxStackOpen,omitempty"`
}

// connections are the credentials a session can be handed: the name a row
// carries for each, and the launcher's variable that hands it.
var connections = []struct{ name, flag string }{
	{"gh", "CLAUDE_SANDBOX_ALLOW_GH"},
	{"jira", "CLAUDE_SANDBOX_ALLOW_JIRA"},
	{"firebase", "CLAUDE_SANDBOX_ALLOW_FIREBASE"},
}

// host is where backup finds the open sessions. On Linux: the /proc it reads,
// the user whose sessions they are, how many times it looks for a claude to
// start a process and what passes the time between two looks. Elsewhere proc
// is "", ps lists the processes, for the registry, and launches holds what
// claude-launch recorded of each claude it started there (launchConnections).
// Everywhere: $HOME, which holds the profiles, and the tmux panes.
type host struct {
	proc     string
	uid      uint32
	looks    int
	wait     func()
	ps       func() ([]byte, error)
	launches string
	home     string
	panes    func() map[int]pane
}

func defaultHost() (host, error) {
	home, err := os.UserHomeDir()
	h := host{home: home, panes: tmuxPanes, ps: psTable, launches: launchDir(home)}
	if runtime.GOOS == "linux" {
		h.proc, h.uid = "/proc", uint32(os.Getuid())
		h.looks, h.wait = int(lookFor/lookEvery), func() { time.Sleep(lookEvery) }
	}
	return h, err
}

// pane is a tmux pane: its session, its window's index, and its directory, as
// tmux sees it (its foreground process's). A pane in a stack has its stack's
// session and window, where the stack's header is, and the stack, by the
// header's pane id, its place in it from 1 and whether it is the stack's open
// pane.
type pane struct {
	session string
	window  int
	cwd     string
	stack   string
	place   int
	open    bool
}

// panesFormat is what tmuxPanes asks tmux of each pane: the PID of the
// process it started, its window's index, its session, its id, its stack's
// header (@stack_head, which the terminal's stack.sh sets on each pane of a
// stack), and, on a header, its stack's panes in their order and its open
// one (@stack_members, @stack_open). Not the command the pane started: what
// a session was handed, backup takes from its launch (launchConnections),
// not from how the terminal spelled the command.
const panesFormat = "#{pane_pid}\t#{window_index}\t#{session_name}\t#{pane_id}\t#{@stack_head}\t#{@stack_members}\t#{@stack_open}"

// dirsFormat is what tmuxPanes asks tmux of each pane in a list of its own:
// its id, then its directory, which may hold a tab or a newline, and so
// can't share a line with the fields above.
const dirsFormat = "#{pane_id}\t#{pane_current_path}"

// tmuxPanes is every pane of the tmux server this runs under, by the PID of
// the process the pane started; none outside tmux.
func tmuxPanes() map[int]pane {
	if os.Getenv("TMUX") == "" {
		return nil
	}
	out, err := exec.Command("tmux", "list-panes", "-a", "-F", panesFormat).Output()
	if err != nil {
		return nil
	}
	dirs, _ := exec.Command("tmux", "list-panes", "-a", "-F", dirsFormat).Output() // without it, no pane has one
	return parsePanes(string(out), string(dirs))
}

// parsePanes reads tmux's list of panes, in panesFormat, by the PID of the
// process each started, and the list of their directories, in dirsFormat. A
// folded pane waits in the stacks session, where no one would see it again:
// it takes its header's session and window. A pane whose header is gone, or
// isn't one that holds it, is in no stack. A directory that holds a newline
// splits its line, and what follows may then pass for another pane's line: a
// pane listed twice has no directory.
func parsePanes(out, dirs string) map[int]pane {
	type listed struct {
		pid                     int
		p                       pane
		id, head, members, open string
	}
	cwds, twice := map[string]string{}, map[string]bool{}
	for _, line := range strings.Split(dirs, "\n") {
		id, dir, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if _, seen := cwds[id]; seen {
			twice[id] = true
		}
		cwds[id] = dir
	}
	var all []listed
	byID := map[string]listed{}
	for _, line := range strings.Split(out, "\n") {
		f := strings.SplitN(line, "\t", 7)
		if len(f) != 7 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		window, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			continue
		}
		l := listed{pid: pid, p: pane{session: f[2], window: window}, id: f[3], head: f[4], members: f[5], open: f[6]}
		if !twice[l.id] {
			l.p.cwd = cwds[l.id]
		}
		all = append(all, l)
		byID[l.id] = l
	}
	panes := map[int]pane{}
	for _, l := range all {
		p := l.p
		if h, ok := byID[l.head]; ok && l.head != "" {
			if i := slices.Index(strings.Fields(h.members), l.id); i >= 0 {
				p.session, p.window = h.p.session, h.p.window
				p.stack, p.place, p.open = l.head, i+1, l.id == h.open
			}
		}
		panes[l.pid] = p
	}
	return panes
}

// psTable lists every process for registryClaudes: its PID and its parent's,
// when it started, as Claude Code records it (procStart: `ps -o lstart=` in
// the C locale and UTC), and its arguments, unabridged.
func psTable() ([]byte, error) {
	cmd := exec.Command("ps", "-A", "-ww", "-o", "pid=,ppid=,lstart=,command=")
	cmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC") // the last of a name wins
	return cmd.Output()
}

// procStat is the part of /proc/<pid>/stat backup reads, and the user its
// directory belongs to: the process's, or root for one that can't be
// inspected (not dumpable).
type procStat struct {
	comm  string
	state byte
	ppid  int
	tty   int
	uid   uint32
}

// stopped reports whether the process is stopped (Ctrl-Z, a debugger): it
// starts nothing until it runs again.
func (st procStat) stopped() bool {
	return st.state == 'T' || st.state == 't'
}

// procFile is the path of file name of process pid.
func procFile(proc string, pid int, name ...string) string {
	return filepath.Join(append([]string{proc, strconv.Itoa(pid)}, name...)...)
}

// readStat reads the stat of process pid. Its name sits between the first
// "(" and the last ")", since it can hold either, or a space.
func readStat(proc string, pid int) (procStat, error) {
	data, err := os.ReadFile(procFile(proc, pid, "stat"))
	if err != nil {
		return procStat{}, err
	}
	open, shut := bytes.IndexByte(data, '('), bytes.LastIndexByte(data, ')')
	if open < 0 || shut < open {
		return procStat{}, fmt.Errorf("process %d: unreadable stat", pid)
	}
	// After the name: state ppid pgrp session tty_nr …
	f := strings.Fields(string(data[shut+1:]))
	if len(f) < 5 || len(f[0]) != 1 {
		return procStat{}, fmt.Errorf("process %d: unreadable stat", pid)
	}
	ppid, err1 := strconv.Atoi(f[1])
	tty, err2 := strconv.Atoi(f[4])
	if err1 != nil || err2 != nil {
		return procStat{}, fmt.Errorf("process %d: unreadable stat", pid)
	}
	return procStat{comm: string(data[open+1 : shut]), state: f[0][0], ppid: ppid, tty: tty}, nil
}

// processes is the stat of every process, by PID. One that exits while this
// reads is left out.
func processes(proc string) (map[int]procStat, error) {
	entries, err := os.ReadDir(proc)
	if err != nil {
		return nil, err
	}
	ps := map[int]procStat{}
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		info, err := os.Stat(procFile(proc, pid))
		if err != nil {
			continue
		}
		owner, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			continue
		}
		if st, err := readStat(proc, pid); err == nil {
			st.uid = owner.Uid
			ps[pid] = st
		}
	}
	return ps, nil
}

// isClaude reports whether a process is the claude CLI: the native build's
// name, or .claude-wrapped, which the nixpkgs wrapper execs.
func isClaude(st procStat) bool {
	return st.comm == "claude" || st.comm == ".claude-wrapped"
}

// terminalClaudes is the claude processes user uid runs in a terminal, by
// PID. A claude a claude started is left out (`claude -p` in the Bash tool,
// an MCP server), and so are one with no terminal (the background agents'
// daemon) and one that has exited.
func terminalClaudes(ps map[int]procStat, uid uint32) []int {
	var pids []int
	for pid, st := range ps {
		if isClaude(st) && st.uid == uid && st.tty != 0 && st.state != 'Z' && st.state != 'X' && !claudeAbove(ps, st.ppid) {
			pids = append(pids, pid)
		}
	}
	slices.Sort(pids)
	return pids
}

// claudeAbove reports whether process pid, or a process above it, is a
// claude. The table is read while processes come and go, so the walk stops
// after as many steps as it has entries.
func claudeAbove(ps map[int]procStat, pid int) bool {
	for steps := 0; steps < len(ps); steps++ {
		st, ok := ps[pid]
		if !ok {
			return false
		}
		if isClaude(st) {
			return true
		}
		pid = st.ppid
	}
	return false
}

// paneOf is the tmux pane process pid runs in: the pane started it, or a
// process above it (the sandbox launcher, which execs bwrap).
func paneOf(ps map[int]procStat, panes map[int]pane, pid int) (pane, bool) {
	for steps := 0; steps <= len(ps); steps++ {
		if p, ok := panes[pid]; ok {
			return p, true
		}
		st, ok := ps[pid]
		if !ok {
			break
		}
		pid = st.ppid
	}
	return pane{}, false
}

// environ is process pid's environment, by name.
func environ(proc string, pid int) (map[string]string, error) {
	data, err := os.ReadFile(procFile(proc, pid, "environ"))
	if err != nil {
		return nil, err
	}
	env := map[string]string{}
	for _, kv := range strings.Split(string(data), "\x00") {
		if k, v, ok := strings.Cut(kv, "="); ok && k != "" {
			env[k] = v
		}
	}
	return env, nil
}

// cmdline is process pid's arguments.
func cmdline(proc string, pid int) ([]string, error) {
	data, err := os.ReadFile(procFile(proc, pid, "cmdline"))
	if err != nil {
		return nil, err
	}
	return strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00"), nil
}

// children is the running processes pid started. Linux lists them for each
// thread; claude starts its children on its main thread, whose list this
// reads. A kernel built without these lists has each process's parent in its
// stat, which this reads instead.
func children(proc string, pid int) ([]int, error) {
	data, err := os.ReadFile(procFile(proc, pid, "task", strconv.Itoa(pid), "children"))
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Stat(procFile(proc, pid)); err != nil {
			return nil, err
		}
		ps, err := processes(proc)
		if err != nil {
			return nil, err
		}
		var kids []int
		for kid, st := range ps {
			if st.ppid == pid {
				kids = append(kids, kid)
			}
		}
		return kids, nil
	}
	if err != nil {
		return nil, err
	}
	var kids []int
	for _, f := range strings.Fields(string(data)) {
		if kid, err := strconv.Atoi(f); err == nil {
			kids = append(kids, kid)
		}
	}
	return kids, nil
}

// sessionIDs finds the session each claude of pids has open: the
// CLAUDE_CODE_SESSION_ID of a process it starts while this looks. One it
// started before is passed over: an MCP or LSP server keeps the session of the
// day it started, which /clear or /resume may since have replaced. A claude
// that exits, or is stopped, is given up on.
func (h host) sessionIDs(pids []int) map[int]string {
	ids := map[int]string{}
	before := map[int]map[int]bool{} // the children each claude had at the first look
	left := slices.Clone(pids)
	for look := 0; look < h.looks && len(left) > 0; look++ {
		if look > 0 {
			h.wait()
		}
		var still []int
		for _, pid := range left {
			st, err := readStat(h.proc, pid)
			if err != nil || st.stopped() {
				continue
			}
			kids, err := children(h.proc, pid)
			if err != nil {
				continue
			}
			if look == 0 {
				before[pid] = map[int]bool{}
				for _, kid := range kids {
					before[pid][kid] = true
				}
			} else if id := newSession(h.proc, kids, before[pid]); id != "" {
				ids[pid] = id
				continue
			}
			still = append(still, pid)
		}
		left = still
	}
	return ids
}

// newSession is the session named in the environment of one of kids that
// before doesn't hold, "" while none does: a child that names none may not
// have exec'd yet, so it is read again at the next look.
func newSession(proc string, kids []int, before map[int]bool) string {
	for _, kid := range kids {
		if before[kid] {
			continue
		}
		if env, err := environ(proc, kid); err == nil && uuidRE.MatchString(env[sessionVar]) {
			return env[sessionVar]
		}
	}
	return ""
}

// claudeProc is a claude run in a terminal, and what backup learned of it:
// the session it has open, its profile (CLAUDE_CONFIG_DIR), its directory, its
// plugins, and the credentials it was handed, with the extra hosts of its
// network filter. Where its environment can't be read (macOS shows no other
// process's), the credentials come from what its launch recorded
// (launchConnections). err says why it can't be saved.
type claudeProc struct {
	pid      int
	id       string
	config   string
	cwd      string
	plugins  []string
	conns    []string
	netAllow string
	err      error
}

// claudes is the process table and the claudes run in a terminal.
func (h host) claudes() (map[int]procStat, []claudeProc, error) {
	if h.proc != "" {
		return h.procClaudes()
	}
	return h.registryClaudes()
}

// procClaudes reads the claudes from /proc. The session each has open is the
// one its launch's file names (open.go), else the one a process it starts
// names: only a claude whose launch named none is watched for one.
func (h host) procClaudes() (map[int]procStat, []claudeProc, error) {
	ps, err := processes(h.proc)
	if err != nil {
		return nil, nil, fmt.Errorf("finding the open sessions reads %s: %w", h.proc, err)
	}
	pids := terminalClaudes(ps, h.uid)
	ids := map[int]string{}
	var unmarked []int
	for _, pid := range pids {
		if id := markedSession(h.proc, pid); id != "" {
			ids[pid] = id
			continue
		}
		unmarked = append(unmarked, pid)
	}
	for pid, id := range h.sessionIDs(unmarked) {
		ids[pid] = id
	}
	found := make([]claudeProc, len(pids))
	for i, pid := range pids {
		found[i] = h.procClaude(pid, ids[pid])
	}
	return ps, found, nil
}

// procClaude is what /proc says of claude pid, whose session is id ("" when
// none was found).
func (h host) procClaude(pid int, id string) claudeProc {
	c := claudeProc{pid: pid, id: id}
	if c.cwd, c.err = os.Readlink(procFile(h.proc, pid, "cwd")); c.err != nil {
		return c
	}
	if id == "" {
		c.err = fmt.Errorf("it started no process in %s that names its session (its status line runs every refreshInterval)", lookFor)
		if st, err := readStat(h.proc, pid); err == nil && st.stopped() {
			c.err = errors.New("it is stopped; bring it back (fg), then back up again")
		}
		return c
	}
	env, err := environ(h.proc, pid)
	if err != nil {
		c.err = err
		return c
	}
	args, err := cmdline(h.proc, pid)
	if err != nil {
		c.err = err
		return c
	}
	c.config, c.plugins, c.netAllow = env["CLAUDE_CONFIG_DIR"], pluginsOf(args), env["CLAUDE_SANDBOX_NET_ALLOW"]
	for _, conn := range connections {
		if env[conn.flag] == "1" {
			c.conns = append(c.conns, conn.name)
		}
	}
	return c
}

// registryEntry is the part of a claude's entry in Claude Code's registry,
// sessions/<pid>.json in its profile, that backup reads.
type registryEntry struct {
	PID       int    `json:"pid"`
	SessionID string `json:"sessionId"`
	Cwd       string `json:"cwd"`
	Kind      string `json:"kind"`
	ProcStart string `json:"procStart"`
	Spare     bool   `json:"spare"`
}

// registryClaudes reads the claudes from Claude Code's registry, in $HOME's
// profiles: ~/.claude, and ~/.claude-<n> as __claude starts them. An entry
// counts while its process is the one that wrote it, which ps says as Claude
// Code itself checks it: the process started when the entry's procStart says
// (or, an entry without one, runs a claude). A background agent's entry, or a
// spare's, is left out, as the terminal-less claudes are on Linux. The
// credentials each was handed are those its launch recorded.
func (h host) registryClaudes() (map[int]procStat, []claudeProc, error) {
	out, err := h.ps()
	if err != nil {
		return nil, nil, fmt.Errorf("finding the open sessions runs ps: %w", err)
	}
	ps, started, commands := parsePS(out)
	pruneLaunches(h.launches, started, time.Now())
	entries, _ := os.ReadDir(h.home)
	var found []claudeProc
	for _, profile := range entries {
		config := filepath.Join(h.home, profile.Name())
		if _, ok := instance(h.home, config); !ok && profile.Name() != ".claude" {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(config, "sessions"))
		for _, f := range files {
			name, isJSON := strings.CutSuffix(f.Name(), ".json")
			pid, err := strconv.Atoi(name)
			if !isJSON || err != nil {
				continue
			}
			data, err := os.ReadFile(filepath.Join(config, "sessions", f.Name()))
			var e registryEntry
			if err != nil || json.Unmarshal(data, &e) != nil || e.PID != pid {
				continue
			}
			start, runs := started[pid]
			switch {
			case !runs, e.Spare, e.Kind != "" && e.Kind != "interactive":
				continue
			case e.ProcStart != "" && strings.Join(strings.Fields(e.ProcStart), " ") != start:
				continue
			case e.ProcStart == "" && !strings.Contains(commands[pid], "claude"):
				continue
			}
			c := claudeProc{
				pid: pid, id: e.SessionID, config: config, cwd: e.Cwd,
				plugins: pluginsOf(strings.Fields(commands[pid])),
				conns:   launchConnections(h.launches, pid, start),
			}
			switch {
			case !uuidRE.MatchString(e.SessionID):
				c.err = errors.New("its registry entry names no session")
			case !filepath.IsAbs(e.Cwd):
				c.err = errors.New("its registry entry names no directory")
			}
			found = append(found, c)
		}
	}
	slices.SortFunc(found, func(a, b claudeProc) int { return a.pid - b.pid })
	return ps, found, nil
}

// parsePS reads psTable's lines: the process table, when each process
// started (the five words of lstart, one space apart), and its command line
// (its arguments one space apart, as ps joins them).
func parsePS(out []byte) (map[int]procStat, map[int]string, map[int]string) {
	ps, started, commands := map[int]procStat{}, map[int]string{}, map[int]string{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 7 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			continue
		}
		ps[pid] = procStat{ppid: ppid}
		started[pid] = strings.Join(f[2:7], " ")
		commands[pid] = strings.Join(f[7:], " ")
	}
	return ps, started, commands
}

// lstartLayout is how ps writes when a process started (lstart, in the C
// locale), as parsePS joins its five words.
const lstartLayout = "Mon Jan _2 15:04:05 2006"

// launchConnections is the credentials claude-launch handed the claude it
// started as process pid, as it recorded them on macOS
// (launcher/claude-launch.bash): a file in dir named after the process, which
// claude keeps from its launch (each execs the next), with one connection's
// name per line, written before claude ran. The process started at start
// (psTable's lstart, in UTC): a file older than that is an earlier process's
// that had the same PID, and says nothing of this one. A claude no launch
// recorded was handed none. Only a regular file is read, and of it only the
// names connections lists.
func launchConnections(dir string, pid int, start string) []string {
	if dir == "" {
		return nil
	}
	began, err := time.ParseInLocation(lstartLayout, start, time.UTC)
	if err != nil {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(dir, strconv.Itoa(pid)), os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }() // read only
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.ModTime().Before(began) {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, 256))
	if err != nil {
		return nil
	}
	named := map[string]bool{}
	for _, name := range strings.Fields(string(data)) {
		named[name] = true
	}
	var conns []string
	for _, c := range connections {
		if named[c.name] {
			conns = append(conns, c.name)
		}
	}
	return conns
}

// pruneLaunches removes from dir what launchConnections will never read
// again: the record of a process that no longer runs (it isn't in started),
// and whatever else is there, once it is staleAfter old, since a launch writes
// its record just before claude starts, which can be after ps listed the
// processes.
func pruneLaunches(dir string, started map[int]string, now time.Time) {
	if dir == "" {
		return
	}
	files, _ := os.ReadDir(dir)
	for _, f := range files {
		if pid, err := strconv.Atoi(f.Name()); err == nil {
			if _, runs := started[pid]; runs {
				continue
			}
		}
		if info, err := f.Info(); err == nil && now.Sub(info.ModTime()) > staleAfter {
			_ = os.Remove(filepath.Join(dir, f.Name()))
		}
	}
}

// openSessions is the sessions open on this machine, in tmux's order of
// sessions and windows, a stack's in their order in it after a window's
// others, then by directory, the other panes of their stacks (stackPanes),
// and a note for each claude whose session can't be saved.
func (h host) openSessions() ([]savedSession, []savedPane, []string, error) {
	ps, found, err := h.claudes()
	if err != nil {
		return nil, nil, nil, err
	}
	var panes map[int]pane
	if len(found) > 0 {
		panes = h.panes()
	}
	var sessions []savedSession
	var notes []string
	for _, c := range found {
		s, err := h.describeOpen(ps, panes, c)
		if err != nil {
			notes = append(notes, err.Error())
			continue
		}
		if !slices.ContainsFunc(sessions, func(o savedSession) bool { return o.ID == s.ID }) {
			sessions = append(sessions, s)
		}
	}
	slices.SortStableFunc(sessions, func(a, b savedSession) int {
		switch {
		case (a.TmuxSession == "") != (b.TmuxSession == ""):
			if a.TmuxSession == "" {
				return 1
			}
			return -1
		case a.TmuxSession != b.TmuxSession:
			return strings.Compare(a.TmuxSession, b.TmuxSession)
		case a.TmuxWindow != b.TmuxWindow:
			return a.TmuxWindow - b.TmuxWindow
		case a.TmuxStack != b.TmuxStack:
			return strings.Compare(a.TmuxStack, b.TmuxStack)
		case a.TmuxStackPlace != b.TmuxStackPlace:
			return a.TmuxStackPlace - b.TmuxStackPlace
		}
		return strings.Compare(a.Cwd, b.Cwd)
	})
	return sessions, stackPanes(sessions, panes), notes, nil
}

// stackPanes is the panes of the stacks sessions were in that hold none of
// them, in tmux's order of sessions and windows, a stack's in their order in
// it: what the restore opens a shell in, each, so that a stack comes back
// whole. The panes of a stack that held no saved session aren't, as nothing
// restores that stack.
func stackPanes(sessions []savedSession, panes map[int]pane) []savedPane {
	taken := map[string]map[int]bool{} // the places sessions held, by stack
	for _, s := range sessions {
		if s.TmuxStack == "" {
			continue
		}
		if taken[s.TmuxStack] == nil {
			taken[s.TmuxStack] = map[int]bool{}
		}
		taken[s.TmuxStack][s.TmuxStackPlace] = true
	}
	var saved []savedPane
	for _, p := range panes {
		if places, ok := taken[p.stack]; !ok || places[p.place] {
			continue
		}
		sp := savedPane{TmuxSession: p.session, TmuxWindow: p.window, TmuxStack: p.stack, TmuxStackPlace: p.place, TmuxStackOpen: p.open}
		if filepath.IsAbs(p.cwd) && rowSafe(p.cwd) {
			sp.Cwd = p.cwd
		}
		saved = append(saved, sp)
	}
	slices.SortFunc(saved, func(a, b savedPane) int {
		switch {
		case a.TmuxSession != b.TmuxSession:
			return strings.Compare(a.TmuxSession, b.TmuxSession)
		case a.TmuxWindow != b.TmuxWindow:
			return a.TmuxWindow - b.TmuxWindow
		case a.TmuxStack != b.TmuxStack:
			return strings.Compare(a.TmuxStack, b.TmuxStack)
		}
		return a.TmuxStackPlace - b.TmuxStackPlace
	})
	return saved
}

// describeOpen is the saved form of the session claude c has open, or why it
// can't be saved.
func (h host) describeOpen(ps map[int]procStat, panes map[int]pane, c claudeProc) (savedSession, error) {
	if c.cwd == "" && c.err != nil {
		return savedSession{}, fmt.Errorf("claude %d: %w", c.pid, c.err)
	}
	where := fmt.Sprintf("claude %d in %s", c.pid, tilde(h.home, c.cwd))
	if c.err != nil {
		return savedSession{}, fmt.Errorf("%s: %w", where, c.err)
	}
	if !rowSafe(c.cwd) {
		return savedSession{}, fmt.Errorf("%s: its directory's name holds a control character", where)
	}
	config := c.config
	if config == "" {
		config = filepath.Join(h.home, ".claude")
	}
	config = filepath.Clean(config)
	if _, ok := instance(h.home, config); !ok {
		return savedSession{}, fmt.Errorf("%s: its profile %s is not one __claude starts (~/.claude-<n>)", where, tilde(h.home, config))
	}
	paths, err := transcripts(config, c.id)
	if err != nil {
		return savedSession{}, fmt.Errorf("%s: session %s has no conversation to resume yet", where, c.id)
	}
	s, ok := load(paths[0], c.id)
	if !ok {
		return savedSession{}, fmt.Errorf("%s: session %s is not one /resume offers", where, c.id)
	}
	saved := savedSession{ID: c.id, Config: config, Cwd: c.cwd, Title: s.title, Connections: c.conns, Plugins: c.plugins}
	if rowSafe(c.netAllow) && c.netAllow != none {
		saved.NetAllow = c.netAllow
	}
	if p, ok := paneOf(ps, panes, c.pid); ok {
		if rowSafe(p.session) && p.session != none {
			saved.TmuxSession, saved.TmuxWindow = p.session, p.window
			if p.stack != "" && rowSafe(p.stack) {
				saved.TmuxStack, saved.TmuxStackPlace, saved.TmuxStackOpen = p.stack, p.place, p.open
			}
		}
	}
	return saved, nil
}

// pluginsOf is the plugins claude's arguments load, by name: the last element
// of each --plugin-dir. A name a row can't carry is left out.
func pluginsOf(args []string) []string {
	var names []string
	for i := 1; i < len(args); i++ {
		dir, ok := strings.CutPrefix(args[i], "--plugin-dir=")
		if !ok && args[i] == "--plugin-dir" && i+1 < len(args) {
			i++
			dir, ok = args[i], true
		}
		if !ok {
			continue
		}
		if name := filepath.Base(dir); rowSafe(name) && !strings.Contains(name, ",") && name != none && !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// rowSafe reports whether s can be a field of a row of picked: it holds no
// control character (a tab separates the fields, a newline the rows).
func rowSafe(s string) bool {
	return !strings.ContainsFunc(s, control)
}

// instance is the number __claude starts profile config with, config being
// $HOME/.claude-<n>.
func instance(home, config string) (string, bool) {
	n, ok := strings.CutPrefix(filepath.Clean(config), filepath.Join(home, ".claude-"))
	if !ok || n == "" || strings.Trim(n, "0123456789") != "" {
		return "", false
	}
	return n, true
}

// tilde is path with $HOME written ~.
func tilde(home, path string) string {
	if rest, ok := strings.CutPrefix(path, home); ok && home != "" && (rest == "" || rest[0] == '/') {
		return "~" + rest
	}
	return path
}

// stateDir is where claude-sessions keeps its files: claude-sessions in
// $XDG_STATE_HOME, else in ~/.local/state. The sandbox launcher binds neither
// writable, and Seatbelt's settings (settings.darwin.json) let no command
// write there, so no session can rewrite what restore will start, nor the
// credentials a launch recorded.
func stateDir(home string) string {
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "claude-sessions")
}

// backupDir is where backup keeps its backups.
func backupDir(home string) string {
	return filepath.Join(stateDir(home), "backups")
}

// launchDir is where claude-launch records, on macOS, the credentials it
// handed each claude it started (launchConnections); launcher/claude-launch.bash
// finds it the same way.
func launchDir(home string) string {
	return filepath.Join(stateDir(home), "launches")
}

// backupName is the file a backup made at t goes to: the names sort as the
// times do.
func backupName(t time.Time) string {
	return t.UTC().Format("20060102T150405Z") + ".json"
}

// backups is the backup files in dir, oldest first.
func backups(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		name := e.Name()
		if t, err := time.Parse("20060102T150405Z.json", name); err == nil && backupName(t) == name && e.Type().IsRegular() {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// backup saves the sessions open on this machine, and the other panes of
// their stacks, to a new file in dir, says on out what it saved and on notes
// what it couldn't, and keeps the maxBackups newest files. With no session
// open it writes nothing, so the last backup stays the one restore offers.
func backup(out, notes io.Writer, h host, dir string, now time.Time) error {
	sessions, panes, skipped, err := h.openSessions()
	if err != nil {
		return err
	}
	for _, n := range skipped {
		_, _ = fmt.Fprintln(notes, "claude-sessions: skipped", n)
	}
	if len(sessions) == 0 {
		_, err = fmt.Fprintln(out, "no session to back up: the last backup stays")
		return err
	}
	data, err := json.MarshalIndent(backupFile{Version: 1, Time: now, Sessions: sessions, Panes: panes}, "", "  ")
	if err != nil {
		return err
	}
	if err = os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	path := filepath.Join(dir, backupName(now))
	if err = writeAtomic(path, append(data, '\n')); err != nil {
		return err
	}
	if names, err := backups(dir); err == nil && len(names) > maxBackups {
		for _, name := range names[:len(names)-maxBackups] {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
	saved := count(len(sessions), "session")
	if len(panes) > 0 {
		them := "them"
		if len(sessions) == 1 {
			them = "it"
		}
		saved += ", and " + count(len(panes), "pane") + " stacked with " + them + ","
	}
	var b bytes.Buffer
	fmt.Fprintf(&b, "backed up %s to %s\n", saved, tilde(h.home, path))
	writeRows(&b, h.home, sessions, func(savedSession) string { return "  " })
	_, err = b.WriteTo(out)
	return err
}

// writeAtomic writes data to path through a file beside it, so a reader
// never sees half of it.
func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".backup-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }() // fails once renamed: nothing left
	if err = writeFile(tmp, 0o600, data); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// writeRows writes one line per session: what lead makes of it, its
// directory, its profile when that is not the first, its connections, and
// its title, the columns aligned.
func writeRows(w *bytes.Buffer, home string, sessions []savedSession, lead func(savedSession) string) {
	dirs, tags := make([]string, len(sessions)), make([]string, len(sessions))
	dirWidth, tagWidth := 0, 0
	for i, s := range sessions {
		dirs[i] = tilde(home, s.Cwd)
		var t []string
		if n, _ := instance(home, s.Config); n != "1" {
			t = append(t, "profile "+n)
		}
		tags[i] = strings.Join(append(t, s.Connections...), " ")
		dirWidth = max(dirWidth, utf8.RuneCountInString(dirs[i]))
		tagWidth = max(tagWidth, utf8.RuneCountInString(tags[i]))
	}
	for i, s := range sessions {
		line := lead(s) + pad(dirs[i], dirWidth) + "  "
		if tagWidth > 0 {
			line += pad(tags[i], tagWidth) + "  "
		}
		w.WriteString(strings.TrimRight(line+s.Title, " ") + "\n")
	}
}

// backupTime is when the backup in file name was made, which its name says.
func backupTime(name string) time.Time {
	t, _ := time.Parse("20060102T150405Z.json", name) // backups lists only names that parse
	return t
}

// readBackup reads the backup at path.
func readBackup(home, path string) (backupFile, error) {
	var b backupFile
	data, err := os.ReadFile(path)
	if err != nil {
		return b, err
	}
	if err = json.Unmarshal(data, &b); err != nil {
		return b, fmt.Errorf("%s: %w", tilde(home, path), err)
	}
	return b, nil
}

// orNone is s, or none for an empty s.
func orNone(s string) string {
	if s == "" {
		return none
	}
	return s
}
