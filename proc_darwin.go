//go:build darwin

package main

// macOS process probes through sysctl kern.proc.pid and kern.procargs2:
// whether a pid is alive, what it is, when it started, and which claude
// process owns this hook run. There is no /proc and no cgo here; x/sys/unix
// wraps the sysctl calls. Terminal-window probes return nothing until the
// viewer arrives (issue #1, part 2): lights work without them.

import (
	"bytes"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// darwinZombie is SZOMB from <sys/proc.h>. x/sys does not export the BSD
// process states. A zombie has already exited and is only waiting to be
// reaped, so it is not a live session.
const darwinZombie = 5

type darwinProc struct {
	// Optional test hooks; nil in production uses sysctl.
	lookup func(pid int) (comm string, ppid int, startMs int64, zombie bool, ok bool)
	exeOf  func(pid int) string
}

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

// darwinProcArgsExe extracts the NUL-terminated executable path from a
// sysctl kern.procargs2 buffer, skipping the 4-byte argc prefix.
func darwinProcArgsExe(b []byte) string {
	if len(b) <= 4 {
		return ""
	}
	b = b[4:]
	i := bytes.IndexByte(b, 0)
	if i <= 0 {
		return ""
	}
	return string(b[:i])
}

func darwinExecPath(pid int) string {
	b, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return ""
	}
	return darwinProcArgsExe(b)
}

// claudeRelease reports whether exe is a Claude Code release binary,
// .../claude/versions/<version>.
func claudeRelease(exe string) bool {
	if exe == "" {
		return false
	}
	dir := filepath.Dir(exe)
	return filepath.Base(dir) == "versions" && filepath.Base(filepath.Dir(dir)) == "claude"
}

func (p darwinProc) execPath(pid int) string {
	if p.exeOf != nil {
		return p.exeOf(pid)
	}
	return darwinExecPath(pid)
}

func (p darwinProc) stat(pid int) (comm string, ppid int, startMs int64, zombie bool, ok bool) {
	if p.lookup != nil {
		comm, ppid, startMs, zombie, ok = p.lookup(pid)
	} else {
		kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
		if err != nil {
			return "", 0, 0, false, false
		}
		comm = darwinComm(kp.Proc.P_comm[:])
		ppid = int(kp.Eproc.Ppid)
		startMs = darwinStartMs(kp.Proc.P_starttime)
		zombie = kp.Proc.P_stat == darwinZombie
		ok = true
	}
	if !ok || zombie {
		return comm, ppid, startMs, zombie, ok
	}
	// Native-installer sessions invoked via ~/.local/bin/claude symlink and
	// daemon session workers exec'ing the version binary directly both have
	// p_comm set to the version ("2.1.346"), not "claude". Without checking
	// kern.procargs2 for either a claude basename or .../claude/versions/<v>,
	// the walk skips the session/worker and lands on the supervisor or 0.
	if !isClaudeExe(comm) {
		if exe := p.execPath(pid); isClaudeExe(filepath.Base(exe)) || claudeRelease(exe) {
			comm = "claude"
		}
	}
	return comm, ppid, startMs, false, true
}

// Info implements Proc. A zombie counts as gone.
func (p darwinProc) Info(pid int) (bool, string, int64) {
	if pid <= 0 {
		return false, "", 0
	}
	comm, _, startMs, zombie, ok := p.stat(pid)
	if !ok || zombie {
		return false, "", 0
	}
	return true, comm, startMs
}

type darwinProbe struct{ proc darwinProc }

func newProbe() sessionProbe { return darwinProbe{} }

// SessionPID walks up from this process to the nearest claude ancestor.
func (d darwinProbe) SessionPID() (int, int64) { return d.sessionPIDFrom(os.Getpid()) }

func (d darwinProbe) sessionPIDFrom(pid int) (int, int64) {
	for i := 0; i < 32; i++ { // bounded, as on the other platforms
		comm, ppid, startMs, zombie, ok := d.proc.stat(pid)
		if !ok {
			return 0, 0
		}
		if !zombie && isClaudeExe(comm) {
			return pid, startMs
		}
		if ppid <= 1 || ppid == pid {
			return 0, 0
		}
		pid = ppid
	}
	return 0, 0
}

func (darwinProbe) TerminalWindow(int) *Window  { return nil }
func (darwinProbe) ForegroundTerminal() *Window { return nil }
