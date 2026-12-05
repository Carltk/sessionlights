//go:build darwin

package main

// macOS process probes through sysctl kern.proc.pid: whether a pid is alive,
// what it is, when it started, and which claude process owns this hook run.
// There is no /proc and no cgo here; x/sys/unix wraps the sysctl call.
// Terminal-window probes return nothing until the viewer arrives (issue #1,
// part 2): lights work without them.

import (
	"bytes"
	"os"

	"golang.org/x/sys/unix"
)

// darwinZombie is SZOMB from <sys/proc.h>. x/sys does not export the BSD
// process states. A zombie has already exited and is only waiting to be
// reaped, so it is not a live session.
const darwinZombie = 5

type darwinProc struct{}

func procInfo() Proc { return darwinProc{} }

// darwinComm trims a kernel command name at its NUL. p_comm is a fixed
// 17-byte buffer (MAXCOMLEN + 1) and is not always NUL-terminated when full.
func darwinComm(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

// darwinStartMs converts a kinfo_proc start time to unix milliseconds.
func darwinStartMs(tv unix.Timeval) int64 {
	return tv.Sec*1000 + int64(tv.Usec)/1000
}

// Info implements Proc. A zombie counts as gone.
func (darwinProc) Info(pid int) (bool, string, int64) {
	if pid <= 0 {
		return false, "", 0
	}
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return false, "", 0
	}
	if kp.Proc.P_stat == darwinZombie {
		return false, "", 0
	}
	return true, darwinComm(kp.Proc.P_comm[:]), darwinStartMs(kp.Proc.P_starttime)
}

type darwinProbe struct{ proc darwinProc }

func newProbe() sessionProbe { return darwinProbe{} }

// SessionPID walks up from this process to the nearest claude ancestor.
func (darwinProbe) SessionPID() (int, int64) {
	pid := os.Getpid()
	for i := 0; i < 32; i++ { // bounded, as on the other platforms
		kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil {
			return 0, 0
		}
		if isClaudeExe(darwinComm(kp.Proc.P_comm[:])) {
			return pid, darwinStartMs(kp.Proc.P_starttime)
		}
		ppid := int(kp.Eproc.Ppid)
		if ppid <= 1 || ppid == pid {
			return 0, 0
		}
		pid = ppid
	}
	return 0, 0
}

func (darwinProbe) TerminalWindow(int) *Window  { return nil }
func (darwinProbe) ForegroundTerminal() *Window { return nil }
