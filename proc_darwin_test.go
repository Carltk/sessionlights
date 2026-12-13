//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestDarwinCommTrimsAtNUL(t *testing.T) {
	cases := []struct{ in, want string }{
		{"claude", "claude"},
		{"claude\x00junk", "claude"},
		{"a name longer than 16\x00", "a name longer than 16"},
		{"", ""},
	}
	for _, c := range cases {
		if got := darwinComm([]byte(c.in)); got != c.want {
			t.Errorf("darwinComm(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestDarwinStartMs(t *testing.T) {
	tv := unix.Timeval{Sec: 1700000000, Usec: 123456}
	if got := darwinStartMs(tv); got != 1700000000123 {
		t.Fatalf("darwinStartMs = %d, want 1700000000123", got)
	}
}

func TestDarwinProcArgsExe(t *testing.T) {
	cases := []struct {
		name string
		in   []byte
		want string
	}{
		{
			name: "valid procargs2",
			in:   []byte("\x02\x00\x00\x00/Users/u/.local/share/claude/versions/2.1.335\x00\x00\x00claude\x00"),
			want: "/Users/u/.local/share/claude/versions/2.1.335",
		},
		{name: "too short", in: []byte("\x01\x00\x00\x00"), want: ""},
		{name: "empty path", in: []byte("\x01\x00\x00\x00\x00argv0\x00"), want: ""},
		{name: "missing nul", in: []byte("\x01\x00\x00\x00/usr/bin/claude"), want: ""},
	}
	for _, c := range cases {
		if got := darwinProcArgsExe(c.in); got != c.want {
			t.Errorf("%s: darwinProcArgsExe = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestDarwinProcInfoLive(t *testing.T) {
	p := darwinProc{}
	alive, exe, start := p.Info(os.Getpid())
	if !alive || exe == "" || start <= 0 {
		t.Fatalf("Info(self) = %v %q %d, want a live named process with a start time", alive, exe, start)
	}
	if now := time.Now().UnixMilli(); start > now {
		t.Fatalf("start time %d is in the future", start)
	}
	execPath := darwinExecPath(os.Getpid())
	if execPath == "" {
		t.Fatal("darwinExecPath(self) returned empty string")
	}
	if selfExe, err := os.Executable(); err == nil {
		if wantBase, gotBase := filepath.Base(selfExe), filepath.Base(execPath); gotBase != wantBase {
			t.Fatalf("darwinExecPath(self) = %q (base %q), want base %q", execPath, gotBase, wantBase)
		}
	}
	for _, pid := range []int{0, -1, 1 << 30} {
		if alive, _, _ := p.Info(pid); alive {
			t.Errorf("Info(%d) reported alive", pid)
		}
	}
}

// TestDarwinProbeOnRealTree: under `go test` there is usually no claude
// ancestor; when there is (run from a Claude Code session) it must be a live
// claude with a start time.
func TestDarwinProbeOnRealTree(t *testing.T) {
	pid, start := newProbe().SessionPID()
	if pid == 0 {
		t.Skip("no claude ancestor")
	}
	alive, exe, st := procInfo().Info(pid)
	if !alive || !isClaudeExe(exe) || st != start || start == 0 {
		t.Fatalf("pid %d: alive %v exe %q start %d vs %d", pid, alive, exe, st, start)
	}
}

func TestDarwinProbeDaemonWorker(t *testing.T) {
	// claude daemon (comm claude) -> bg-pty-host -> session worker -> hook.
	// Host and worker exec the release binary, so their comm is the version.
	type procRow struct {
		comm string
		ppid int
		exe  string
	}
	procs := map[int]procRow{
		10: {comm: "claude", ppid: 1},
		20: {comm: "2.1.335", ppid: 10, exe: "/Users/u/.local/share/claude/versions/2.1.335"},
		30: {comm: "2.1.335", ppid: 20, exe: "/Users/u/.local/share/claude/versions/2.1.335"},
		40: {comm: "bun", ppid: 30},
		50: {comm: "2.1.335", ppid: 1, exe: "/opt/other/versions/2.1.335"},
		60: {comm: "2.1.346", ppid: 1, exe: "/Users/u/.local/bin/claude"},
		70: {comm: "node", ppid: 60},
	}
	p := darwinProc{
		lookup: func(pid int) (string, int, int64, bool, bool) {
			r, ok := procs[pid]
			if !ok {
				return "", 0, 0, false, false
			}
			return r.comm, r.ppid, 1700000000000 + int64(pid), false, true
		},
		exeOf: func(pid int) string {
			return procs[pid].exe
		},
	}
	d := darwinProbe{proc: p}
	if pid, _ := d.sessionPIDFrom(40); pid != 30 {
		t.Fatalf("session pid = %d, want the worker 30, not the daemon 10", pid)
	}
	if pid, _ := d.sessionPIDFrom(70); pid != 60 {
		t.Fatalf("session pid = %d, want native-installer symlinked claude 60", pid)
	}
	if _, exe, _ := p.Info(30); !isClaudeExe(exe) {
		t.Fatalf("worker name %q not taken for claude", exe)
	}
	if _, exe, _ := p.Info(60); !isClaudeExe(exe) {
		t.Fatalf("symlinked claude name %q not taken for claude", exe)
	}
	if _, exe, _ := p.Info(50); isClaudeExe(exe) {
		t.Fatal("a non-claude versions/ binary taken for claude")
	}
}
