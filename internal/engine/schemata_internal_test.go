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

package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-gremlins/gremlins/internal/coverage"
	"github.com/go-gremlins/gremlins/internal/engine/workdir"
	"github.com/go-gremlins/gremlins/internal/engine/workerpool"
	"github.com/go-gremlins/gremlins/internal/gomodule"
	"github.com/go-gremlins/gremlins/internal/mutator"
	"github.com/go-gremlins/gremlins/internal/report"
	"github.com/go-gremlins/gremlins/internal/schemata"
)

// TestQueuePopReturnsAWaitingMutantWhileTheWalkGoesOn comes first in the
// package's tests: a pop that hangs would hang every later test that runs
// the engine, and this one bounds its wait.
func TestQueuePopReturnsAWaitingMutantWhileTheWalkGoesOn(t *testing.T) {
	q := &mutantQueue{cond: sync.NewCond(&sync.Mutex{})}
	q.push(schemaTestMutant(t))
	got := make(chan bool, 1)
	go func() {
		_, more := q.pop()
		got <- more
	}()
	// Bounded, so that a pop that waits for the walk to end fails here
	// instead of hanging the test.
	select {
	case more := <-got:
		if !more {
			t.Error("pop reported the queue closed")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pop waited for the walk to end with a mutant ready")
	}
	q.close()
}

// schemaFakeEnv tells the test binary, run as a fake schema binary, what to
// do: see TestSchemaFakeBinary.
const schemaFakeEnv = "GREMLINS_SCHEMA_FAKE"

// TestSchemaFakeBinary is the fake schema test binary the tests below run,
// doing what schemaFakeEnv says: pass or fail, reaching mutant 7's site or not,
// print go test's timeout marker, or kill itself.
func TestSchemaFakeBinary(_ *testing.T) {
	mode := os.Getenv(schemaFakeEnv)
	if mode == "" {
		return
	}
	// Only the mutant the executors below run, id 7, is reached, and only
	// with the build's overlay when the test asks for it.
	overlayOK := os.Getenv("GREMLINS_FAKE_OVERLAY") == "" || strings.HasSuffix(lastOverlay(os.Getenv("GOFLAGS")), "overlay.json")
	wd, _ := os.Getwd()
	inB := !strings.Contains(mode, "-in-b") || filepath.Base(wd) == "b"
	mode = strings.Replace(mode, "-in-b", "", 1)
	if strings.HasSuffix(mode, "-reach") && os.Getenv("GREMLINS_MUTANT") == "7" && overlayOK && inB {
		_ = os.WriteFile(os.Getenv("GREMLINS_REACHED"), nil, 0o600) //nolint:gosec // G703: the reach file the test named
	}
	switch strings.TrimSuffix(mode, "-reach") {
	case "pass":
		os.Exit(0)
	case "fail":
		_, _ = fmt.Fprintln(os.Stdout, "--- FAIL: TestX (0.00s)")
		os.Exit(1)
	case "timeout":
		_, _ = fmt.Fprintln(os.Stdout, "panic: test timed out after 1s")
		os.Exit(2)
	case "badid":
		// What the schema's init prints for a GREMLINS_MUTANT it refuses.
		_, _ = fmt.Fprintln(os.Stderr, "panic: "+schemata.BadMutantPanic+`"x" is not a mutant ID`)
		os.Exit(2)
	case "orphan":
		// Leaves a child holding the output open, and passes.
		child := exec.Command(os.Args[0], "-test.run=^TestSchemaFakeBinary$") //nolint:gosec // the test binary itself
		child.Env = append(os.Environ(), schemaFakeEnv+"=sleep")
		child.Stdout = os.Stdout
		_ = child.Start()
		os.Exit(0)
	case "sleep":
		time.Sleep(time.Minute)
		os.Exit(0)
	case "signal":
		p, _ := os.FindProcess(os.Getpid())
		_ = p.Kill()
		time.Sleep(time.Minute)
	}
	os.Exit(3)
}

// lastOverlay is the overlay the go command uses from flags: the last one, so
// that an overlay inherited from the environment doesn't count.
func lastOverlay(flags string) string {
	var path string
	for f := range strings.FieldsSeq(flags) {
		if v, ok := strings.CutPrefix(f, "-overlay="); ok {
			path = v
		}
	}

	return path
}

// fakeSchemaBinary runs the test binary as the schema binary, recording the
// command line it was asked for and where.
type fakeSchemaBinary struct {
	mu   sync.Mutex
	args [][]string
}

func (f *fakeSchemaBinary) execContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	f.mu.Lock()
	f.args = append(f.args, append([]string{name}, args...))
	f.mu.Unlock()

	return exec.CommandContext(ctx, os.Args[0], "-test.run=^TestSchemaFakeBinary$") //nolint:gosec // the test binary itself
}

// setFake makes every fake binary run behave as mode.
func setFake(t *testing.T, mode string) {
	t.Helper()
	t.Setenv(schemaFakeEnv, mode)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
}

// schemaTestMutant is a RUNNABLE mutant at the > of a one-line package.
func schemaTestMutant(t *testing.T) *TokenMutator {
	t.Helper()
	set := token.NewFileSet()
	f, err := parser.ParseFile(set, "a.go", "package a\n\nfunc F(a, b int) bool { return a > b }\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	var be *ast.BinaryExpr
	ast.Inspect(f, func(n ast.Node) bool {
		if b, ok := n.(*ast.BinaryExpr); ok {
			be = b
		}

		return be == nil
	})
	n, _ := NewTokenNode(be)
	m := NewTokenMutant("example.com/a", set, f, n)
	m.SetType(mutator.ConditionalsBoundary)
	m.SetStatus(mutator.Runnable)

	return m
}

// newTestSchemaExecutor is a schema executor for a mutant of example.com/a,
// whose binaries the fake runs.
func newTestSchemaExecutor(t *testing.T, fake *fakeSchemaBinary) (*schemaExecutor, chan mutator.Mutator) {
	t.Helper()
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "a"), 0o700); err != nil {
		t.Fatal(err)
	}
	outCh := make(chan mutator.Mutator, 1)
	wg := &sync.WaitGroup{}
	wg.Add(1)
	legacy := &mutantExecutor{
		runCtx:            t.Context(),
		mutant:            schemaTestMutant(t),
		outCh:             outCh,
		wg:                wg,
		wdDealer:          workdir.NewCachedDealer(t.TempDir()),
		execContext:       fake.execContext,
		module:            gomodule.GoModule{Name: "example.com", Root: root},
		testExecutionTime: 3 * time.Second,
		progress:          noProgress{},
	}
	build := &schemata.Build{
		Dir: root, Src: t.TempDir(), Rewritten: []string{"a/a.go"},
		Binaries: map[string]string{"example.com/a": "a.test"}, NoTests: map[string]bool{"example.com/empty": true},
	}

	return &schemaExecutor{legacy: legacy, build: build, overlays: &overlayCache{}, root: root, id: 7}, outCh
}

func TestSchemaRunVerdicts(t *testing.T) {
	testCases := map[string]struct {
		mode      string
		want      mutator.Status
		reason    mutator.Reason
		noVerdict bool
	}{
		"a pass that reached the site lived":              {mode: "pass-reach", want: mutator.Lived},
		"a pass that never reached the site":              {mode: "pass", want: mutator.NotCovered},
		"a failure that reached the site killed":          {mode: "fail-reach", want: mutator.Killed},
		"a failure without reach is a broken test":        {mode: "fail", want: mutator.Errored, reason: mutator.ReasonNoFailingTest},
		"the binary's own timeout is RUN TIMED OUT":       {mode: "timeout-reach", want: mutator.RunTimedOut, reason: mutator.ReasonTimeout},
		"an exit code no test gives is still a kill":      {mode: "other-reach", want: mutator.Killed},
		"a binary ended by a signal reached no verdict":   {mode: "signal", want: mutator.Errored, noVerdict: true, reason: mutator.ReasonSignal},
		"a pass whose child holds the output still lived": {mode: "orphan-reach", want: mutator.Lived},
		"a refused mutant ID is no kill":                  {mode: "badid-reach", want: mutator.Errored, noVerdict: true, reason: mutator.ReasonStartFailed},
		"a refused mutant ID without reach is no kill":    {mode: "badid", want: mutator.Errored, noVerdict: true, reason: mutator.ReasonStartFailed},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			if tc.mode == "signal" && runtime.GOOS == "windows" {
				t.Skip("a killed process exits 1 on Windows")
			}
			setFake(t, tc.mode)
			fake := &fakeSchemaBinary{}
			s, _ := newTestSchemaExecutor(t, fake)
			reach := filepath.Join(t.TempDir(), "reached")
			got := s.runOne(reach, "", nil, binaryRun{pkg: "example.com/a", bin: "a.test", dir: t.TempDir()})
			if got.status != tc.want || got.noVerdict != tc.noVerdict || got.outcome.Reason != tc.reason {
				t.Errorf("got %s (no verdict %v, reason %q), want %s (no verdict %v, reason %q)",
					got.status, got.noVerdict, got.outcome.Reason, tc.want, tc.noVerdict, tc.reason)
			}
		})
	}
}

func TestSchemaRunOfABinaryThatCannotStartHasNoVerdict(t *testing.T) {
	setFake(t, "pass-reach")
	s, _ := newTestSchemaExecutor(t, &fakeSchemaBinary{})
	missing := filepath.Join(t.TempDir(), "missing")
	got := s.runOne(filepath.Join(t.TempDir(), "reached"), "", nil, binaryRun{pkg: "example.com/a", bin: "a.test", dir: missing})
	if got.status != mutator.Errored || !got.noVerdict {
		t.Errorf("got %s (no verdict %v), want ERRORED with no verdict", got.status, got.noVerdict)
	}
}

func TestPackageTimeout(t *testing.T) {
	m := &mutantExecutor{testExecutionTime: time.Minute, pkgTimeouts: map[string]time.Duration{"a": time.Second, "none": 0}}
	for pkg, want := range map[string]time.Duration{"a": time.Second, "none": time.Minute, "unknown": time.Minute} {
		if got := m.packageTimeout(pkg); got != want {
			t.Errorf("%s: got %s, want %s", pkg, got, want)
		}
	}
}

func TestSchemaRunClearsAnEarlierReach(t *testing.T) {
	setFake(t, "pass")
	s, _ := newTestSchemaExecutor(t, &fakeSchemaBinary{})
	reach := filepath.Join(t.TempDir(), "reached")
	if err := os.WriteFile(reach, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := s.runOne(reach, "", nil, binaryRun{pkg: "example.com/a", bin: "a.test", dir: t.TempDir()})
	if got.status != mutator.NotCovered {
		t.Errorf("got %s, want NOT COVERED: the earlier run's reach counted", got.status)
	}

	setFake(t, "pass-reach")
	if got := s.runOne(reach, "", nil, binaryRun{pkg: "example.com/a", bin: "a.test", dir: t.TempDir()}); got.status != mutator.Lived {
		t.Fatalf("got %s, want LIVED", got.status)
	}
	if _, err := os.Stat(reach); err == nil {
		t.Error("the reach file outlived its run")
	}
}

func TestSchemaRunThatCannotClearTheReachFileHasNoVerdict(t *testing.T) {
	setFake(t, "pass-reach")
	s, _ := newTestSchemaExecutor(t, &fakeSchemaBinary{})
	// A directory with a file in it cannot be removed.
	reach := t.TempDir()
	if err := os.WriteFile(filepath.Join(reach, "x"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := s.runOne(reach, "", nil, binaryRun{pkg: "example.com/a", bin: "a.test", dir: t.TempDir()})
	if got.status != mutator.Errored || !got.noVerdict {
		t.Errorf("got %s (no verdict %v), want ERRORED with no verdict", got.status, got.noVerdict)
	}
}

func TestSchemaRunOfAnInterruptedRunIsSkipped(t *testing.T) {
	setFake(t, "fail-reach")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s, _ := newTestSchemaExecutor(t, &fakeSchemaBinary{})
	s.legacy.runCtx = ctx
	got := s.runOne(filepath.Join(t.TempDir(), "reached"), "", nil, binaryRun{pkg: "example.com/a", bin: "a.test", dir: t.TempDir()})
	if got.status != mutator.Skipped {
		t.Errorf("got %s, want SKIPPED", got.status)
	}
}

func TestSchemaRunPassesTheMutantTheOverlayAndTheBounds(t *testing.T) {
	setFake(t, "pass")
	t.Setenv("GOFLAGS", "-mod=mod")
	t.Setenv("GREMLINS_MUTANT", "99")
	fake := &fakeSchemaBinary{}
	s, _ := newTestSchemaExecutor(t, fake)
	s.legacy.pkgTimeouts = map[string]time.Duration{"example.com/a": 2 * time.Second}
	s.legacy.testCPU = 2
	dir := t.TempDir()
	s.runOne(filepath.Join(t.TempDir(), "reached"), "/ov.json", []string{"TestA", "TestB"}, binaryRun{pkg: "example.com/a", bin: "a.test", dir: dir})

	wantArgs := []string{"a.test", "-test.count=1", "-test.timeout", "2s", "-test.failfast", "-test.paniconexit0",
		"-test.run", "^(TestA|TestB)$", "-test.cpu", "2"}
	if !slices.Equal(fake.args[0], wantArgs) {
		t.Errorf("args %q, want %q", fake.args[0], wantArgs)
	}
	if got := binaryEnv("/w", dir, "/ov.json"); !slices.Contains(got, "GOFLAGS=-mod=mod -overlay=/ov.json") ||
		!slices.Contains(got, "GOTMPDIR=/w") || !slices.Contains(got, "PWD="+dir) || slices.Contains(got, "GREMLINS_MUTANT=99") {
		t.Errorf("binaryEnv kept the inherited mutant or lacks the overlay, GOTMPDIR or PWD: %q", got)
	}
}

func TestBinaryEnvStripsTheInheritedMutant(t *testing.T) {
	t.Setenv("GREMLINS_MUTANT", "3")
	t.Setenv("GREMLINS_REACHED", "/r")
	t.Setenv("GOFLAGS", "")
	env := binaryEnv("/w", "/d", "/o.json")
	// Only the two variables a schema binary reads: whoever runs the tests may
	// set others, such as GREMLINS_CACHE_DIR.
	for _, kv := range env {
		if strings.HasPrefix(kv, "GREMLINS_MUTANT=") || strings.HasPrefix(kv, "GREMLINS_REACHED=") {
			t.Errorf("binaryEnv kept %s", kv)
		}
	}
	if !slices.Contains(env, "GOFLAGS=-overlay=/o.json") {
		t.Errorf("binaryEnv has no overlay GOFLAGS: %q", env)
	}
}

func TestCombineRuns(t *testing.T) {
	// Each run's outcome names its status, so the test can tell whose it got.
	r := func(s mutator.Status) runResult {
		return runResult{status: s, outcome: mutator.Outcome{Reason: mutator.Reason(s.String())}}
	}
	noVerdict := r(mutator.Errored)
	noVerdict.noVerdict = true
	testCases := map[string]struct {
		runs []runResult
		want mutator.Status
	}{
		"no runs":                                     {want: mutator.NotCovered},
		"no run reached the site":                     {runs: []runResult{r(mutator.NotCovered), r(mutator.NotCovered)}, want: mutator.NotCovered},
		"one run reached the site":                    {runs: []runResult{r(mutator.NotCovered), r(mutator.Lived)}, want: mutator.Lived},
		"a failure without reach beats a pass":        {runs: []runResult{r(mutator.Lived), r(mutator.Errored)}, want: mutator.Errored},
		"no verdict beats a failure without reach":    {runs: []runResult{r(mutator.Errored), noVerdict, r(mutator.Lived)}, want: mutator.Errored},
		"the backstop beats no verdict":               {runs: []runResult{noVerdict, r(mutator.TimedOut)}, want: mutator.TimedOut},
		"the binary's own timeout beats the backstop": {runs: []runResult{r(mutator.TimedOut), r(mutator.RunTimedOut)}, want: mutator.RunTimedOut},
		"a kill beats it all":                         {runs: []runResult{r(mutator.RunTimedOut), noVerdict, r(mutator.Killed), r(mutator.Errored)}, want: mutator.Killed},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			got, outcome := combineRuns(tc.runs)
			if got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
			// The outcome is the chosen run's own.
			if want := mutator.Reason(got.String()); len(tc.runs) > 0 && outcome.Reason != want {
				t.Errorf("got the outcome %q, want the %s run's", outcome.Reason, got)
			}
		})
	}
}

// deadlineProgress records the deadlines of the test runs it is told of.
type deadlineProgress struct {
	noProgress
	deadlines []time.Duration
}

func (p *deadlineProgress) TestStarted(_ mutator.Mutator, deadline time.Duration) {
	p.deadlines = append(p.deadlines, deadline)
}

func TestSchemaExecutorJudgesThePlacedMutant(t *testing.T) {
	setFake(t, "fail-reach")
	t.Setenv("GREMLINS_FAKE_OVERLAY", "1")
	fake := &fakeSchemaBinary{}
	s, outCh := newTestSchemaExecutor(t, fake)
	progress := &deadlineProgress{}
	s.legacy.progress = progress
	// A selected package without tests has no run.
	s.legacy.dependents = dependentsFunc(func(string) []string { return []string{"example.com/empty"} })
	s.legacy.confirmKills = 1
	s.Start(workerpool.NewWorker(1, "w"))

	if got := <-outCh; got.Status() != mutator.Killed {
		t.Errorf("got %s, want KILLED", got.Status())
	}
	// The run and the one --confirm-kills adds, both of the one binary.
	if len(fake.args) != 2 || fake.args[0][0] != "a.test" || fake.args[1][0] != "a.test" {
		t.Errorf("runs %q, want a.test twice", fake.args)
	}
	// Each run may take its package's timeout and the backstop's grace.
	want := 3*time.Second + schemaBackstopGrace
	if !slices.Equal(progress.deadlines, []time.Duration{want, want}) {
		t.Errorf("deadlines %v, want %s twice", progress.deadlines, want)
	}
	if want := filepath.Join(s.root, s.legacy.module.CallingDir); s.legacy.mutant.Workdir() != want {
		t.Errorf("workdir %s, want %s", s.legacy.mutant.Workdir(), want)
	}
}

// twoPackageExecutor is a schema executor whose mutant selects example.com/a
// and example.com/b, each with a binary.
func twoPackageExecutor(t *testing.T, fake *fakeSchemaBinary) (*schemaExecutor, chan mutator.Mutator) {
	t.Helper()
	s, outCh := newTestSchemaExecutor(t, fake)
	s.build.Binaries["example.com/b"] = "b.test"
	s.legacy.dependents = dependentsFunc(func(string) []string { return []string{"example.com/b"} })
	if err := os.Mkdir(filepath.Join(s.root, "b"), 0o700); err != nil {
		t.Fatal(err)
	}

	return s, outCh
}

func TestSchemaExecutorStopsAtTheFirstKill(t *testing.T) {
	setFake(t, "fail-reach")
	fake := &fakeSchemaBinary{}
	s, outCh := twoPackageExecutor(t, fake)
	progress := &deadlineProgress{}
	s.legacy.progress = progress
	s.Start(workerpool.NewWorker(1, "w"))

	if got := <-outCh; got.Status() != mutator.Killed || len(fake.args) != 1 {
		t.Errorf("got %s after %d runs, want KILLED after a.test alone", got.Status(), len(fake.args))
	}
	// Room for both packages' runs, though the kill ended it after one.
	if want := 2 * (3*time.Second + schemaBackstopGrace); !slices.Equal(progress.deadlines, []time.Duration{want}) {
		t.Errorf("deadlines %v, want %s", progress.deadlines, want)
	}
}

func TestSchemaExecutorLivesWhenAnyPackageReachesTheSite(t *testing.T) {
	setFake(t, "pass-in-b-reach")
	fake := &fakeSchemaBinary{}
	s, outCh := twoPackageExecutor(t, fake)
	s.Start(workerpool.NewWorker(1, "w"))

	if got := <-outCh; got.Status() != mutator.Lived || len(fake.args) != 2 {
		t.Errorf("got %s after %d runs, want LIVED after both", got.Status(), len(fake.args))
	}
}

func TestSchemaExecutorFallsBackToGoTest(t *testing.T) {
	setFake(t, "pass")
	fake := &fakeSchemaBinary{}
	s, outCh := newTestSchemaExecutor(t, fake)
	// No binary was built for a package the mutant selects.
	s.legacy.dependents = dependentsFunc(func(string) []string { return []string{"example.com/b"} })
	s.Start(workerpool.NewWorker(1, "w"))

	<-outCh
	// go test's executor then applies the mutant, which this fake module
	// has no source for, so it runs nothing either.
	if len(fake.args) != 0 {
		t.Errorf("runs %q, want no schema binary", fake.args)
	}
}

func TestSchemaExecutorLeavesAMutantThatIsNotRunnable(t *testing.T) {
	fake := &fakeSchemaBinary{}
	s, outCh := newTestSchemaExecutor(t, fake)
	s.legacy.mutant.SetStatus(mutator.NotCovered)
	s.Start(workerpool.NewWorker(1, "w"))

	if got := <-outCh; got.Status() != mutator.NotCovered || len(fake.args) != 0 {
		t.Errorf("got %s after %d runs, want NOT COVERED and none", got.Status(), len(fake.args))
	}
}

type dependentsFunc func(pkg string) []string

func (f dependentsFunc) Dependents(pkg string) []string { return f(pkg) }

func TestWriteOverlayFile(t *testing.T) {
	build := &schemata.Build{Dir: "/build", Src: "/src", Rewritten: []string{"a/a.go"}}
	c := &overlayCache{}
	dir := t.TempDir()
	path, err := c.get(build, "/root", dir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path) //nolint:gosec // the file the test just had written
	if err != nil {
		t.Fatal(err)
	}
	var got struct{ Replace map[string]string }
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join("/src", "a/a.go")
	want := map[string]string{filepath.Join("/root", "a/a.go"): src, filepath.Join("/build", "a/a.go"): src}
	if len(got.Replace) != len(want) || got.Replace[filepath.Join("/root", "a/a.go")] != src || got.Replace[filepath.Join("/build", "a/a.go")] != src {
		t.Errorf("overlay %v, want %v", got.Replace, want)
	}
	if again, _ := c.get(build, "/root", t.TempDir()); again != path {
		t.Errorf("second get wrote %s, want the first, %s", again, path)
	}

	spaced := filepath.Join(t.TempDir(), "a b")
	if err := os.Mkdir(spaced, 0o700); err != nil {
		t.Fatal(err)
	}
	c = &overlayCache{}
	if _, err := c.get(build, "/root", spaced); err == nil {
		t.Error("an overlay path with a space was accepted; GOFLAGS cannot hold it")
	}
	if _, err := c.get(build, "/root", dir); err == nil {
		t.Error("a failed overlay was tried again")
	}
}

type testMapStub map[string][]coverage.TestID

func (s testMapStub) Mapped(pkg string) bool {
	_, ok := s[pkg]

	return ok
}

func (s testMapStub) TestsFor(_ token.Position) []coverage.TestID { return s["example.com/a"] }

func TestSchemaTargets(t *testing.T) {
	mod := gomodule.GoModule{Name: "example.com", Root: "/m"}
	d := &MutantExecutorDealer{
		mod:        mod,
		dependents: dependentsFunc(func(string) []string { return []string{"example.com/b"} }),
		testMap: testMapStub{"example.com/a": {
			{Pkg: "example.com/a", Name: "TestA"}, {Pkg: "example.com/b", Name: "TestB"}, {Pkg: "example.com/a", Name: "TestA"},
		}},
	}
	got := d.schemaTargets(mod, []mutator.Mutator{schemaTestMutant(t), schemaTestMutant(t)})

	if pkgs := got.testPkgs("example.com/a"); !slices.Equal(pkgs, []string{"example.com/a", "example.com/b"}) {
		t.Errorf("testPkgs %q", pkgs)
	}
	// -run applies to every package, so each gets every name.
	if tests := got.tests["example.com/b"]; !slices.Equal(tests, []string{"TestA", "TestB"}) {
		t.Errorf("tests of b %q", tests)
	}
	if pkg := got.dirs[filepath.Join("/m", "b")]; pkg != "example.com/b" {
		t.Errorf("dir of b names %q", pkg)
	}

	d.testMap = nil
	if got := d.schemaTargets(mod, []mutator.Mutator{schemaTestMutant(t)}); got.tests["example.com/a"] != nil {
		t.Errorf("whole suite gave tests %q, want nil", got.tests["example.com/a"])
	}
}

func TestSchemaNullRun(t *testing.T) {
	build := &schemata.Build{Dir: "/b", Src: "/s"}
	dir := t.TempDir()
	targets := schemaTargets{dirs: map[string]string{dir: "example.com/a"}, tests: map[string][]string{"example.com/a": {"TestA"}}}
	newDealer := func(fake *fakeSchemaBinary) *MutantExecutorDealer {
		return &MutantExecutorDealer{
			wdDealer: workdir.NewCachedDealer(t.TempDir()), execContext: fake.execContext, testExecutionTime: 3 * time.Second,
			pkgTimeouts: map[string]time.Duration{"example.com/a": 2 * time.Second},
		}
	}

	t.Run("a pass is no error", func(t *testing.T) {
		setFake(t, "pass")
		fake := &fakeSchemaBinary{}
		run := newDealer(fake).schemaNullRun(t.Context(), "/r", t.TempDir(), &overlayCache{}, targets)
		if err := run(build, "a.test", dir); err != nil {
			t.Fatal(err)
		}
		want := []string{"a.test", "-test.count=1", "-test.timeout", "2s", "-test.failfast", "-test.paniconexit0", "-test.run", "^(TestA)$"}
		if !slices.Equal(fake.args[0], want) {
			t.Errorf("args %q, want %q", fake.args[0], want)
		}
	})
	t.Run("a package whose mutants run its whole suite", func(t *testing.T) {
		setFake(t, "pass")
		fake := &fakeSchemaBinary{}
		whole := schemaTargets{dirs: map[string]string{dir: "example.com/a"}, tests: map[string][]string{}}
		if err := newDealer(fake).schemaNullRun(t.Context(), "/r", t.TempDir(), &overlayCache{}, whole)(build, "a.test", dir); err != nil {
			t.Fatal(err)
		}
		if slices.Contains(fake.args[0], "-test.run") {
			t.Errorf("args %q select tests", fake.args[0])
		}
	})
	t.Run("a pass whose child holds the output is no error", func(t *testing.T) {
		setFake(t, "orphan")
		if err := newDealer(&fakeSchemaBinary{}).schemaNullRun(t.Context(), "/r", t.TempDir(), &overlayCache{}, targets)(build, "a.test", dir); err != nil {
			t.Error(err)
		}
	})
	t.Run("a failure says what failed", func(t *testing.T) {
		setFake(t, "fail")
		run := newDealer(&fakeSchemaBinary{}).schemaNullRun(t.Context(), "/r", t.TempDir(), &overlayCache{}, targets)
		err := run(build, "a.test", dir)
		if err == nil || !strings.Contains(err.Error(), "--- FAIL: TestX") || errors.Is(err, schemata.ErrNoNullRun) {
			t.Errorf("got %v, want the failing test, not ErrNoNullRun", err)
		}
	})
	t.Run("a slow binary is no null run", func(t *testing.T) {
		setFake(t, "timeout")
		err := newDealer(&fakeSchemaBinary{}).schemaNullRun(t.Context(), "/r", t.TempDir(), &overlayCache{}, targets)(build, "a.test", dir)
		if !errors.Is(err, schemata.ErrNoNullRun) {
			t.Errorf("got %v, want ErrNoNullRun: its tests are slow, not red", err)
		}
	})
	t.Run("no overlay is no null run", func(t *testing.T) {
		setFake(t, "pass")
		fake := &fakeSchemaBinary{}
		bad := filepath.Join(t.TempDir(), "a b")
		if err := os.Mkdir(bad, 0o700); err != nil {
			t.Fatal(err)
		}
		err := newDealer(fake).schemaNullRun(t.Context(), "/r", bad, &overlayCache{}, targets)(build, "a.test", dir)
		if !errors.Is(err, schemata.ErrNoNullRun) || len(fake.args) != 0 {
			t.Errorf("got %v after %d runs, want ErrNoNullRun and none", err, len(fake.args))
		}
	})
}

func TestSchemaExecutorsRouteEachMutant(t *testing.T) {
	placed, red, netted, redElsewhere := schemaTestMutant(t), schemaTestMutant(t), schemaTestMutant(t), schemaTestMutant(t)
	notCovered := schemaTestMutant(t)
	notCovered.SetStatus(mutator.NotCovered)
	var gotRunnable []mutator.Mutator
	prepare := func(_ context.Context, mod gomodule.GoModule, workDir, _ string, runnable []mutator.Mutator,
		_ func(string) []string, _, _ time.Duration, _ schemata.NullRunFunc,
	) (schemata.Plan, error) {
		if !filepath.IsAbs(mod.Root) || !filepath.IsAbs(workDir) {
			t.Errorf("root %s and work dir %s must be absolute", mod.Root, workDir)
		}
		gotRunnable = runnable

		return schemata.Plan{
			Placed: []schemata.Placed{{Mutator: placed, ID: 1}},
			Netted: []schemata.NetEntry{
				{Mutator: red, Red: "example.com/a"}, {Mutator: netted, Reason: "r"},
				// Another mutant of the package selects the red one.
				{Mutator: redElsewhere, Red: "example.com/b"},
			},
		}, nil
	}
	d := &MutantExecutorDealer{
		mod: gomodule.GoModule{Name: "example.com", Root: "."}, wdDealer: workdir.NewCachedDealer(t.TempDir()),
		prepare: prepare, schemata: true,
	}
	newExecutor := d.schemaExecutors(t.Context(), []mutator.Mutator{placed, notCovered, red, netted, redElsewhere})

	if len(gotRunnable) != 4 || slices.Contains(gotRunnable, mutator.Mutator(notCovered)) {
		t.Errorf("Prepare got %d mutants, want the 4 runnable ones", len(gotRunnable))
	}
	wg := &sync.WaitGroup{}
	if _, ok := newExecutor(placed, nil, wg).(*schemaExecutor); !ok {
		t.Error("the placed mutant does not run against the build")
	}
	if _, ok := newExecutor(red, nil, wg).(erroredExecutor); !ok {
		t.Error("a mutant whose tests fail without it is not ERRORED")
	}
	for _, m := range []mutator.Mutator{netted, notCovered, redElsewhere} {
		if _, ok := newExecutor(m, nil, wg).(*mutantExecutor); !ok {
			t.Errorf("a %s mutant does not go through go test", m.Status())
		}
	}

	out := make(chan mutator.Mutator, 1)
	wg.Add(1)
	newExecutor(red, out, wg).Start(nil)
	if got := <-out; got.Status() != mutator.Errored {
		t.Errorf("red mutant got %s, want ERRORED", got.Status())
	}
}

func TestSchemaExecutorsPrepareNothingWhenNothingIsBuilt(t *testing.T) {
	testCases := map[string]func(d *MutantExecutorDealer){
		"dry run":          func(d *MutantExecutorDealer) { d.dryRun = true },
		"integration mode": func(d *MutantExecutorDealer) { d.integrationMode = true },
		"Prepare ends":     func(*MutantExecutorDealer) {},
	}
	for name, set := range testCases {
		t.Run(name, func(t *testing.T) {
			calls := 0
			d := &MutantExecutorDealer{
				mod: gomodule.GoModule{Name: "example.com", Root: "."}, wdDealer: workdir.NewCachedDealer(t.TempDir()),
				prepare: func(context.Context, gomodule.GoModule, string, string, []mutator.Mutator, func(string) []string,
					time.Duration, time.Duration, schemata.NullRunFunc,
				) (schemata.Plan, error) {
					calls++

					return schemata.Plan{}, context.Canceled
				},
			}
			set(d)
			m := schemaTestMutant(t)
			newExecutor := d.schemaExecutors(t.Context(), []mutator.Mutator{m})
			if _, ok := newExecutor(m, nil, &sync.WaitGroup{}).(*mutantExecutor); !ok {
				t.Error("the mutant does not go through go test")
			}
			if wantCalls := map[bool]int{true: 1, false: 0}[name == "Prepare ends"]; calls != wantCalls {
				t.Errorf("Prepare called %d times, want %d", calls, wantCalls)
			}
		})
	}
}

func TestSchemaExecutorsWithoutAWorkDirectoryGoThroughGoTest(t *testing.T) {
	d := &MutantExecutorDealer{
		mod: gomodule.GoModule{Name: "example.com", Root: "."}, wdDealer: workdir.NewCachedDealer(filepath.Join(t.TempDir(), "missing")),
		prepare: func(context.Context, gomodule.GoModule, string, string, []mutator.Mutator, func(string) []string,
			time.Duration, time.Duration, schemata.NullRunFunc,
		) (schemata.Plan, error) {
			t.Error("Prepare called without a build directory")

			return schemata.Plan{}, nil
		},
	}
	m := schemaTestMutant(t)
	if _, ok := d.schemaExecutors(t.Context(), []mutator.Mutator{m})(m, nil, &sync.WaitGroup{}).(*mutantExecutor); !ok {
		t.Error("the mutant does not go through go test")
	}
}

// schemaDealerStub records the mutants it was asked to build for. Its schema
// executors judge every mutant LIVED, its go test ones KILLED.
type schemaDealerStub struct {
	built []mutator.Mutator
	on    bool
}

func (d *schemaDealerStub) NewExecutor(mut mutator.Mutator, outCh chan<- mutator.Mutator, wg *sync.WaitGroup) workerpool.Executor {
	return statusExecutor{mut: mut, outCh: outCh, wg: wg, status: mutator.Killed}
}

func (d *schemaDealerStub) schemataOn() bool { return d.on }

func (d *schemaDealerStub) schemaExecutors(_ context.Context, all []mutator.Mutator) newExecutorFunc {
	d.built = all

	return func(mut mutator.Mutator, outCh chan<- mutator.Mutator, wg *sync.WaitGroup) workerpool.Executor {
		return statusExecutor{mut: mut, outCh: outCh, wg: wg, status: mutator.Lived}
	}
}

type statusExecutor struct {
	mut    mutator.Mutator
	outCh  chan<- mutator.Mutator
	wg     *sync.WaitGroup
	status mutator.Status
}

func (e statusExecutor) Start(_ *workerpool.Worker) {
	e.mut.SetStatus(e.status)
	e.outCh <- e.mut
	e.wg.Done()
}

func TestExecuteTestsBuildsEveryMutantFirstUnderSchemata(t *testing.T) {
	testCases := map[string]struct {
		want  mutator.Status
		built int
		on    bool
	}{
		"schemata judges every mutant with its executors": {on: true, want: mutator.Lived, built: 2},
		"without it, nothing is built":                    {on: false, want: mutator.Killed},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			d := &schemaDealerStub{on: tc.on}
			stream := make(chan mutator.Mutator, 2)
			stream <- schemaTestMutant(t)
			stream <- schemaTestMutant(t)
			close(stream)
			mu := Engine{mutantStream: stream, jDealer: d, progress: noProgress{}, logger: report.NewLogger()}
			res := mu.executeTests(t.Context())

			if len(d.built) != tc.built || len(res.Mutants) != 2 {
				t.Fatalf("built %d, judged %d; want %d and 2", len(d.built), len(res.Mutants), tc.built)
			}
			for _, m := range res.Mutants {
				if m.Status() != tc.want {
					t.Errorf("got %s, want %s", m.Status(), tc.want)
				}
			}
		})
	}
}

func TestExecuteTestsUnderSchemataStopsWaitingWhenTheRunEnds(t *testing.T) {
	d := &schemaDealerStub{on: true}
	// The walk never ends.
	mu := Engine{mutantStream: make(chan mutator.Mutator), jDealer: d, progress: noProgress{}, logger: report.NewLogger()}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if res := mu.executeTests(ctx); len(res.Mutants) != 0 || d.built != nil {
		t.Errorf("judged %d and built %d mutants of an interrupted run", len(res.Mutants), len(d.built))
	}
}
