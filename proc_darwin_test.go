//go:build darwin

package main

import (
	"os"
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

func TestDarwinProcInfoLive(t *testing.T) {
	p := darwinProc{}
	alive, exe, start := p.Info(os.Getpid())
	if !alive || exe == "" || start <= 0 {
		t.Fatalf("Info(self) = %v %q %d, want a live named process with a start time", alive, exe, start)
	}
	if now := time.Now().UnixMilli(); start > now {
		t.Fatalf("start time %d is in the future", start)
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
