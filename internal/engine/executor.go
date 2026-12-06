/*
 * Copyright 2022 The Gremlins Authors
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
	"errors"
	"fmt"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-gremlins/gremlins/internal/configuration"
	"github.com/go-gremlins/gremlins/internal/coverage"
	"github.com/go-gremlins/gremlins/internal/engine/workdir"
	"github.com/go-gremlins/gremlins/internal/engine/workerpool"
	"github.com/go-gremlins/gremlins/internal/gomodule"
	"github.com/go-gremlins/gremlins/internal/log"
	"github.com/go-gremlins/gremlins/internal/mutator"
	"github.com/go-gremlins/gremlins/internal/procgroup"
)

// DefaultTimeoutCoefficient is the default multiplier for the timeout length
// of each test run.
const DefaultTimeoutCoefficient = 5

// unsetDuration is the zero a duration setting reads as when it is absent or
// rejected. Every reader of it applies its own fallback rather than using it as
// a bound: a zero bound would kill every mutant instantly and report the
// package as perfectly tested.
const unsetDuration = time.Duration(0)

// DefaultCompileAllowance is how long a mutant is allowed to COMPILE, over and
// above the timeout that bounds its test run.
//
// The two bounds measure unrelated things. A package's compile time is a
// property of its size and its dependency graph; a mutant's run time is a
// property of the test that adjudicates it. Charging both to one number makes
// the slow-compiling packages time out mutants that would have reached a
// verdict in milliseconds. Two minutes is roughly four times the slowest
// single-package compile observed on the projects this fork is used against
// (~31s), which is headroom enough to be invisible in practice while still
// bounding a compile that has genuinely hung.
const DefaultCompileAllowance = 2 * time.Minute

// testTimeoutMarker is the first thing the testing package prints when the
// -timeout it was given expires. `go test` collapses a test timeout, a build
// failure and an ordinary test failure into its own exit status 1, so the exit
// code alone cannot tell them apart and the output has to.
const testTimeoutMarker = "panic: test timed out after "

// outputDrainGrace bounds how long Wait may block draining the child's output
// pipes after the child itself has exited. Without it a grandchild that
// inherited the pipe and outlived its parent would hold the executor open
// indefinitely, which is the one hang the two time bounds below cannot catch.
const outputDrainGrace = 2 * time.Second

// buildFailureMarker is what `go test` appends to the FAIL line for a package
// whose test binary could not be built: the mutant does not compile, so it was
// never adjudicated. A package that could not even be loaded gets
// " [setup failed]" instead, which no mutant can cause — gremlins never
// touches an import — and is left to the evidence rule in getTestFailedStatus,
// which makes it ERRORED.
const buildFailureMarker = " [build failed]"

// ExecutorDealer is the initializer for new workerpool.Executor.
type ExecutorDealer interface {
	NewExecutor(mut mutator.Mutator, outCh chan<- mutator.Mutator, wg *sync.WaitGroup) workerpool.Executor
}

// MutantExecutorDealer is a ExecutorDealer for the initialisation of a mutantExecutor.
//
// By default, it sets uses exec.Command to perform the tests on the source
// code. This can be overridden, for example in tests.
//
// The apply and rollback functions are wrappers around the TokenMutator apply and
// rollback. These can be overridden with nop functions in tests. Not an
// ideal setup. In the future we can think of a better way to handle this.
type MutantExecutorDealer struct {
	wdDealer    workdir.Dealer
	execContext execContext
	// testSelection is held once, whole: the dealer's schema preparation and
	// every executor it makes decide what a mutant runs from this one value,
	// so that what Prepare builds is what the executors run, with no second
	// list of its fields to drift apart. It carries testMap, dependents,
	// crossPackage and integrationMode.
	testSelection
	// The context is held rather than passed because the dealer outlives every
	// call that would carry one: it is built once and each worker asks it for a
	// mutant's bounds later. SetRunCtx is how the engine's run context reaches
	// them, and it is what lets a cancelled run be told from a mutant that ran
	// long.
	runCtx            context.Context //nolint:containedctx
	mod               gomodule.GoModule
	buildTags         string
	testExecutionTime time.Duration
	compileAllowance  time.Duration
	// schemataBuildTimeout bounds the whole schema build; zero derives the
	// bound from compileAllowance and the number of packages built.
	schemataBuildTimeout time.Duration
	dryRun               bool
	testCPU              int
	// testMemoryLimit caps the resident memory of each mutant's test run, in
	// bytes; zero is none.
	testMemoryLimit uint64
	// recheckKills runs a KILLED mutant's tests again before the kill is
	// booked; see recheckKill.
	recheckKills bool
	// stopAtFirstFailure ends a schema binary's run at its first failing
	// test; see schemaExecutor.judge.
	stopAtFirstFailure bool
	// overlays is shared by every copy of the dealer, so each worker's
	// overlay file for a schema build is written once per run, not once per
	// mutant.
	overlays *overlayCache
	// schemaCounts is shared by every copy of the dealer, like overlays.
	schemaCounts *schemaCounts
}

// schemaCounts counts how the mutants given to schema executors were judged.
type schemaCounts struct {
	// judged were run against the schema binaries.
	judged atomic.Int64
	// fallbacks were handed to the legacy path.
	fallbacks atomic.Int64
}

// SetRunCtx wires the engine's root context into the dealer so that each
// mutantExecutor it produces can observe cancellation (e.g. SIGTERM from
// a CI runner) and mark in-flight mutants accordingly instead of falling
// through to the default mutator.Lived branch.
func (m *MutantExecutorDealer) SetRunCtx(ctx context.Context) {
	m.runCtx = ctx
}

// ExecutorDealerOption is the defining option for the initialisation of a ExecutorDealer.
type ExecutorDealerOption func(j MutantExecutorDealer) MutantExecutorDealer

// WithExecContext overrides the default exec.Command with a custom executor.
func WithExecContext(c execContext) ExecutorDealerOption {
	return func(m MutantExecutorDealer) MutantExecutorDealer {
		m.execContext = c

		return m
	}
}

// TestSelector answers, for a position in the code, which tests execute it, and
// whether a package's tests are known at all.
//
// It is the executor's whole view of the test map: an executor asks what covers
// this mutant and whether it may trust the answer for this package, and nothing
// else about how the map was built.
type TestSelector interface {
	// Mapped reports whether the tests of a package are known in full.
	Mapped(pkg string) bool

	// TestsFor returns the tests that execute the given position.
	TestsFor(pos token.Position) []coverage.TestID
}

// DependentFinder answers which packages depend on a package, through their own
// code or through their tests.
//
// It is what --cross-package needs and all it needs: which packages a mutation
// could break is a question about imports, answerable statically, with no
// coverage and no test runs.
type DependentFinder interface {
	Dependents(pkg string) []string
}

// WithDependents turns on cross-package testing: a mutant is tested against the
// packages that depend on the one it is in, not only that one.
func WithDependents(d DependentFinder) ExecutorDealerOption {
	return func(m MutantExecutorDealer) MutantExecutorDealer {
		m.dependents = d

		return m
	}
}

// WithTestSelection turns on test selection: instead of the whole suite of the
// mutated package, each mutant runs the tests the selector says execute its
// line, wherever those tests live.
func WithTestSelection(sel TestSelector) ExecutorDealerOption {
	return func(m MutantExecutorDealer) MutantExecutorDealer {
		m.testMap = sel

		return m
	}
}

// NewExecutorDealer initialises a MutantExecutorDealer.
func NewExecutorDealer(mod gomodule.GoModule, wdd workdir.Dealer, elapsed time.Duration, opts ...ExecutorDealerOption) *MutantExecutorDealer {
	buildTags := configuration.Get[string](configuration.UnleashTagsKey)
	dryRun := configuration.Get[bool](configuration.UnleashDryRunKey)
	integrationMode := configuration.Get[bool](configuration.UnleashIntegrationMode)
	crossPackage := configuration.Get[bool](configuration.UnleashCrossPackageKey)
	testCPU := configuration.Get[int](configuration.UnleashTestCPUKey)
	tCoefficient := configuration.Get[int](configuration.UnleashTimeoutCoefficientKey)

	coefficient := DefaultTimeoutCoefficient
	if tCoefficient != 0 {
		coefficient = tCoefficient
	}

	if testCPU != 0 && integrationMode {
		testCPU /= testCPU
	}

	// Use a minimum of 1 second for timeout calculation to prevent
	// unreasonably short timeouts when coverage runs very quickly
	baseTime := elapsed
	if baseTime < time.Second {
		baseTime = time.Second
	}

	// The floor under the whole product, not under the baseline.
	//
	// A mutant's cost has little to do with how long the healthy suite
	// takes: a passing suite runs success paths, while a mutant pushes
	// tests onto their failure paths, which are usually fixed waits —
	// a poll with a deadline, a select on a timer — that the baseline
	// never pays. So coefficient x elapsed gets TIGHTER as a package
	// gets faster, and a fast package can end up with a bound no
	// mutant can finish inside. Measured downstream: a suite that went
	// from 6.3s to 543ms took 30 of 32 mutants from killed to timed
	// out, none of them hung.
	//
	// Zero means unset, which leaves the previous behaviour exactly as
	// it was.
	timeout := baseTime * time.Duration(coefficient)
	// runUnleash has already rejected a value it cannot read.
	floor, _ := configuration.GetDuration(configuration.UnleashTimeoutMinKey)
	timeout = max(timeout, floor)

	jd := MutantExecutorDealer{
		mod:           mod,
		testSelection: testSelection{crossPackage: crossPackage, integrationMode: integrationMode},
		wdDealer:      wdd,
		buildTags:     buildTags,
		dryRun:        dryRun,
		testCPU:       testCPU,
		// The floor is applied first and the ceiling second, so
		// --timeout-max wins a contradictory pair rather than the order
		// of the two flags deciding it.
		testExecutionTime:    cappedExecutionTime(timeout),
		compileAllowance:     compileAllowance(),
		schemataBuildTimeout: schemataBuildTimeout(),
		execContext:          exec.CommandContext,
		overlays:             newOverlayCache(),
		schemaCounts:         &schemaCounts{},
	}

	jd.testMemoryLimit = testMemoryLimit()
	jd.recheckKills = configuration.Get[bool](configuration.UnleashRecheckKillsKey)
	jd.stopAtFirstFailure = configuration.Get[bool](configuration.UnleashStopAtFirstFailureKey)

	for _, opt := range opts {
		jd = opt(jd)
	}

	return &jd
}

// cappedExecutionTime clamps the coefficient-derived bound on a mutant's test
// RUN to the absolute ceiling set by --timeout-max, if one is set.
//
// The coefficient-derived timeout is proportional to how long the package's own
// tests take, which is unrelated to how much damage a runaway mutant can do in
// that time. Mutating a loop-advance statement (i++ -> i--) inside a scanner
// loop whose body appends per iteration produces a mutant that never terminates
// and allocates until the machine is out of memory. On a CI runner the OOM
// killer then reaps the runner agent itself, so the job dies with no verdict at
// all — not a LIVED mutant, not a TIMED OUT one, just a dead runner. The
// timeout is the only defence against that, and scaling it by test duration
// hands the longest leash to the slowest-testing packages, which is backwards.
//
// A ceiling bounds the exposure independently of the baseline: past it the
// mutant is killed and recorded as TIMED OUT, which is the honest verdict for a
// mutant that did not terminate.
//
// Zero (the default) means no ceiling, so runs that do not set the flag behave
// exactly as before. A malformed or non-positive value is reported and ignored
// rather than silently treated as "no cap", because a safety ceiling that
// quietly does nothing is worse than one that was never configured.
func cappedExecutionTime(d time.Duration) time.Duration {
	ceiling, ok := positiveDuration(configuration.UnleashTimeoutMaxKey, "running without a timeout ceiling")
	if !ok {
		return d
	}

	if d > ceiling {
		return ceiling
	}

	return d
}

// compileAllowance returns the time a mutant is allowed to compile, on top of
// the bound on its test run. It is configured with --compile-allowance and
// falls back to DefaultCompileAllowance.
func compileAllowance() time.Duration {
	d, ok := positiveDuration(configuration.UnleashCompileAllowanceKey, "using the default compile allowance")
	if !ok {
		return DefaultCompileAllowance
	}

	return d
}

// schemataBuildTimeout returns the bound on the whole schema build of a run,
// configured with --schemata-build-timeout; zero, when it is unset or
// invalid, derives the bound in schemata.BuildTimeout.
func schemataBuildTimeout() time.Duration {
	d, _ := positiveDuration(configuration.UnleashSchemataBuildTimeoutKey, "deriving the schemata build timeout")

	return d
}

// testMemoryLimit is TestMemoryLimit for the dealer, which has no error to
// return: cmd/unleash refuses a malformed value before a dealer is made, so
// one reaching here is reported and the run goes uncapped, as it would
// without the flag.
func testMemoryLimit() uint64 {
	l, err := TestMemoryLimit()
	if err != nil {
		log.Errorf("%v; running test processes without a memory limit\n", err)
	}

	return l
}

// positiveDuration reads a Go duration from a string configuration key. It
// reports ok=false when the key is unset, unparseable, or non-positive, so the
// caller applies its own fallback.
//
// A malformed value is reported and ignored rather than silently treated as
// zero: a zero bound would kill every mutant instantly and report the package
// as perfectly tested. onInvalid names what the caller will do instead, so the
// message says what actually happens rather than only what did not.
func positiveDuration(key, onInvalid string) (time.Duration, bool) {
	raw := configuration.Get[string](key)
	if raw == "" {
		return unsetDuration, false
	}

	d, err := time.ParseDuration(raw)
	if err != nil {
		log.Errorf("invalid %s %q: %v; %s\n", key, raw, err, onInvalid)

		return unsetDuration, false
	}
	if d <= unsetDuration {
		log.Errorf("invalid %s %q: must be positive; %s\n", key, raw, onInvalid)

		return unsetDuration, false
	}

	return d, true
}

// NewExecutor returns a new workerpool.Executor for the given mutator.Mutator.
// It gets an output channel of mutator.Mutator and a sync.WaitGroup. The channel
// will stream the results of the executor, and the wait group will be done when the
// executor is complete.
func (m MutantExecutorDealer) NewExecutor(mut mutator.Mutator, outCh chan<- mutator.Mutator, wg *sync.WaitGroup) workerpool.Executor {
	runCtx := m.runCtx
	if runCtx == nil {
		runCtx = context.Background()
	}
	mj := mutantExecutor{
		mutant:             mut,
		outCh:              outCh,
		wg:                 wg,
		wdDealer:           m.wdDealer,
		module:             m.mod,
		testSelection:      m.testSelection,
		dryRun:             m.dryRun,
		buildTags:          m.buildTags,
		execContext:        m.execContext,
		testCPU:            m.testCPU,
		testExecutionTime:  m.testExecutionTime,
		compileAllowance:   m.compileAllowance,
		testMemoryLimit:    m.testMemoryLimit,
		recheckKills:       m.recheckKills,
		stopAtFirstFailure: m.stopAtFirstFailure,
		runCtx:             runCtx,
	}

	return &mj
}

type execContext = func(ctx context.Context, name string, args ...string) *exec.Cmd

type mutantExecutor struct {
	mutant mutator.Mutator
	// testSelection is the dealer's, see MutantExecutorDealer.
	testSelection
	wdDealer    workdir.Dealer
	outCh       chan<- mutator.Mutator
	wg          *sync.WaitGroup
	execContext execContext
	// Carried for the same reason the dealer carries it: the executor is
	// constructed before the run it belongs to reaches runTests, and telling a
	// cancelled run from a long one needs the run's own context, not the
	// per-mutant one derived from it.
	runCtx            context.Context //nolint:containedctx
	module            gomodule.GoModule
	buildTags         string
	testExecutionTime time.Duration
	compileAllowance  time.Duration
	testMemoryLimit   uint64
	dryRun            bool
	recheckKills      bool
	// stopAtFirstFailure is the dealer's; only the schema executor uses it.
	stopAtFirstFailure bool
	testCPU            int
}

// Start is the implementation of the workerpool.Executor definition and is the
// method responsible for performing the actual mutation testing.
// The executor runs on its mutator.Mutator.
// If it is RUNNABLE, and it is not in dry-run mode, it will apply the mutation,
// run the tests and mark the TokenMutator as either KILLED or LIVED depending
// on the result. If the tests pass, it means the TokenMutator survived, so it
// will be LIVED, if the tests fail, the TokenMutator will be KILLED.
// A mutant is bounded twice: `go test -timeout` bounds the test RUN, and a
// context deadline bounds compilation and the run together as a backstop. See
// runTests for why the two are separate.
func (m *mutantExecutor) Start(w *workerpool.Worker) {
	defer m.wg.Done()

	if m.mutant.Status() == mutator.NotCovered || m.mutant.Status() == mutator.Skipped || m.dryRun {
		m.outCh <- m.mutant

		return
	}

	workerName := fmt.Sprintf("%s-%d", w.Name, w.ID)
	overlayDir, err := m.wdDealer.Get(workerName)
	if err != nil {
		log.Errorf("failed to get working directory for worker %s: %v", workerName, err)
		panic(fmt.Sprintf("failed to get working directory for worker %s: %v", workerName, err))
	}

	// The go command runs in the module itself, and the overlay lays the
	// mutated file over the original.
	rootDir, err := filepath.Abs(m.module.Root)
	m.mutant.SetWorkdir(filepath.Join(rootDir, m.module.CallingDir))
	overlay := ""
	if err == nil {
		overlay, err = m.mutant.Apply(overlayDir)
	}
	if err != nil {
		log.Errorf("failed to apply mutation at %s - %s\n\t%v", m.mutant.Position(), m.mutant.Status(), err)
		m.mutant.SetStatus(mutator.Errored)
		m.outCh <- m.mutant

		return
	}

	status := m.runTests(rootDir, overlay, m.mutant.Pkg())
	if m.recheckKills {
		status = recheckKill(m.runCtx, m.mutant.Position(), status, func() mutator.Status {
			return m.runTests(rootDir, overlay, m.mutant.Pkg())
		})
	}
	m.mutant.SetStatus(status)

	m.outCh <- m.mutant
}

// recheckKill settles a KILLED verdict with a second run of the same tests,
// which again returns. A failing test run is a kill only if it repeats: a
// test that fails at random would otherwise credit the mutant it happened to
// run beside, and that false kill reads as efficacy. A mutant the second run
// does not kill is ERRORED, naming both verdicts, since neither can be
// trusted. Any other first verdict, and a second run cut short by the run's
// cancellation, is returned as it is.
func recheckKill(runCtx context.Context, pos token.Position, first mutator.Status, again func() mutator.Status) mutator.Status {
	if first != mutator.Killed {
		return first
	}
	second := again()
	if second == mutator.Killed || runCtx.Err() != nil {
		return second
	}
	log.Errorf("mutant at %s was KILLED, then %s when its tests ran again: the kill did not repeat, so a test failed at random\n", pos, second)

	return mutator.Errored
}

// testRun is the single `go test` invocation a mutant is judged by: the
// packages to run, and which tests within them. An empty tests slice means
// whole suites, which is what runs when there is no test selection.
//
// It is one invocation and not one per package on purpose. `go test` takes many
// packages with one -run, builds them together, and most of what a mutant costs
// is that build: measured on four packages of Rulewright's backend with a -run
// matching nothing at all, four invocations took 4147ms against 2115ms for one.
// The tests were never the expense; the invocations were.
type testRun struct {
	pkgs  []string
	tests []string
}

// runTests runs the mutated package's tests and classifies the outcome.
//
// Two bounds, because there are two things to bound and they scale
// independently:
//
//   - `go test -timeout` (m.testExecutionTime) bounds the test RUN. The Go
//     toolchain starts that clock when the test binary starts, so compiling the
//     mutated package does not consume it. This is the leash that matters: it is
//     what stops a mutant that never terminates.
//   - The context deadline (run bound + compile allowance) bounds compilation
//     and the run together. No -timeout can bound a compile that hangs, because
//     no test binary exists yet to enforce it, so the context stays as the
//     backstop. It is also rooted in the engine's runCtx, so an external
//     cancellation (e.g. SIGTERM from a CI runner) propagates into the child and
//     we can tell "the runner is shutting us down" from "this mutant ran long".
//
// Classification cannot go on the exit status alone. `go test` reports a test
// timeout, a build failure and an ordinary test failure all as exit status 1 —
// only the test BINARY exits 2, and what we spawn is `go`. Taking that 1 at face
// value would record a timed-out mutant as KILLED, crediting a detection that
// never happened, and a mutant that does not compile as KILLED too. So the
// child's output is scanned for the markers that tell the three apart.
//
// The two bounds also produce two DIFFERENT timeout verdicts, and the ordering
// below is what keeps them apart. mutator.RunTimedOut is the only branch here
// backed by a positive observation: the test binary printed, in its own output,
// that the suite it was running overran the leash `go test -timeout` gave it.
// Every other branch infers from an absence — a deadline that expired, a context
// that was cancelled, an exit status that says nothing about which phase
// produced it. mutator.TimedOut is that absence, and it must stay separate
// precisely because a compile that hung reaches it identically to a run that
// did.
func (m *mutantExecutor) runTests(rootDir, overlay, pkg string) mutator.Status {
	ctx, cancel := context.WithTimeout(m.runCtx, m.testExecutionTime+m.compileAllowance)
	defer cancel()

	return m.runTestCommand(ctx, rootDir, overlay, m.selectTests(pkg))
}

// selectTests decides what to run for the mutant and records the tests it
// narrowed to on the mutant. See testSelection.forMutant.
func (m *mutantExecutor) selectTests(pkg string) testRun {
	sel, names := m.forMutant(pkg, m.mutant.Position())
	if names != nil {
		m.mutant.SetTestsRun(names)
	}

	return sel
}

// testSelection is what decides, for a mutant, which packages and tests run.
// It is one value shared by the executor, which runs the selection, and by the
// schemata preparation, which must build and null-check exactly the packages
// the executor will later run.
type testSelection struct {
	testMap         TestSelector
	dependents      DependentFinder
	crossPackage    bool
	integrationMode bool
}

// forMutant decides what to run for a mutant of pkg at pos, along two
// independent axes. It also returns the IDs of the tests it narrowed to, nil
// when it runs whole suites.
//
// Which PACKAGES: the mutated one, and with --cross-package the packages that
// depend on it, because those are the ones a mutation can break. That is the
// gap package scoping leaves — go-gremlins/gremlins#224, a LIVED verdict that
// was correct for what it measured — and answering it needs nothing but the
// import graph.
//
// Which TESTS within them: all of them, or with --test-selection only the ones
// coverage says execute the mutated line. Narrowing inside a package it was
// already going to build and pay fixtures for cannot cost more than not
// narrowing; measured on Rulewright's backend it is 24% of the test executions.
//
// The two compose: neither flag is today's behaviour, both together is the
// narrowest run that still sees the callers.
//
// Every path that cannot answer confidently widens rather than narrows, to the
// whole suites of the packages it settled on: never wrong, only slow.
func (s testSelection) forMutant(pkg string, pos token.Position) (testRun, []string) {
	pkgs := []string{pkg}
	if s.crossPackage && s.dependents != nil {
		pkgs = append(pkgs, s.dependents.Dependents(pkg)...)
	}
	wholeSuites := testRun{pkgs: pkgs}
	if s.testMap == nil || s.integrationMode {
		return wholeSuites, nil
	}
	// A package the map could not see whole might hold the very test that kills
	// this mutant, and skipping it would turn a killed mutant into a LIVED one.
	if !s.testMap.Mapped(pkg) {
		return wholeSuites, nil
	}
	tests := within(s.testMap.TestsFor(pos), pkgs)
	if len(tests) == 0 {
		// An uncovered mutant never reaches here, so an empty answer means the
		// map is incomplete — coverage is not always deterministic — rather than
		// that no test exercises the line.
		return wholeSuites, nil
	}

	var sel testRun
	seenPkg := make(map[string]struct{}, len(tests))
	seenName := make(map[string]struct{}, len(tests))
	names := make([]string, 0, len(tests))
	for _, id := range tests {
		if _, ok := seenPkg[id.Pkg]; !ok {
			seenPkg[id.Pkg] = struct{}{}
			sel.pkgs = append(sel.pkgs, id.Pkg)
		}
		// The -run pattern applies to every package listed, so a name shared by
		// two packages runs in both even where only one covers the line. That
		// runs more tests than strictly needed, never fewer, so it can only cost
		// time — and it saves an invocation per package, which costs more.
		if _, ok := seenName[id.Name]; !ok {
			seenName[id.Name] = struct{}{}
			sel.tests = append(sel.tests, id.Name)
		}
		names = append(names, id.String())
	}
	// Past this, the -run pattern can exceed Windows' command-line limit, and
	// selection saves little anyway.
	if len(sel.tests) > maxSelectedTests {
		return wholeSuites, nil
	}

	return sel, names
}

// maxSelectedTests caps how many test names one -run pattern lists.
const maxSelectedTests = 100

// within keeps the tests that live in one of the packages being run. Tests
// outside them are not this run's business: without --cross-package that means
// the mutated package alone, and with it the packages that depend on it.
func within(tests []coverage.TestID, pkgs []string) []coverage.TestID {
	in := make(map[string]struct{}, len(pkgs))
	for _, p := range pkgs {
		in[p] = struct{}{}
	}
	kept := tests[:0:0]
	for _, id := range tests {
		if _, ok := in[id.Pkg]; ok {
			kept = append(kept, id)
		}
	}

	return kept
}

func (m *mutantExecutor) runTestCommand(ctx context.Context, rootDir, overlay string, sel testRun) mutator.Status {
	cmd := m.execContext(ctx, "go", m.getTestArgs(overlay, sel)...)
	cmd.Dir = m.mutant.Workdir()
	if m.integrationMode {
		cmd.Dir = rootDir
	}
	cmd.Env = append(cmd.Env, os.Environ()...)
	cmd.Env = append(cmd.Env, fmt.Sprintf("GOTMPDIR=%s", m.wdDealer.WorkDir()))
	// The inherited PWD names gremlins' directory: without one naming Dir, the
	// go command resolves Dir's symlinks (macOS's /var) and the overlay's keys
	// no longer match the files it reads.
	cmd.Env = append(cmd.Env, "PWD="+cmd.Dir)

	// The output is scanned, never retained: a runaway mutant can print without
	// bound, and buffering that would trade one resource exhaustion for another.
	scanner := newOutputScanner()
	cmd.Stdout = scanner
	cmd.Stderr = scanner
	cmd.WaitDelay = outputDrainGrace

	// Set up process group for killing entire process tree
	procgroup.Setup(cmd)

	used, err := run(ctx, cmd, m.testMemoryLimit)

	if used > 0 {
		log.Errorf("test run for %s ended by --test-memory-limit: it used %d MiB of %d MiB\n",
			m.mutant.Position(), used>>20, m.testMemoryLimit>>20)

		return mutator.Errored
	}

	// The run-phase watchdog is read before either deadline, because it is
	// evidence and they are the lack of it. Two things follow from that order.
	//
	// A goroutine dump from a runaway mutant can be large, and the backstop can
	// expire while it is still draining; reading the backstop first would relabel
	// the one mutant that DID report a verdict as one that did not. And a mutant
	// that printed the marker before the runner's SIGTERM arrived was adjudicated
	// by its own test binary before the shutdown, so the shutdown status would
	// discard a verdict already reached.
	//
	// `err != nil` guards the marker: a package whose tests all pass exits 0, and
	// a test that merely PRINTS this string while passing must not be read as one
	// that overran. A binary the watchdog actually fired on always exits non-zero,
	// and a deadline-killed child returns the context's error, so no real timeout
	// is lost to the guard.
	if err != nil && scanner.sawTestTimeout() {
		return mutator.RunTimedOut
	}
	// The backstop bounds compile AND run together, so when it is what fired we
	// do not know which phase spent it. Unadjudicated: it stays in the efficacy
	// denominator and credits nobody.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return mutator.TimedOut
	}
	// If the parent runCtx was cancelled (Ctrl-C or runner SIGTERM) the
	// `go test` child was killed before reaching a verdict. Reporting
	// these as LIVED misrepresents the data — they were never tested.
	// The configured shutdown status (default NotCovered) is the truthful
	// outcome.
	if m.runCtx.Err() != nil {
		return shutdownStatus()
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		// A mutant that does not compile never runs a test binary, so it cannot
		// print the timeout panic and cannot have been claimed by the branch
		// above; the two markers only compete for a multi-package run where one
		// package failed to build and another timed out. RUN TIMED OUT is the
		// safe verdict there, because NOT VIABLE would drop the mutant out of
		// the denominator altogether.
		if scanner.sawBuildFailure() {
			return mutator.NotViable
		}
		// And a test binary the kernel destroyed is a third thing go folds into
		// exit 1. It is checked after the two toolchain markers because those
		// are statements go makes about its own work, while this one is an
		// inference from what the child printed as it died.
		if scanner.sawSignalledTestBinary() {
			log.Errorf("test run for %s reached no verdict: the test binary was terminated by a signal\n",
				m.mutant.Position())

			return mutator.Errored
		}

		status := getTestFailedStatus(exitErr.ExitCode(), scanner.sawFailedTestRun())
		if status == mutator.Errored && exitErr.ExitCode() == 1 {
			log.Errorf("test run for %s reached no verdict: go test exited 1, but no test binary ran and failed;"+
				" its output began: %s\n", m.mutant.Position(), scanner.firstLine())

			return status
		}
		if status == mutator.Errored {
			// The error carries the signal name ("signal: killed"), which is the only
			// thing that tells an OOM kill apart from a crash, and neither of them is
			// visible in the status alone.
			log.Errorf("test run for %s reached no verdict: %v\n", m.mutant.Position(), exitErr)
		}

		return status
	}
	if err != nil {
		log.Errorf("test run for %s reached no verdict: the test command could not start: %v\n",
			m.mutant.Position(), err)

		return mutator.Errored
	}

	return mutator.Lived
}

// outputScanner is an io.Writer that watches a stream for fixed markers and
// then throws it away. It retains only enough bytes to recognise a marker split
// across two writes, so its memory use is constant however much the child
// prints.
type outputScanner struct {
	mu        sync.Mutex
	tail      string
	seen      map[string]bool
	carry     int
	signalled bool

	// The line-by-line state behind sawFailedTestRun. Each line is kept to its
	// first maxScannedLine bytes, and overflow says the current one was cut.
	line, prev, first []byte
	overflow          bool
	failedRun         bool
}

// scannedMarkers are the substrings outputScanner looks for.
var scannedMarkers = []string{testTimeoutMarker, buildFailureMarker}

// maxScannedLine bounds how much of one output line outputScanner keeps. go's
// FAIL line for a package is "FAIL", the import path and the elapsed time, so
// this is a bound on an import path's length, with room to spare.
const maxScannedLine = 512

// goFailedTestRun matches the line go prints for a package whose test binary
// it ran and which did not pass: "FAIL\t<import path>\t<seconds>s". go prints
// it for a failing test, for a panic, and for a binary that exits non-zero of
// its own accord (os.Exit(1) in a test, a TestMain returning 1), and for
// nothing else it reports with exit 1: a package that did not build or load
// gets "FAIL\t<pkg> [build failed]" or "[setup failed]" instead, and a go
// command that fails before reaching any package prints no FAIL line at all.
var goFailedTestRun = regexp.MustCompile(`^FAIL\t\S+\t\d+\.\d+s$`)

// notATestResult are the prefixes of the lines go prints just before that FAIL
// line when the binary reached no result of its own: it never started
// ("fork/exec …", or "exec: …" when go could not find what to run), a signal
// ended it, or go itself gave up on it ("*** Test killed …: ran too long",
// "*** Test I/O incomplete …"). The FAIL line after one of them is go's
// bookkeeping, not a test's verdict.
var notATestResult = []string{"fork/exec ", "exec: ", "signal: ", "*** Test "}

// goSignalledTestBinary matches the two lines go writes when the test binary it
// spawned was terminated by a signal: the reason, then the FAIL summary for the
// package. The pairing is what makes the match evidence — a test that prints
// "signal: something" of its own accord has not been killed. There is no exit
// code for this: go uses 1, the same code an ordinary test failure uses.
var goSignalledTestBinary = regexp.MustCompile(`(?m)^signal: [^\n]+\nFAIL\b`)

// signalledBinaryCarry is how much tail the scanner must keep for the pattern
// above to be recognised when it straddles two writes. It is a bound on the
// pattern's span, not on a marker's length, because the middle is variable:
// "signal: killed" and "signal: segmentation fault (core dumped)" are both it.
const signalledBinaryCarry = 128

func newOutputScanner() *outputScanner {
	carry := signalledBinaryCarry
	for _, marker := range scannedMarkers {
		if len(marker) > carry {
			carry = len(marker)
		}
	}

	return &outputScanner{seen: make(map[string]bool, len(scannedMarkers)), carry: carry - 1}
}

func (s *outputScanner) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	window := s.tail + string(p)
	for _, marker := range scannedMarkers {
		if strings.Contains(window, marker) {
			s.seen[marker] = true
		}
	}
	if goSignalledTestBinary.MatchString(window) {
		s.signalled = true
	}
	s.scanLines(p)

	// Retain just enough of the tail that a marker straddling two writes is
	// still recognised on the next one.
	if len(window) > s.carry {
		window = window[len(window)-s.carry:]
	}
	s.tail = window

	return len(p), nil
}

// scanLines feeds p to the line-by-line state, ending a line at each '\n'.
// It splits with bytes.Cut, so each pass consumes p up to the next '\n' or
// to its end, and the loop always ends. The caller holds s.mu.
func (s *outputScanner) scanLines(p []byte) {
	for more := true; more; {
		var chunk []byte
		chunk, p, more = bytes.Cut(p, []byte{'\n'})
		if room := maxScannedLine - len(s.line); len(chunk) > room {
			chunk = chunk[:room]
			s.overflow = true
		}
		s.line = append(s.line, chunk...)
		if more {
			s.endLine()
		}
	}
}

// endLine judges the line just completed and makes it the previous one.
func (s *outputScanner) endLine() {
	l := bytes.TrimSuffix(s.line, []byte("\r"))
	if !s.overflow && goFailedTestRun.Match(l) && !hasAnyPrefix(s.prev, notATestResult) {
		s.failedRun = true
	}
	if len(s.first) == 0 && len(bytes.TrimSpace(l)) > 0 {
		s.first = append([]byte(nil), l...)
	}
	s.prev = append(s.prev[:0], l...)
	s.line = s.line[:0]
	s.overflow = false
}

func hasAnyPrefix(l []byte, prefixes []string) bool {
	for _, p := range prefixes {
		if bytes.HasPrefix(l, []byte(p)) {
			return true
		}
	}

	return false
}

// sawFailedTestRun reports whether go said a test binary it ran failed: the
// only thing that makes go test's exit 1 a detection.
func (s *outputScanner) sawFailedTestRun() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.failedRun
}

// firstLine is the first non-blank line of the output, or the unfinished line
// when none has ended, kept to maxScannedLine bytes, to say in the log what a
// run with no verdict printed.
func (s *outputScanner) firstLine() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case len(s.first) > 0:
		return string(s.first)
	case len(bytes.TrimSpace(s.line)) > 0:
		return string(s.line)
	default:
		return "(no output)"
	}
}

func (s *outputScanner) saw(marker string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.seen[marker]
}

// sawTestTimeout reports whether the test binary aborted on its own -timeout.
func (s *outputScanner) sawTestTimeout() bool {
	return s.saw(testTimeoutMarker)
}

// sawBuildFailure reports whether the package failed to build, so the mutant
// was never adjudicated.
func (s *outputScanner) sawBuildFailure() bool {
	return s.saw(buildFailureMarker)
}

// sawSignalledTestBinary reports whether go said the test binary it ran was
// terminated by a signal — an OOM kill under a memory cap, most often. That run
// reached no verdict, so it is neither a mutant the tests killed nor one they
// failed to kill.
func (s *outputScanner) sawSignalledTestBinary() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.signalled
}

// shutdownStatus returns the status to record for mutants that were
// in-flight when the run was cancelled. The choice is driven by the
// `unleash.on-shutdown-status` config key (CLI flag
// --on-shutdown-status). Unrecognised values fall back to NotCovered,
// the truthful default ("we never finished running this mutant").
func shutdownStatus() mutator.Status {
	v := configuration.Get[string](configuration.UnleashOnShutdownStatusKey)
	if s, ok := mutator.ParseShutdownStatus(v); ok {
		return s
	}

	return mutator.NotCovered
}

// vetOff disables the `go vet` subset that `go test` runs before it builds
// anything.
//
// That subset is not the compiler, and the difference matters here. Its `bools`
// analyzer reports a conjunction of equalities against distinct operands —
// `name == a && name == b` — as "suspect and", and `go test` turns that into
// `FAIL pkg [build failed]` even though `go build` accepts the file without a
// word. That shape is precisely what INVERT_LOGICAL produces from the very
// common `name == a || name == b`, so with vet on, a whole class of mutants
// could never reach a test binary.
//
// Every one of them is legal Go and a real change of behaviour: the mutated
// predicate is unsatisfiable where the original was not, and a suite that
// exercises either operand kills it. Refusing to GENERATE them would be the
// wrong fix — that removes from the corpus mutants the suite ought to be asked
// about, which is the one direction a mutation tool must never shrink in. What
// is wrong is asking a style analyzer whether a mutant may be adjudicated at
// all, so the analyzer is taken out of the loop instead. It also removes a vet
// pass from every mutant's build, on a tool whose cost is dominated by builds.
const vetOff = "-vet=off"

func (m *mutantExecutor) getTestArgs(overlay string, sel testRun) []string {
	// A mutant must be judged by tests that actually ran against it, never by a cached
	// result: -count=1 makes the run ineligible for Go's test cache.
	args := []string{"test", "-count=1", vetOff}
	if overlay != "" {
		args = append(args, "-overlay", overlay)
	}
	if m.buildTags != "" {
		args = append(args, buildTagsFlag, m.buildTags)
	}
	// -timeout is the run-only leash, and it is deliberately the tighter of the
	// two bounds: the Go toolchain starts it when the test binary starts, so a
	// slow compile cannot eat it. The context deadline in runTests sits above it
	// and covers compilation as well.
	args = append(args, "-timeout", m.testExecutionTime.String())
	args = append(args, "-failfast")

	if m.testCPU != 0 {
		args = append(args, "-cpu", fmt.Sprintf("%d", m.testCPU))
	}

	// An empty selection is the whole suite: no -run at all, exactly the command
	// that runs without selection.
	if len(sel.tests) > 0 {
		args = append(args, "-run", "^("+strings.Join(sel.tests, "|")+")$")
	}

	if m.integrationMode {
		return append(args, "./...")
	}

	return append(args, sel.pkgs...)
}

// run runs cmd until it exits or ctx is done. With a memory limit, it also
// ends cmd once its process group uses more than that, and returns what the
// group used then; otherwise it returns 0.
func run(ctx context.Context, cmd *exec.Cmd, memoryLimit uint64) (uint64, error) {
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	procgroup.Track(cmd)

	// Ensure cleanup happens regardless of how we exit
	defer func() {
		if cmd.Process != nil {
			// Always kill the process group to catch any child processes
			// This is safe even if the process already exited
			_ = procgroup.Kill(cmd)
			// Release OS resources
			_ = cmd.Process.Release()
		}
	}()

	watchCtx, stopWatching := context.WithCancel(ctx)
	overLimit := make(chan uint64, 1)
	if memoryLimit > 0 && MemoryLimitEnforced {
		go func() {
			overLimit <- watchMemory(watchCtx, cmd.Process.Pid, memoryLimit, memoryPollInterval,
				processGroups.of, func() { _ = procgroup.Kill(cmd) })
		}()
	} else {
		overLimit <- 0
	}

	// Monitor context cancellation in parallel with process execution
	done := make(chan error, 1)
	go func() {
		done <- cmd.Wait()
	}()

	var err error
	select {
	case <-ctx.Done():
		// Context cancelled/timed out - kill the entire process group
		// Do this BEFORE the parent process exits to catch children
		_ = procgroup.Kill(cmd)
		// Wait for the process to actually exit
		<-done
		err = ctx.Err()
	case err = <-done:
		// Process completed normally
	}
	stopWatching()

	return <-overLimit, err
}

// getTestFailedStatus maps a non-zero exit status to a verdict. It is reached
// only after runTests has ruled out the statuses that `go test` also folds into
// exit 1 — a test timeout, a build failure, and a test binary killed by a
// signal. Exit 1 is still not a detection on its own: the go command exits 1
// for anything that stops it, before or outside any test — a GOTMPDIR it
// cannot use, a module it cannot download, a package it cannot load, a test
// binary it cannot start. So a 1 is a kill only when failedRun says go
// reported a test binary that ran and failed (see goFailedTestRun); without
// that the run reached no verdict and is ERRORED. Status 2
// is what a test BINARY returns when it panics; `go test` does not surface it,
// but a direct binary invocation would, and it means the mutant was never
// adjudicated.
//
// A negative exit code is os/exec reporting a process that did not exit on its
// own but was terminated by a signal — an OOM kill, most often, since a mutant
// can turn ordinary code into an allocation bomb and a memory cap then kills the
// test process. That run produced no verdict, so it is neither a mutant the
// tests failed to kill nor one they killed.
func getTestFailedStatus(exitCode int, failedRun bool) mutator.Status {
	switch {
	case exitCode == 1 && failedRun:
		return mutator.Killed
	case exitCode == 1:
		return mutator.Errored
	case exitCode == 2:
		return mutator.NotViable
	case exitCode < 0:
		return mutator.Errored
	default:
		return mutator.Lived
	}
}
