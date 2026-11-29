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
