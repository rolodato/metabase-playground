//go:build !windows

package main

// --- process control, Unix half (see proc_windows.go) ----------------------------
//
// Signals, session leaders and exec-replace all exist here, so these are thin wrappers;
// the Windows half has to reach for a different mechanism for each one.

import (
	"os"
	"os/exec"
	"syscall"
)

func pidAlive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

func signalTerm(pid int) { syscall.Kill(pid, syscall.SIGTERM) }
func signalKill(pid int) { syscall.Kill(pid, syscall.SIGKILL) }

// killTree SIGTERMs the whole process group. spawn() made pid a session leader, so the
// group is pid plus everything it started (vite/tsx/esbuild under `npx concurrently`).
func killTree(pid int) { syscall.Kill(-pid, syscall.SIGTERM) }

// detachAttr makes a spawned child a session leader, so it outlives mbp and owns a
// process group killTree can take out in one call.
func detachAttr() *syscall.SysProcAttr { return &syscall.SysProcAttr{Setsid: true} }

// lockFile waits until no other holder, in this process or another, has path. The kernel releases it when we exit.
func lockFile(path string) (unlock func()) {
	f := must1(os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600))
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err == nil {
			return func() { f.Close() }
		}
		if err != syscall.EINTR {
			f.Close()
			must(err)
		}
	}
}

// execReplace replaces this process with argv; it does not return. argv[0] may be a bare
// name or a path. Callers rely on the replacement: `mbp serve` re-execs itself on every
// source change, which would otherwise nest a process per restart.
func execReplace(argv, env []string) {
	must(syscall.Exec(must1(exec.LookPath(argv[0])), argv, env))
}
