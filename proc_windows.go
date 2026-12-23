//go:build windows

package main

// --- process control, Windows half (see proc_unix.go) ----------------------------
//
// Windows has no signals, no process group addressable by a negative pid, and no
// exec-replace, so each of these is a different mechanism behind the same contract.

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"
)

const (
	queryLimitedInfo      = 0x1000            // PROCESS_QUERY_LIMITED_INFORMATION
	stillActive           = 259               // STILL_ACTIVE
	createNoWindow        = 0x08000000        // CREATE_NO_WINDOW
	createNewProcessGroup = 0x00000200        // CREATE_NEW_PROCESS_GROUP
	sharingViolation      = syscall.Errno(32) // ERROR_SHARING_VIOLATION
)

// pidAlive opens the process and asks for its exit code: OpenProcess alone also succeeds
// for a pid that has exited while a handle to it is still open, which would make a stale
// pidfile read as running and leave `mbp start` refusing to start anything.
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := syscall.OpenProcess(queryLimitedInfo, false, uint32(pid))
	if err != nil {
		return false
	}
	defer syscall.CloseHandle(h)
	var code uint32
	if syscall.GetExitCodeProcess(h, &code) != nil {
		return false
	}
	return code == stillActive
}

// signalTerm is signalKill. There is no graceful stop for a process that shares no console
// with us, so the JVM never gets to flush.
// ponytail: add a GenerateConsoleCtrlEvent dance if an unclean Metabase shutdown bites.
func signalTerm(pid int) { signalKill(pid) }

func signalKill(pid int) {
	if p, err := os.FindProcess(pid); err == nil {
		p.Kill() // TerminateProcess
	}
}

// killTree kills pid and its descendants. In-process this needs a Job Object from
// golang.org/x/sys, and taskkill ships with Windows, so shell out instead.
func killTree(pid int) {
	exec.Command("taskkill", "/T", "/F", "/PID", strconv.Itoa(pid)).Run()
}

// detachAttr gives the child a hidden console of its own, which everything it starts inherits.
// Not DETACHED_PROCESS: that leaves it with no console, so Windows opens a new one, with a
// window, for each console program it runs (npm, git, taskkill).
func detachAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{CreationFlags: createNoWindow | createNewProcessGroup}
}

// lockFile opens path with no sharing, so a second open fails until the first handle is closed (or its process exits).
// The syscall package has no LockFileEx.
func lockFile(path string) (unlock func()) {
	p := must1(syscall.UTF16PtrFromString(path))
	for {
		h, err := syscall.CreateFile(p, syscall.GENERIC_READ|syscall.GENERIC_WRITE, 0, nil, syscall.OPEN_ALWAYS, syscall.FILE_ATTRIBUTE_NORMAL, 0)
		if err == nil {
			return func() { syscall.CloseHandle(h) }
		}
		if err != sharingViolation {
			must(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// execReplace runs argv as a child and exits with its status, because Windows has no
// execve. mbp stays in the tree as a thin parent.
// ponytail: `mbp serve` re-execs itself on a source change, so each restart nests one
// more parent here. Bounded by restarts in one session; a Job Object would fix it.
func execReplace(argv, env []string) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = env
	cmd.Run()
	code := 1
	if cmd.ProcessState != nil {
		code = cmd.ProcessState.ExitCode()
	}
	os.Exit(code)
}
