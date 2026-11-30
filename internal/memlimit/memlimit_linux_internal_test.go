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
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func ownAS(t *testing.T) unix.Rlimit {
	t.Helper()
	var lim unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_AS, &lim); err != nil {
		t.Fatal(err)
	}

	return lim
}

// missingPlan is a plan to execute a program that does not exist, under the
// address-space limits this test process already has, so that its exec
// changes nothing and returns.
func missingPlan(t *testing.T) (*plan, string) {
	t.Helper()
	missing := filepath.Join(t.TempDir(), "missing")
	p, err := prepare(strconv.FormatUint(math.MaxUint64, 10), missing, []string{missing, "arg"}, []string{"K=V"})
	if err != nil {
		t.Fatal(err)
	}
	p.limit = ownAS(t)

	return p, missing
}

// Under the cap the helper's runtime can map nothing more, and an allocation
// that needs a mapping kills it with "fatal error: runtime: out of memory".
// What runs under the cap must allocate nothing at all.
//
// Not parallel: AllocsPerRun counts every allocation the process makes.
//
//nolint:paralleltest // AllocsPerRun counts every allocation the process makes
func TestUnderTheCapNothingIsAllocated(t *testing.T) {
	p, missing := missingPlan(t)
	var (
		capped bool
		errno  syscall.Errno
	)
	if n := testing.AllocsPerRun(100, func() { capped, errno = p.exec() }); n != 0 {
		t.Errorf("exec allocates %v times", n)
	}
	if !capped || !errors.Is(errno, syscall.ENOENT) {
		t.Errorf("exec of a missing program = %v, %v, want true, ENOENT", capped, errno)
	}

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if n := testing.AllocsPerRun(100, func() { p.report(int(w.Fd()), errno) }); n != 0 {
		t.Errorf("report allocates %v times", n)
	}
	_ = w.Close()
	got, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	want := "gremlins: memory limit: exec " + missing + ": no such file or directory\n"
	if len(got) != 101*len(want) || string(got[:len(want)]) != want {
		t.Errorf("report wrote %q, want %q 101 times", got, want)
	}
}

// A cap that cannot be set leaves the process uncapped, and exec says so.
func TestExecWithAnImpossibleCap(t *testing.T) {
	t.Parallel()
	p, _ := missingPlan(t)
	p.limit = unix.Rlimit{Cur: 2, Max: 1} // soft above hard: EINVAL
	if capped, errno := p.exec(); capped || !errors.Is(errno, syscall.EINVAL) {
		t.Errorf("exec = %v, %v, want false, EINVAL", capped, errno)
	}
}

func TestPrepare(t *testing.T) {
	t.Parallel()
	own := ownAS(t)
	p, err := prepare("1073741824", "/bin/prog", []string{"prog"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := min(1<<30, own.Max); p.limit != (unix.Rlimit{Cur: want, Max: want}) {
		t.Errorf("limit = %+v, want %d both", p.limit, want)
	}
	if p.prefix != "gremlins: memory limit: exec /bin/prog: " {
		t.Errorf("prefix = %q", p.prefix)
	}
	if len(p.argv) != 2 || p.argv[1] != nil || len(p.envv) != 1 || p.envv[0] != nil {
		t.Errorf("argv %v and envv %v are not nil-terminated", p.argv, p.envv)
	}
	if p, err := prepare(strconv.FormatUint(math.MaxUint64, 10), "/bin/prog", nil, nil); err != nil || p.limit.Max != own.Max {
		t.Errorf("a limit above the hard limit: %+v, %v, want the hard limit %d", p, err, own.Max)
	}
	for _, c := range []struct {
		raw, path string
		args, env []string
	}{
		{raw: "x", path: "/bin/prog"},
		{raw: "-1", path: "/bin/prog"},
		{raw: "1", path: "/bin/\x00prog"},
		{raw: "1", path: "/bin/prog", args: []string{"a\x00"}},
		{raw: "1", path: "/bin/prog", env: []string{"K=\x00"}},
	} {
		if p, err := prepare(c.raw, c.path, c.args, c.env); err == nil {
			t.Errorf("prepare(%q, %q, %q, %q) = %+v, want an error", c.raw, c.path, c.args, c.env, p)
		}
	}
}

func TestHelperPlan(t *testing.T) {
	t.Parallel()
	for argc, argv := range [][]string{{helperName}, {helperName, "/bin/prog"}} {
		want := "memory limit: helper started with " + strconv.Itoa(argc) + " arguments, want a program and its argv"
		if p, err := helperPlan("1", argv, nil); err == nil || err.Error() != want {
			t.Errorf("helperPlan(%q) = %+v, %v, want the error %q", argv, p, err, want)
		}
	}
	if p, err := helperPlan("x", []string{helperName, "/bin/prog", "prog"}, nil); err == nil {
		t.Errorf("helperPlan with an unreadable limit = %+v, want an error", p)
	}
	// The fewest arguments a helper runs with: the program and its argv[0].
	p, err := helperPlan("1", []string{helperName, "/bin/prog", "prog"}, []string{limitEnv + "=1", "K=V"})
	if err != nil {
		t.Fatal(err)
	}
	if p.prefix != "gremlins: memory limit: exec /bin/prog: " {
		t.Errorf("prefix = %q, want the program argv[1] names", p.prefix)
	}
	// prog and the nil that ends argv; K=V alone and its nil.
	if len(p.argv) != 2 || len(p.envv) != 2 {
		t.Errorf("argv has %d entries and envv %d, want 2 and 2", len(p.argv), len(p.envv))
	}
}

func TestOnError(t *testing.T) {
	t.Parallel()
	var handled []error
	record := func(err error) { handled = append(handled, err) }
	onError(nil, record)
	if len(handled) != 0 {
		t.Fatalf("no error was handled as %v", handled)
	}
	boom := errors.New("boom")
	onError(boom, record)
	if len(handled) != 1 || !errors.Is(handled[0], boom) {
		t.Errorf("handled %v, want only %v", handled, boom)
	}
}

// TestQuiesce leaves the runtime no collection to run and one P.
//
// Not parallel: it changes the whole process's GC and GOMAXPROCS, and puts
// them back.
//
//nolint:paralleltest // it changes the whole process's GC and GOMAXPROCS
func TestQuiesce(t *testing.T) {
	procs := runtime.GOMAXPROCS(0)
	gc := debug.SetGCPercent(100)
	memLimit := debug.SetMemoryLimit(-1)
	t.Cleanup(func() {
		runtime.GOMAXPROCS(procs)
		debug.SetGCPercent(gc)
		debug.SetMemoryLimit(memLimit)
	})

	quiesce()

	if got := debug.SetGCPercent(-1); got != -1 {
		t.Errorf("GC percent = %d, want -1 (off)", got)
	}
	if got := debug.SetMemoryLimit(-1); got != math.MaxInt64 {
		t.Errorf("memory limit = %d, want none (math.MaxInt64)", got)
	}
	if got := runtime.GOMAXPROCS(0); got != 1 {
		t.Errorf("GOMAXPROCS = %d, want 1", got)
	}
}
