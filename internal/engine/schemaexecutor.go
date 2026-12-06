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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-gremlins/gremlins/internal/engine/workdir"
	"github.com/go-gremlins/gremlins/internal/engine/workerpool"
	"github.com/go-gremlins/gremlins/internal/log"
	"github.com/go-gremlins/gremlins/internal/mutator"
	"github.com/go-gremlins/gremlins/internal/procgroup"
	"github.com/go-gremlins/gremlins/internal/schemata"
)

// schemaBackstopGrace is how far past -test.timeout the per-run context
// deadline sits. The binary is prebuilt, so nothing but the run itself needs
// bounding; the grace only lets the binary's own watchdog fire first and print
// its marker, which is the better evidence.
const schemaBackstopGrace = 5 * time.Second

// NewSchemaExecutor returns a workerpool.Executor that judges mut, whose ID in
// the schema build b is id, by running b's prebuilt test binaries with that
// mutant switched on, instead of mutating the source and running go test.
//
// The executor never modifies the module: the binaries run in its own package
// directories, as go test does without schemata, so that tests reading source
// files, testdata or files beside the module see what they always see. A
// selected package with no binary in b, or a run in integration mode, is not
// guessed at: the mutant is handed whole to the executor NewExecutor returns,
// and judged exactly as without schemata.
func (m MutantExecutorDealer) NewSchemaExecutor(mut mutator.Mutator, id int, b *schemata.Build,
	outCh chan<- mutator.Mutator, wg *sync.WaitGroup,
) workerpool.Executor {
	legacy, _ := m.NewExecutor(mut, outCh, wg).(*mutantExecutor)
	overlays := m.overlays
	if overlays == nil {
		// A dealer not made by NewExecutorDealer: correct, but the overlay
		// is written per mutant.
		overlays = newOverlayCache()
	}
	counts := m.schemaCounts
	if counts == nil {
		// Likewise: correct, but the counts reach no summary.
		counts = &schemaCounts{}
	}

	return &schemaExecutor{legacy: legacy, id: id, build: b, overlays: overlays, counts: counts}
}

// schemaExecutor runs one mutant against the schema test binaries. It holds
// the legacy executor both for its configuration and test selection, and as
// the fallback for a mutant it cannot run.
type schemaExecutor struct {
	legacy   *mutantExecutor
	build    *schemata.Build
	overlays *overlayCache
	counts   *schemaCounts
	id       int
}

// Start is the workerpool.Executor entry point.
func (s *schemaExecutor) Start(w *workerpool.Worker) {
	m := s.legacy
	switch {
	case s.build == nil:
		s.fallBack(w, "no schema build")

		return
	case m.integrationMode:
		// Integration mode runs every package of the module; the binaries
		// cover only the packages that were built.
		s.fallBack(w, "integration mode runs every package of the module")

		return
	}
	workerName := fmt.Sprintf("%s-%d", w.Name, w.ID)
	// The binaries run in the module itself. Absolute, like every path a
	// binary run is given: it runs in a package directory, and the overlay's
	// keys must name the files the go command sees.
	rootDir, err := filepath.Abs(m.module.Root)
	m.mutant.SetWorkdir(filepath.Join(rootDir, m.module.CallingDir))

	if m.mutant.Status() == mutator.NotCovered || m.mutant.Status() == mutator.Skipped || m.dryRun {
		defer m.wg.Done()
		m.outCh <- m.mutant

		return
	}
	if err != nil {
		s.fallBack(w, err.Error())

		return
	}

	sel := m.selectTests(m.mutant.Pkg())
	runs, err := s.plan(rootDir, sel)
	if err == nil {
		var overlay string
		overlay, err = s.overlays.get(s.build, rootDir, m.wdDealer.WorkDir())
		for i := range runs {
			runs[i].overlay = overlay
		}
	}
	if err != nil {
		s.fallBack(w, err.Error())

		return
	}

	// The reach file sits in the work directory, outside the module, where
	// no test walking its package's tree sees it; the worker's name keeps
	// two workers judging one mutant apart.
	// Absolute: the binary runs in its package's directory.
	reach, err := filepath.Abs(filepath.Join(m.wdDealer.WorkDir(), "schemata-reached-"+workerName+"-"+strconv.Itoa(s.id)))
	if err != nil {
		s.fallBack(w, err.Error())

		return
	}

	defer m.wg.Done()
	s.counts.judged.Add(1)
	m.mutant.SetStatus(s.judge(reach, sel.tests, runs))
	m.outCh <- m.mutant
}

// judge is the mutant's verdict over its package runs.
//
// With --stop-at-first-failure, the first run ends at the first test that
// fails once the mutant was reached, rather than letting every parallel test
// already started run to its end, which -test.failfast does not stop. That
// failure is only a lead: the verdict is the exit status of the failing test
// run again alone, to its end. A kill it repeats is KILLED, and stands for
// --recheck-kills' second run too, since the failure has then been seen twice.
// A failure that does not repeat alone is judged as without the flag: the
// whole selection, run to its end, with --recheck-kills as configured; and if
// that run does not fail either, the first failure repeated nowhere, so the
// mutant is ERRORED, as --recheck-kills books one.
func (s *schemaExecutor) judge(reach string, tests []string, runs []binaryRun) mutator.Status {
	m := s.legacy
	full := func() mutator.Status {
		status, _ := s.runAll(reach, tests, runs, false)
		if m.recheckKills {
			status = recheckKill(m.runCtx, m.mutant.Position(), status, func() mutator.Status {
				again, _ := s.runAll(reach, tests, runs, false)

				return again
			})
		}

		return status
	}
	if !m.stopAtFirstFailure {
		return full()
	}

	status, lead := s.runAll(reach, tests, runs, true)
	if lead == nil {
		if m.recheckKills {
			status = recheckKill(m.runCtx, m.mutant.Position(), status, func() mutator.Status {
				again, _ := s.runAll(reach, tests, runs, false)

				return again
			})
		}

		return status
	}
	alone, cancelled := s.runOne(reach, []string{lead.test}, lead.run, false)
	if cancelled || alone.status == mutator.Killed {
		return alone.status
	}
	status = full()
	if m.runCtx.Err() == nil && status != mutator.Killed && status != mutator.TimedOut && status != mutator.RunTimedOut {
		log.Errorf("mutant at %s: %s failed in a run stopped at its first failure, then %s alone and %s in the whole selection: the failure did not repeat, so a test failed at random\n",
			m.mutant.Position(), lead.test, alone.status, status)

		return mutator.Errored
	}

	return status
}

// stopLead is where a run stopped at its first failure failed: the
// top-level test that failed, and the package run it failed in.
type stopLead struct {
	test string
	run  binaryRun
}

// fallBack hands the mutant whole to the legacy executor, counting it for the
// run's summary and saying why.
func (s *schemaExecutor) fallBack(w *workerpool.Worker, reason string) {
	s.counts.fallbacks.Add(1)
	log.Errorf("mutant at %s runs through go test instead of the schema binaries: %s\n", s.legacy.mutant.Position(), reason)
	s.legacy.Start(w)
}

// binaryRun is one package's test binary and where it runs.
type binaryRun struct {
	pkg, bin, dir, overlay string
}

// plan resolves each selected package to its binary and its directory in the
// module, in selection order. A package with no test files has no run:
// legacy's go test reports it "? pkg [no test files]" and passes it, which is
// a pass without reach. Any other package it cannot resolve fails the whole
// plan: running the others alone could miss the test that kills the mutant.
func (s *schemaExecutor) plan(rootDir string, sel testRun) ([]binaryRun, error) {
	runs := make([]binaryRun, 0, len(sel.pkgs))
	for _, pkg := range sel.pkgs {
		if s.build.NoTests[pkg] {
			continue
		}
		bin, ok := s.build.Binaries[pkg]
		if !ok {
			return nil, fmt.Errorf("no schema test binary for %s", pkg)
		}
		dir, ok := s.legacy.module.PackageDir(rootDir, pkg)
		if !ok {
			return nil, fmt.Errorf("%s is not a package of module %s", pkg, s.legacy.module.Name)
		}
		runs = append(runs, binaryRun{pkg: pkg, bin: bin, dir: dir})
	}

	return runs, nil
}

// runAll runs every package in order, as legacy's one go test over the
// selected packages does, and combines their verdicts with combineRuns. Only a
// cancelled run ends it early, or, with stop, a package run stopped at its
// first failure, which it returns as the lead to confirm. reach is the file
// the mutant's site creates when it runs.
//
// A mutant booked ERRORED is a broken baseline, an environment fault or a
// flake, and the one-line verdict cannot tell them apart: each ERRORED run
// that went into the verdict logs its account of itself.
func (s *schemaExecutor) runAll(reach string, tests []string, runs []binaryRun, stop bool) (mutator.Status, *stopLead) {
	results := make([]runResult, 0, len(runs))
	for _, r := range runs {
		if s.legacy.runCtx.Err() != nil {
			return shutdownStatus(), nil
		}
		res, cancelled := s.runOne(reach, tests, r, stop)
		if cancelled {
			return res.status, nil
		}
		if res.stoppedAt != "" {
			return mutator.Killed, &stopLead{test: res.stoppedAt, run: r}
		}
		results = append(results, res)
	}

	status := combineRuns(results)
	if status == mutator.Errored {
		for _, r := range results {
			if r.status == mutator.Errored {
				log.Errorf("test run for %s booked ERRORED: %s", s.legacy.mutant.Position(), r.explanation)
			}
		}
	}

	return status, nil
}

// runResult is one package run's verdict. noVerdict marks an ERRORED run
// that reached no verdict at all -- the binary was signalled, never started,
// or the stale reach file could not be cleared -- as opposed to one whose
// tests failed without reaching the mutant's site. explanation is set only
// on an ERRORED run: runOutput.explain's account of it.
//
// stoppedAt is set only on a run stop ended at its first failure: the
// top-level test that failed. Such a run has no verdict of its own.
type runResult struct {
	status      mutator.Status
	explanation string
	stoppedAt   string
	noVerdict   bool
}

// combineRuns is the verdict of a mutant over its package runs, read the way
// the legacy executor reads one go test over the same packages: a test
// binary's own timeout first, then the backstop, then a binary that reached
// no verdict (legacy checks for a signalled binary before the exit status),
// then a kill. Past those, a failure without reach is ERRORED, as spec §4
// has it for one run; then the mutant LIVED if any run reached its site, and
// is NOT COVERED if none did, or if there were no runs.
func combineRuns(results []runResult) mutator.Status {
	best, bestRank := mutator.NotCovered, -1
	for _, r := range results {
		if rank := r.rank(); rank > bestRank {
			best, bestRank = r.status, rank
		}
	}

	return best
}

// rank orders run results for combineRuns, higher first. A LIVED run is one
// that reached the site and passed, a NOT COVERED one passed without reach,
// so their order is the "LIVED if any run reached" rule.
func (r runResult) rank() int {
	switch r.status {
	case mutator.RunTimedOut:
		return 6
	case mutator.TimedOut:
		return 5
	case mutator.Errored:
		if r.noVerdict {
			return 4
		}

		return 2
	case mutator.Killed:
		return 3
	case mutator.Lived:
		return 1
	case mutator.NotCovered, mutator.Runnable, mutator.Skipped, mutator.NotViable:
		return 0
	default:
		return 0
	}
}

// runOne runs one test binary with the mutant switched on and classifies the
// run. It also reports whether the run was cancelled, which ends the mutant
// whatever the status says. The reach file is removed both before the run and
// after it.
//
// With stop, the binary reports each test as it ends (-test.v=test2json), and
// the run is ended at the first test reported failed while the reach file
// exists. test2json's framing byte starts that report, and the testing
// package escapes the byte in a test's own log output, so a test cannot fake
// it by logging.
func (s *schemaExecutor) runOne(reach string, tests []string, r binaryRun, stop bool) (runResult, bool) {
	m := s.legacy
	pos := m.mutant.Position()
	// A reach file left by an earlier package's run, or an earlier run of
	// this worker, would credit this run with a reach it did not make.
	if err := os.Remove(reach); err != nil && !errors.Is(err, fs.ErrNotExist) {
		log.Errorf("test run for %s reached no verdict: cannot clear %s: %v\n", pos, reach, err)

		return runResult{status: mutator.Errored, noVerdict: true, explanation: r.pkg + " did not run: the reach file could not be cleared\n"}, false
	}

	ctx, cancel := context.WithTimeout(m.runCtx, m.testExecutionTime+schemaBackstopGrace)
	defer cancel()
	// runCtx is the one the binary runs under: ending it ends the binary.
	// ctx alone tells a deadline or a cancelled run from a stop.
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	args := s.binaryArgs(tests)
	out := newRunOutput()
	// Set from os/exec's copying goroutine, which can outlive Wait by
	// WaitDelay when a child of the binary holds the output open.
	var stopped atomic.Pointer[string]
	if stop {
		args = append(args, "-test.v=test2json")
		out.onFail = func(test string) {
			if stopped.Load() != nil {
				return
			}
			if _, err := os.Stat(reach); err != nil {
				return
			}
			stopped.Store(&test)
			stopRun()
		}
	}
	cmd := m.execContext(runCtx, r.bin, args...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(),
		"GREMLINS_MUTANT="+strconv.Itoa(s.id),
		"GREMLINS_REACHED="+reach,
		overlayGOFLAGS(r.overlay),
		goTmpDir(m.wdDealer),
		// As the null run's: see nullRun.
		"PWD="+r.dir,
	)
	cmd.Stdout = out
	cmd.Stderr = out
	cmd.WaitDelay = outputDrainGrace
	procgroup.Setup(cmd)

	used, err := run(runCtx, cmd, m.testMemoryLimit)

	exitCode := -1 // never started: classifyDirect's contract
	if cmd.ProcessState != nil {
		exitCode = cmd.ProcessState.ExitCode()
	}
	_, statErr := os.Stat(reach)
	reached := statErr == nil
	if err := os.Remove(reach); err != nil && !errors.Is(err, fs.ErrNotExist) {
		// The next run clears it before it starts; this run's verdict stands.
		log.Errorf("cannot remove the reach file %s: %v\n", reach, err)
	}
	cancelled := m.runCtx.Err() != nil
	deadlineHit := errors.Is(ctx.Err(), context.DeadlineExceeded)
	if used > 0 {
		return runResult{status: mutator.Errored, noVerdict: true, explanation: fmt.Sprintf(
			"%s ended by --test-memory-limit: it used %d MiB of %d MiB\n", r.pkg, used>>20, m.testMemoryLimit>>20)}, cancelled
	}
	if test := stopped.Load(); test != nil && ctx.Err() == nil {
		return runResult{stoppedAt: *test}, false
	}
	status := classifyDirect(err, exitCode, out.sawTestTimeout(), reached, deadlineHit, cancelled, pos)
	res := runResult{status: status, noVerdict: exitCode < 0}
	if status == mutator.Errored {
		res.explanation = out.explain(r.pkg, exitCode)
	}

	return res, cancelled
}

// The bounds on what a package run keeps to explain an ERRORED verdict.
const (
	erroredHeadLines   = 60
	erroredHeadBytes   = 8 << 10
	maxFailureLines    = 20
	maxFailureLineSize = 256
)

// runOutput is the writer a package run's stdout and stderr both go to. It
// watches for the markers outputScanner watches for, and keeps what an
// ERRORED verdict is explained with: the head of the output, and the lines
// that name a failing test or a panic wherever they fall in it. All of it is
// bounded however much the binary prints. os/exec writes Stdout and Stderr
// from one goroutine when they are the same writer, so it needs no lock of
// its own.
type runOutput struct {
	*outputScanner
	// onFail, when set, is called with the top-level test of each framed
	// "--- FAIL" report a -test.v=test2json run prints.
	onFail   func(test string)
	head     headWriter
	line     []byte // the first maxFailureLineSize bytes of the current line
	failures []string
	dropped  int // failure lines past maxFailureLines
	written  int
}

func newRunOutput() *runOutput {
	return &runOutput{outputScanner: newOutputScanner(), head: headWriter{limit: erroredHeadBytes}}
}

func (o *runOutput) Write(p []byte) (int, error) {
	_, _ = o.outputScanner.Write(p)
	_, _ = o.head.Write(p)
	o.written += len(p)
	for rest := p; len(rest) > 0; {
		end := bytes.IndexByte(rest, '\n')
		chunk := rest
		if end >= 0 {
			chunk = rest[:end]
		}
		if room := maxFailureLineSize - len(o.line); room > 0 {
			o.line = append(o.line, chunk[:min(room, len(chunk))]...)
		}
		if end < 0 {
			break
		}
		o.endLine()
		rest = rest[end+1:]
	}

	return len(p), nil
}

// endLine keeps the current line if it names a failing test or a panic, and
// starts the next.
func (o *runOutput) endLine() {
	raw := string(o.line)
	if o.onFail != nil {
		if test, ok := framedFailure(raw); ok {
			o.onFail(test)
		}
	}
	l := strings.TrimSpace(strings.TrimPrefix(raw, framing))
	o.line = o.line[:0]
	switch {
	case !isFailureLine(l):
	case len(o.failures) == maxFailureLines:
		o.dropped++
	default:
		o.failures = append(o.failures, l)
	}
}

// framing is the byte -test.v=test2json starts each of the testing
// package's own report lines with.
const framing = "\x16"

// framedFailure reads a -test.v=test2json line reporting a failed test,
// "\x16--- FAIL: Name (0.00s)", and returns its top-level test: a failed
// subtest fails its parent, which is what -test.run can name.
func framedFailure(line string) (string, bool) {
	rest, ok := strings.CutPrefix(line, framing+"--- FAIL: ")
	if !ok {
		return "", false
	}
	name, _, ok := strings.Cut(rest, " (")
	if !ok || name == "" {
		return "", false
	}
	top, _, _ := strings.Cut(name, "/")

	return top, true
}

// explain is the account of an ERRORED run of pkg's test binary, which
// exited with exitCode: the failure lines, then the head of the output,
// indented under its first line so that it reads as one block in the log.
// It is called once the run is over.
func (o *runOutput) explain(pkg string, exitCode int) string {
	if len(o.line) > 0 {
		o.endLine() // the output ended mid-line
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s exited %d", pkg, exitCode)
	if exitCode < 0 {
		b.WriteString(" (signalled, or never started)")
	}
	b.WriteString("\n")
	for _, l := range o.failures {
		fmt.Fprintf(&b, "    failing: %s\n", l)
	}
	if o.dropped > 0 {
		fmt.Fprintf(&b, "    failing: and %d more\n", o.dropped)
	}
	if o.written == 0 {
		b.WriteString("    no output\n")

		return b.String()
	}
	fmt.Fprintf(&b, "    output (first %d lines, at most %d bytes):\n", erroredHeadLines, erroredHeadBytes)
	lines := strings.Split(strings.TrimSuffix(o.head.String(), "\n"), "\n")
	truncated := o.written > len(o.head.buf) || len(lines) > erroredHeadLines
	for _, l := range lines[:min(len(lines), erroredHeadLines)] {
		fmt.Fprintf(&b, "        %s\n", l)
	}
	if truncated {
		b.WriteString("        [output truncated]\n")
	}

	return b.String()
}

// binaryArgs are the test binary's flags for a mutant's run.
func (s *schemaExecutor) binaryArgs(tests []string) []string {
	return testBinaryArgs(s.legacy.testExecutionTime, s.legacy.testCPU, tests)
}

// testBinaryArgs are a schema test binary's flags, for a mutant's run and a
// null run alike: the go test flags the legacy executor passes, in their
// -test. form, and the -test.paniconexit0 go test adds itself. Build tags and
// -vet do not apply to a binary that is already built.
func testBinaryArgs(timeout time.Duration, cpu int, tests []string) []string {
	// go test always passes -test.paniconexit0, so a test that calls
	// os.Exit(0) fails the run instead of passing it.
	args := []string{"-test.count=1", "-test.timeout", timeout.String(), "-test.failfast", "-test.paniconexit0"}
	if len(tests) > 0 {
		args = append(args, "-test.run", "^("+strings.Join(tests, "|")+")$")
	}
	if cpu != 0 {
		args = append(args, "-test.cpu", strconv.Itoa(cpu))
	}

	return args
}

// goTmpDir is the GOTMPDIR setting the legacy executor gives go test: the
// run's work directory, which the caller of the engine removes, so that a test
// running the go command leaves its work directories nowhere else.
func goTmpDir(wd workdir.Dealer) string {
	return "GOTMPDIR=" + wd.WorkDir()
}

// overlayGOFLAGS is the GOFLAGS setting that adds -overlay=overlay to the
// user's own GOFLAGS.
func overlayGOFLAGS(overlay string) string {
	return "GOFLAGS=" + strings.TrimSpace(os.Getenv("GOFLAGS")+" -overlay="+overlay)
}

// overlayCache holds, per schema build and module root, the overlay file that
// points the module's rewritten files at the schema build's. A test that
// runs the go command itself then builds what the binary was built from.
type overlayCache struct {
	files map[overlayKey]string
	// errs holds the failure of an overlay: it is not tried again for
	// each mutant, which would each fail the same way and log it once more.
	errs map[overlayKey]error
	mu   sync.Mutex
}

type overlayKey struct {
	build *schemata.Build
	root  string
}

func newOverlayCache() *overlayCache {
	return &overlayCache{files: map[overlayKey]string{}, errs: map[overlayKey]error{}}
}

// get returns the overlay file of build for the module root, writing it
// into tmpDir the first time it is asked for. A failure is remembered, and
// returned again, for the same build and root.
func (c *overlayCache) get(build *schemata.Build, root, tmpDir string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	key := overlayKey{build: build, root: root}
	if path, ok := c.files[key]; ok {
		return path, nil
	}
	if err, ok := c.errs[key]; ok {
		return "", err
	}
	path, err := writeOverlayFile(build, root, tmpDir)
	if err != nil {
		c.errs[key] = err

		return "", err
	}
	c.files[key] = path

	return path, nil
}

// writeOverlayFile writes into tmpDir the overlay file that points each file
// of build.Rewritten, under root and under build.Dir, at build's copy of it,
// and returns its path. build.Dir is in it because the binaries were built
// there: runtime.Caller in a test names a file of build.Dir, and a test that
// runs the go command from that directory must build the rewrite, as it
// builds the mutated module without schemata. Both are normally the module
// root.
func writeOverlayFile(build *schemata.Build, root, tmpDir string) (string, error) {
	replace := make(map[string]string, 2*len(build.Rewritten))
	for _, rel := range build.Rewritten {
		replace[filepath.Join(root, rel)] = filepath.Join(build.Src, rel)
		replace[filepath.Join(build.Dir, rel)] = filepath.Join(build.Src, rel)
	}
	data, err := json.Marshal(struct{ Replace map[string]string }{replace})
	if err != nil {
		return "", fmt.Errorf("overlay: %w", err)
	}
	f, err := os.CreateTemp(tmpDir, "schemata-overlay-*.json")
	if err != nil {
		return "", fmt.Errorf("overlay: %w", err)
	}
	path := f.Name()
	_, err = f.Write(data)
	if err == nil {
		// Absolute: it goes in GOFLAGS of a binary run in a package directory.
		path, err = filepath.Abs(path)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf("overlay: %w", err)
	}
	// GOFLAGS is split on spaces and has no quoting.
	if strings.ContainsAny(path, " \t\n") {
		_ = os.Remove(path)

		return "", fmt.Errorf("overlay path %q has whitespace and cannot go in GOFLAGS", path)
	}

	return path, nil
}

// classifyDirect turns the observations of one direct run of a prebuilt test
// binary (GREMLINS_MUTANT=<id>) into a mutant status. It is the counterpart of
// the go test classification in runTestCommand and getTestFailedStatus.
//
// The checks run in order. A timeout marker with an error means the test
// binary's own -test.timeout fired; the deadline means the per-mutant backstop
// killed it; a cancelled run follows the on-shutdown-status setting. A
// negative exit code means a signal ended the process, which is no verdict.
// Any positive exit code -- 1 (test failure), 2 (panic) or whatever a test's
// os.Exit chose -- kills the mutant if the reach file shows the mutant's site
// ran, as go test, which folds every failing binary exit into its own exit 1,
// would. A failure without reach is a broken baseline or environment, so it is
// ERRORED, never a kill. A pass without reach is NOT COVERED.
//
// exitCode must be cmd.ProcessState.ExitCode(), which is -1 both for a
// signalled process and when the process never started (missing binary, bad
// Dir, fork failure); callers must not default it to 0 on a start failure. err
// is deliberately not consulted past the timeout check: err == exec.ErrWaitDelay
// with exit code 0 is a pass, and an err-based guard would misclassify it.
//
// pos and err only name the mutant and the cause (signal: killed, an OOM
// kill's diagnostic; or why the binary never started) in the log lines.
func classifyDirect(err error, exitCode int, sawTimeout, reached, deadlineHit, runCancelled bool, pos token.Position) mutator.Status {
	switch {
	case err != nil && sawTimeout:
		return mutator.RunTimedOut
	case deadlineHit:
		return mutator.TimedOut
	case runCancelled:
		return shutdownStatus()
	case exitCode < 0:
		log.Errorf("test run for %s reached no verdict: the test binary did not exit on its own: %v\n", pos, err)

		return mutator.Errored
	case exitCode == 0:
		if reached {
			return mutator.Lived
		}

		return mutator.NotCovered
	case reached:
		return mutator.Killed
	default:
		log.Errorf("test run for %s failed without reaching the mutant (exit %d)\n", pos, exitCode)

		return mutator.Errored
	}
}
