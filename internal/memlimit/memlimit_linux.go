//go:build linux

/*
 * Copyright 2026 The Gremlins Authors
 *
 *    Licensed under the Apache License, Version 2.0 (the "License");
 *    you may not use this file except in compliance with the License.
 *    You may obtain a copy of the License at
 *
 *        http://www.apache.org/licenses/LICENSE-2.0
 *
 *    Unless required by applicable law or agreed to in writing, software
 *    distributed under the License is distributed on an "AS IS" BASIS,
 *    WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 *    See the License for the specific language governing permissions and
 *    limitations under the License.
 */

package memlimit

import (
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Enforced reports whether Wrap caps anything on this platform.
const Enforced = true

// limitEnv carries the limit from Wrap to the re-executed helper.
const limitEnv = "GREMLINS_INTERNAL_RLIMIT_AS"

// helperName is the helper's argv[0]. A process is the helper only when it
// has both this name and limitEnv: the variable alone, exported by hand,
// leaves gremlins running as gremlins.
const helperName = "gremlins-memlimit"

// self is the running executable. /proc/self/exe names it even when the file
// has since been replaced or removed.
const self = "/proc/self/exe"

// Wrap makes cmd, which has not started, start with its address space capped
// at l: soft and hard RLIMIT_AS, as `ulimit -v` sets them, so that the
// processes it starts inherit the cap. Zero leaves cmd alone, and so does a
// command that would not start anyway, so that its Start fails as it did.
//
// The cap is set before the program is executed, not after it starts. The
// difference is not a race but what the program does with it: the Go runtime
// sizes the address space it reserves at start-up by the limit it finds, so a
// test binary capped after it started has already reserved more than a binary
// started under the same `ulimit -v`, and a cap the latter runs within kills
// the former before its first test. No system call sets the limit of a child
// between fork and exec, so cmd runs the executable gremlins is running,
// which sets the limit on itself and executes the command in its place:
// same process, same process group, same arguments, environment and
// directory.
//
// A command with no Env gets what Start would have given it: the caller's
// environment, with PWD set to Dir when Dir is set.
func Wrap(cmd *exec.Cmd, l Limit) {
	if l == 0 || cmd.Err != nil || !startable(cmd) {
		return
	}
	args := cmd.Args
	if len(args) == 0 {
		// Start runs a command with no Args with Path as argv[0].
		args = []string{cmd.Path}
	}
	cmd.Args = append([]string{helperName, cmd.Path}, args...)
	cmd.Path = self
	env := cmd.Env
	if env == nil {
		env = withPWD(os.Environ(), cmd.Dir)
	}
	cmd.Env = append(withoutLimit(env), limitEnv+"="+strconv.FormatUint(uint64(l), 10))
}

// withPWD is env with PWD set to dir, as Start sets it for a command whose
// Env is nil and whose Dir is set; env as it is when dir is empty or cannot
// be made absolute, as Start leaves it then.
func withPWD(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return env
	}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, "PWD=") {
			out = append(out, kv)
		}
	}

	return append(out, "PWD="+abs)
}

// startable reports whether cmd's program is a file Start could execute.
// A relative path is relative to cmd.Dir, as it is for Start.
func startable(cmd *exec.Cmd) bool {
	path := cmd.Path
	if !filepath.IsAbs(path) && cmd.Dir != "" {
		path = filepath.Join(cmd.Dir, path)
	}

	return unix.Access(path, unix.X_OK) == nil
}

func withoutLimit(env []string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		if !strings.HasPrefix(kv, limitEnv+"=") {
			out = append(out, kv)
		}
	}

	return out
}

// init turns a process Wrap started into the helper: it caps itself and
// executes the wrapped command. It never returns from that.
//
//nolint:gochecknoinits // the helper must run before the program it is part of
func init() {
	raw, ok := os.LookupEnv(limitEnv)
	if !ok || len(os.Args) == 0 || os.Args[0] != helperName {
		return
	}
	p, err := helperPlan(raw, os.Args, os.Environ())
	onError(err, die)
	restoreFileLimit()
	quiesce()
	capped, errno := p.exec()
	if !capped {
		die(fmt.Errorf("memory limit: %w", errno))
	}
	p.report(unix.Stderr, errno)
	kill()
}

// helperPlan is the plan the helper started with argv and env carries out:
// to execute argv[1] with argv[2:] under a cap of raw bytes, in env without
// the variable that made it the helper. It runs in the test process too,
// where its coverage is seen, which init's is not.
func helperPlan(raw string, argv, env []string) (*plan, error) {
	if len(argv) < 3 {
		return nil, fmt.Errorf("memory limit: helper started with %d arguments, want a program and its argv", len(argv)-1)
	}

	return prepare(raw, argv[1], argv[2:], withoutLimit(env))
}

// onError hands err to handle when there is one. It is init's check, kept
// apart so that the test process, where init's coverage is not seen, can
// run it with a handler that does not kill it.
func onError(err error, handle func(error)) {
	if err != nil {
		handle(err)
	}
}

// die reports err, which the helper met before it capped itself, and kills
// the helper.
func die(err error) {
	fmt.Fprintf(os.Stderr, "gremlins: %v\n", err)
	kill()
}

// kill ends the helper by SIGKILL. The command never ran. Ending by a signal
// makes it read as a run that reached no verdict, which is what it is,
// rather than as an exit status a test could have chosen. It allocates
// nothing, so that the helper can call it under the cap.
func kill() {
	unix.RawSyscall(unix.SYS_KILL, uintptr(unix.Getpid()), uintptr(unix.SIGKILL), 0)
	os.Exit(1) // not reached: SIGKILL is delivered before kill returns
}

// plan is everything the helper needs from the moment it caps its address
// space until it executes the command, built before the cap.
//
// Once the cap is set, the helper's own Go runtime must not map another
// byte. The helper was started without a cap, so its runtime has already
// reserved the address space it reserves for an unlimited process, which can
// be as much as a test binary's cap or more: any mmap the runtime makes after
// the cap can fail, and a failed mmap is a fatal "runtime: out of memory" or
// "cannot allocate memory", exit status 2, which reads as a test's verdict.
// A heap allocation that grows the heap, a span or a profiler bucket from
// persistentalloc, and a thread another P starts while it looks for work can
// each need one, at a moment no caller controls. So nothing between the cap
// and the exec runs Go code: both are raw system calls on prepared memory,
// the runtime is left nothing to do meanwhile (quiesce), and a failed exec is
// reported with raw writes of prepared bytes.
type plan struct {
	limit  unix.Rlimit
	path   *byte
	argv   []*byte
	envv   []*byte
	prefix string // what the report of a failed exec starts with
}

// prepare builds the plan to execute path with args and env under a cap of
// raw bytes, never above the hard limit the process already has.
func prepare(raw, path string, args, env []string) (*plan, error) {
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("memory limit %q: %w", raw, err)
	}
	var own unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_AS, &own); err != nil {
		return nil, fmt.Errorf("memory limit: %w", err)
	}
	v = min(v, own.Max)
	p := &plan{limit: unix.Rlimit{Cur: v, Max: v}, prefix: "gremlins: memory limit: exec " + path + ": "}
	if p.path, err = syscall.BytePtrFromString(path); err == nil {
		if p.argv, err = syscall.SlicePtrFromStrings(args); err == nil {
			p.envv, err = syscall.SlicePtrFromStrings(env)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("memory limit: exec %s: %w", path, err)
	}

	return p, nil
}

// exec caps the running process's address space and executes the plan's
// command in its place. It returns only on failure: whether the cap was set,
// and the error of the call that failed. It allocates nothing.
func (p *plan) exec() (bool, syscall.Errno) {
	_, _, errno := unix.RawSyscall6(unix.SYS_PRLIMIT64, 0, unix.RLIMIT_AS, uintptr(unsafe.Pointer(&p.limit)), 0, 0, 0) //nolint:gosec // G103: the call reads prepared memory
	if errno != 0 {
		return false, errno
	}
	_, _, errno = unix.RawSyscall(unix.SYS_EXECVE,
		uintptr(unsafe.Pointer(p.path)),     //nolint:gosec // G103: the call reads prepared memory
		uintptr(unsafe.Pointer(&p.argv[0])), //nolint:gosec // G103: the call reads prepared memory
		uintptr(unsafe.Pointer(&p.envv[0]))) //nolint:gosec // G103: the call reads prepared memory

	return true, errno
}

// report writes to fd that the plan's command could not be executed, and
// why. It allocates nothing: an Errno's text is a constant for every errno
// Linux defines, which are the only ones execve returns.
func (p *plan) report(fd int, errno syscall.Errno) {
	for _, s := range []string{p.prefix, errno.Error(), "\n"} {
		unix.RawSyscall(unix.SYS_WRITE, uintptr(fd), uintptr(unsafe.Pointer(unsafe.StringData(s))), uintptr(len(s))) //nolint:gosec // G103: the call reads prepared memory
	}
}

// restoreFileLimit puts back the RLIMIT_NOFILE the helper started with,
// which the Go runtime raised at start-up and which the command must not
// inherit. Only syscall.Exec knows that limit, and it restores it before it
// calls execve, so an exec that cannot succeed restores it and returns.
func restoreFileLimit() {
	_ = syscall.Exec("", nil, nil)
}

// quiesce leaves the helper's runtime nothing to do while it holds its only
// P: no GC cycle running or due, no other P for a goroutine to run on or a
// thread to be started for, and a fresh time slice, so that nothing is
// preempted between the cap and the exec.
func quiesce() {
	debug.SetGCPercent(-1) // waits for a cycle under way to finish
	debug.SetMemoryLimit(math.MaxInt64)
	runtime.GOMAXPROCS(1)
	runtime.Gosched()
}
