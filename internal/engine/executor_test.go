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

package engine_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/go-gremlins/gremlins/internal/configuration"
	"github.com/go-gremlins/gremlins/internal/engine"
	"github.com/go-gremlins/gremlins/internal/engine/workerpool"
	"github.com/go-gremlins/gremlins/internal/gomodule"
	"github.com/go-gremlins/gremlins/internal/log"
	"github.com/go-gremlins/gremlins/internal/mutator"
)

func TestExecutorAppliesTheMutantThroughAnOverlay(t *testing.T) {
	t.Run("passes the mutant's overlay to go test, in the module", func(t *testing.T) {
		viperSet(map[string]any{configuration.UnleashDryRunKey: false})
		defer viperReset()
		overlayDir := t.TempDir()
		wdDealer := &dealerStub{fnGet: func(string) (string, error) { return overlayDir, nil }}
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, "pkg"), 0o750); err != nil {
			t.Fatal(err)
		}
		mod := gomodule.GoModule{Name: "example.com", Root: root, CallingDir: "pkg"}
		holder := &commandHolder{}
		mjd := engine.NewExecutorDealer(mod, wdDealer, expectedTimeout,
			engine.WithExecContext(fakeExecCommandSuccessWithHolder(holder)))
		overlay := filepath.Join(overlayDir, "overlay.json")
		mut := &mutantStub{
			status:  mutator.Runnable,
			mutType: mutator.ConditionalsBoundary,
			pkg:     "example.com/pkg",
			overlay: overlay,
		}
		outCh := make(chan mutator.Mutator, 1)
		wg := sync.WaitGroup{}
		wg.Add(1)
		mjd.NewExecutor(mut, outCh, &wg).Start(&workerpool.Worker{Name: "test", ID: 1})
		wg.Wait()
		gotDir := holder.cmd.Dir

		if !mut.applyCalled {
			t.Errorf("expected apply to be called")
		}
		wantDir := filepath.Join(root, "pkg")
		if gotDir != wantDir || mut.Workdir() != wantDir {
			t.Errorf("want go test and the mutant in the module's %s, got %s and %s", wantDir, gotDir, mut.Workdir())
		}
		if !strings.Contains(strings.Join(holder.args, " "), "-overlay "+overlay+" ") {
			t.Errorf("want -overlay %s, got %v", overlay, holder.args)
		}
		// os/exec passes the last of duplicate keys. An inherited PWD naming
		// another directory makes the go command resolve symlinks in its
		// working directory (macOS's /var), and the overlay keys stop matching.
		pwd := ""
		for _, v := range holder.cmd.Env {
			if strings.HasPrefix(v, "PWD=") {
				pwd = v
			}
		}
		if pwd != "PWD="+wantDir {
			t.Errorf("want PWD=%s, got %q", wantDir, pwd)
		}
		if got := (<-outCh).Status(); got != mutator.Lived {
			t.Errorf("got %s, want %s", got, mutator.Lived)
		}
	})

	t.Run("a mutant that cannot be applied is ERRORED, and reported", func(t *testing.T) {
		viperSet(map[string]any{configuration.UnleashDryRunKey: false})
		defer viperReset()
		wdDealer := newWdDealerStub(t)
		mod := gomodule.GoModule{Name: "example.com", Root: t.TempDir(), CallingDir: "."}
		holder := &commandHolder{}
		mjd := engine.NewExecutorDealer(mod, wdDealer, expectedTimeout,
			engine.WithExecContext(fakeExecCommandSuccessWithHolder(holder)))
		mut := &mutantStub{
			status:        mutator.Runnable,
			mutType:       mutator.ConditionalsBoundary,
			pkg:           "example.com",
			hasApplyError: true,
		}
		outCh := make(chan mutator.Mutator, 1)
		wg := sync.WaitGroup{}
		wg.Add(1)
		mjd.NewExecutor(mut, outCh, &wg).Start(&workerpool.Worker{Name: "test", ID: 1})
		wg.Wait()

		select {
		case got := <-outCh:
			if got.Status() != mutator.Errored {
				t.Errorf("got %s, want %s", got.Status(), mutator.Errored)
			}
		default:
			t.Fatal("the mutant was dropped from the results")
		}
		if holder.cmd != nil {
			t.Errorf("go test ran on a mutant that was not applied: %v", holder.args)
		}
	})
}

// A schemata run tests the mutants its binaries cannot judge in the worker's
// copy of the module, as it runs the binaries, so that no run shares the
// module with another.
func TestExecutorRunsInTheWorkersCopyUnderSchemata(t *testing.T) {
	viperSet(map[string]any{configuration.UnleashDryRunKey: false, configuration.UnleashSchemataKey: true})
	defer viperReset()
	overlayDir, copyDir := t.TempDir(), t.TempDir()
	wdDealer := &dealerStub{fnGet: func(string) (string, error) { return overlayDir, nil }}
	var asked []string
	copies := &dealerStub{fnGet: func(idf string) (string, error) {
		asked = append(asked, idf)

		return copyDir, nil
	}}
	mod := gomodule.GoModule{Name: "example.com", Root: t.TempDir(), CallingDir: "pkg"}
	holder := &commandHolder{}
	mjd := engine.NewExecutorDealer(mod, wdDealer, expectedTimeout,
		engine.WithExecContext(fakeExecCommandSuccessWithHolder(holder)), engine.WithModuleCopies(copies))
	overlay := filepath.Join(overlayDir, "overlay.json")
	mut := &mutantStub{status: mutator.Runnable, mutType: mutator.ConditionalsBoundary, pkg: "example.com/pkg", overlay: overlay}
	outCh := make(chan mutator.Mutator, 1)
	wg := sync.WaitGroup{}
	wg.Add(1)
	mjd.NewExecutor(mut, outCh, &wg).Start(&workerpool.Worker{Name: "test", ID: 1})
	wg.Wait()

	wantDir := filepath.Join(copyDir, "pkg")
	if holder.cmd == nil || holder.cmd.Dir != wantDir || mut.Workdir() != wantDir {
		t.Fatalf("want go test and the mutant in the copy's %s, got %v and %s", wantDir, holder.cmd, mut.Workdir())
	}
	if !slices.Equal(asked, []string{"test-1"}) {
		t.Errorf("copies asked for %q, want the worker's own", asked)
	}
	if !strings.Contains(strings.Join(holder.args, " "), "-overlay "+overlay+" ") {
		t.Errorf("want -overlay %s, got %v", overlay, holder.args)
	}
}

func TestExecutorPanicsWithoutAModuleCopy(t *testing.T) {
	viperSet(map[string]any{configuration.UnleashDryRunKey: false, configuration.UnleashSchemataKey: true})
	defer viperReset()
	logged := &bytes.Buffer{}
	log.Init(logged, logged)
	defer log.Reset()
	copies := &dealerStub{fnGet: func(string) (string, error) { return "", errors.New("no space left") }}
	mod := gomodule.GoModule{Name: "example.com", Root: t.TempDir(), CallingDir: "."}
	mjd := engine.NewExecutorDealer(mod, newWdDealerStub(t), expectedTimeout,
		engine.WithExecContext(fakeExecCommandSuccess), engine.WithModuleCopies(copies))
	mut := &mutantStub{status: mutator.Runnable, mutType: mutator.ConditionalsBoundary, pkg: "example.com"}
	wg := sync.WaitGroup{}
	wg.Add(1)

	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "no space left") {
			t.Errorf("want a panic naming the error, got %v", r)
		}
		if !strings.Contains(logged.String(), "failed to get the module copy of worker test-1") {
			t.Errorf("the log does not name the worker: %q", logged.String())
		}
	}()
	mjd.NewExecutor(mut, make(chan mutator.Mutator, 1), &wg).Start(&workerpool.Worker{Name: "test", ID: 1})
}

func TestExecutorPanicsWithoutAWorkerDirectory(t *testing.T) {
	viperSet(map[string]any{configuration.UnleashDryRunKey: false})
	defer viperReset()
	logged := &bytes.Buffer{}
	log.Init(logged, logged)
	defer log.Reset()
	wdDealer := &dealerStub{fnGet: func(string) (string, error) { return "", errors.New("no space left") }}
	mod := gomodule.GoModule{Name: "example.com", Root: t.TempDir(), CallingDir: "."}
	mjd := engine.NewExecutorDealer(mod, wdDealer, expectedTimeout, engine.WithExecContext(fakeExecCommandSuccess))
	mut := &mutantStub{status: mutator.Runnable, mutType: mutator.ConditionalsBoundary, pkg: "example.com"}
	wg := sync.WaitGroup{}
	wg.Add(1)

	defer func() {
		if r := recover(); r == nil || !strings.Contains(fmt.Sprint(r), "no space left") {
			t.Errorf("want a panic naming the error, got %v", r)
		}
		if !strings.Contains(logged.String(), "failed to get working directory for worker test-1") {
			t.Errorf("the log does not name the worker: %q", logged.String())
		}
	}()
	mjd.NewExecutor(mut, make(chan mutator.Mutator, 1), &wg).Start(&workerpool.Worker{Name: "test", ID: 1})
}

type execContext = func(ctx context.Context, name string, args ...string) *exec.Cmd

func TestMutatorTestExecution(t *testing.T) {
	testCases := []struct {
		testResult    execContext
		name          string
		mutantStatus  mutator.Status
		wantMutStatus mutator.Status
		// wantLog is what the log must say of a run with no verdict; a
		// run with one must log no "reached no verdict" at all.
		wantLog string
	}{
		{
			name:          "it skips NOT_COVERED",
			testResult:    fakeExecCommandSuccess,
			mutantStatus:  mutator.NotCovered,
			wantMutStatus: mutator.NotCovered,
		},
		{
			name:          "if tests pass then mutation is LIVED",
			testResult:    fakeExecCommandSuccess,
			mutantStatus:  mutator.Runnable,
			wantMutStatus: mutator.Lived,
		},
		{
			name:          "if tests fails then mutation is KILLED",
			testResult:    fakeExecCommandTestsFailure,
			mutantStatus:  mutator.Runnable,
			wantMutStatus: mutator.Killed,
		},
		{
			// go exits 1 for this exactly as it does for a failing test, but no
			// test ran, so nothing detected the mutant.
			name:          "if go fails before any test runs then mutation is ERRORED",
			testResult:    fakeExecCommandGoFailure,
			mutantStatus:  mutator.Runnable,
			wantMutStatus: mutator.Errored,
			wantLog:       "reached no verdict: go test exited 1, but no test binary ran and failed",
		},
		{
			name:          "if build fails then mutation is BUILD FAILED",
			testResult:    fakeExecCommandBuildFailure,
			mutantStatus:  mutator.Runnable,
			wantMutStatus: mutator.NotViable,
		},
		{
			// go exits 1 for this exactly as it does for a failing assertion, so the
			// mutant would otherwise be credited to the test suite that never judged it.
			name:          "if the test binary was signalled then mutation is ERRORED",
			testResult:    fakeExecCommandSignalledTestBinary,
			mutantStatus:  mutator.Runnable,
			wantMutStatus: mutator.Errored,
			wantLog:       "reached no verdict: the test binary was terminated by a signal",
		},
		{
			// The run-phase timeout marker is evidence only alongside a child
			// that FAILED. A child that printed it and then exited 0 adjudicated
			// the mutant, whatever it said on the way, and reading its output
			// alone would move a survivor out of the LIVED column and into a
			// timeout one — where a consumer that credits run-phase timeouts
			// would then pay the suite for it.
			name:          "if the child prints the timeout marker and still succeeds, mutation is LIVED",
			testResult:    fakeExecCommandMarkerThenSuccess,
			mutantStatus:  mutator.Runnable,
			wantMutStatus: mutator.Lived,
		},
	}
	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			viperSet(map[string]any{configuration.UnleashDryRunKey: false})
			defer viperReset()
			logged := &bytes.Buffer{}
			log.Init(logged, logged)
			defer log.Reset()
			wdDealer := newWdDealerStub(t)
			holder := &commandHolder{}
			mod := gomodule.GoModule{
				Name:       "example.com",
				Root:       ".",
				CallingDir: ".",
			}
			mjd := engine.NewExecutorDealer(mod, wdDealer, expectedTimeout,
				engine.WithExecContext(fakeExecCommandWithHolder(holder, tc.testResult)),
			)
			mut := &mutantStub{
				status:  tc.mutantStatus,
				mutType: mutator.ConditionalsBoundary,
				pkg:     "example.com",
			}
			outCh := make(chan mutator.Mutator)
			wg := sync.WaitGroup{}
			wg.Add(1)
			executor := mjd.NewExecutor(mut, outCh, &wg)
			w := &workerpool.Worker{
				Name: "test",
				ID:   1,
			}

			var got mutator.Mutator
			mutex := sync.RWMutex{}
			go func() {
				mutex.Lock()
				defer mutex.Unlock()
				got = <-outCh
				close(outCh)
			}()
			executor.Start(w)
			wg.Wait()

			mutex.RLock()
			defer mutex.RUnlock()

			if got.Status() != tc.wantMutStatus {
				t.Errorf("expected mutation to be %v, but got: %v", tc.wantMutStatus, got.Status())
			}
			switch {
			case tc.wantLog != "" && !strings.Contains(logged.String(), tc.wantLog):
				t.Errorf("the log does not say %q:\n%s", tc.wantLog, logged.String())
			case tc.wantLog == "" && strings.Contains(logged.String(), "reached no verdict"):
				t.Errorf("a run with a verdict logged no verdict:\n%s", logged.String())
			}
			if tc.mutantStatus != mutator.NotCovered {
				goTmpDirEnv := fmt.Sprintf("GOTMPDIR=%s", wdDealer.WorkDir())
				// The last GOTMPDIR is the one the child gets (os/exec keeps
				// the last of duplicate keys), and an earlier one is the
				// inherited value, which a gremlins run over gremlins sets.
				actualGoTmpDir := ""
				for _, v := range holder.cmd.Env {
					if strings.HasPrefix(v, "GOTMPDIR=") {
						actualGoTmpDir = v
					}
				}
				if goTmpDirEnv != actualGoTmpDir {
					t.Errorf("expected GOTMPDIR to be %s, got %s", goTmpDirEnv, actualGoTmpDir)
				}
			}
		})
	}
}

const expectedTimeout = 10 * time.Second

type commandHolder struct {
	cmd     *exec.Cmd
	command string
	args    []string
	timeout time.Duration
	m       sync.Mutex
}

func TestMutatorRun(t *testing.T) {
	testCases := []struct {
		name               string
		pkg                string
		callDir            string
		tags               string
		wantPath           string
		timeoutMax         string
		compileAllowance   string
		timeoutCoefficient int
		timeoutMin         time.Duration
		// wantExecutionTime, when non-zero, is the per-mutant timeout the run
		// must end up with, overriding the coefficient-derived expectation.
		wantExecutionTime time.Duration
		intMode           bool
	}{
		{
			name:     "normal mode",
			intMode:  false,
			pkg:      "example.com/my/package",
			callDir:  "test/dir",
			tags:     "tag1,t1g2",
			wantPath: "example.com/my/package",
		},
		{
			name:     "integration mode",
			intMode:  true,
			pkg:      "example.com/my/package",
			callDir:  "test/dir",
			tags:     "tag1,t1g2",
			wantPath: "./...",
		},
		{
			name:               "it can override timeout coefficient",
			timeoutCoefficient: 4,
			pkg:                "example.com/my/package",
			callDir:            "test/dir",
			tags:               "tag1,t1g2",
			wantPath:           "example.com/my/package",
		},
		{
			// The floor is under the product, not under the baseline: a
			// suite fast enough that coefficient x elapsed is shorter
			// than any mutant can finish in would otherwise report
			// timeouts for mutants that terminate.
			name:               "a timeout-min raises a bound the coefficient made too tight",
			timeoutCoefficient: 1,
			timeoutMin:         90 * time.Second,
			wantExecutionTime:  90 * time.Second,
			pkg:                "example.com/my/package",
			callDir:            "test/dir",
			tags:               "tag1,t1g2",
			wantPath:           "example.com/my/package",
		},
		{
			// And it is a floor, not an override: a coefficient that
			// already produces a longer bound keeps it.
			name:               "a timeout-min below the coefficient's bound changes nothing",
			timeoutCoefficient: 4,
			timeoutMin:         time.Nanosecond,
			pkg:                "example.com/my/package",
			callDir:            "test/dir",
			tags:               "tag1,t1g2",
			wantPath:           "example.com/my/package",
		},
		{
			// The whole point of the ceiling: 4 x 10s would be 40s, and a mutant
			// that never terminates gets 40s to exhaust the machine. The cap
			// takes it to 15s regardless of how slow the package's tests are.
			name:               "it caps the timeout at timeout-max",
			timeoutCoefficient: 4,
			timeoutMax:         "15s",
			wantExecutionTime:  15 * time.Second,
			pkg:                "example.com/my/package",
			callDir:            "test/dir",
			tags:               "tag1,t1g2",
			wantPath:           "example.com/my/package",
		},
		{
			// A ceiling above the derived timeout must not pull it UP: the cap
			// bounds the worst case, it does not set the timeout.
			name:               "a timeout-max above the derived timeout leaves it alone",
			timeoutCoefficient: 4,
			timeoutMax:         "2m",
			wantExecutionTime:  40 * time.Second,
			pkg:                "example.com/my/package",
			callDir:            "test/dir",
			tags:               "tag1,t1g2",
			wantPath:           "example.com/my/package",
		},
		{
			// An unparseable ceiling falls back to the derived timeout. It is
			// reported on stderr rather than swallowed, but it must not abort a
			// run or silently become zero — a zero timeout would kill every
			// mutant instantly and report the package as perfectly tested.
			name:              "a malformed timeout-max is ignored",
			timeoutMax:        "fifteen seconds",
			wantExecutionTime: expectedTimeout * engine.DefaultTimeoutCoefficient,
			pkg:               "example.com/my/package",
			callDir:           "test/dir",
			tags:              "tag1,t1g2",
			wantPath:          "example.com/my/package",
		},
		{
			name:              "a non-positive timeout-max is ignored",
			timeoutMax:        "0s",
			wantExecutionTime: expectedTimeout * engine.DefaultTimeoutCoefficient,
			pkg:               "example.com/my/package",
			callDir:           "test/dir",
			tags:              "tag1,t1g2",
			wantPath:          "example.com/my/package",
		},
		{
			// The floor and the ceiling are applied in that order, so a pair
			// that contradicts each other resolves to the ceiling rather than
			// to whichever flag was read last. Neither flag's own tests can
			// see this: it exists only because this fork carries both.
			name:               "a timeout-max below a timeout-min wins",
			timeoutCoefficient: 1,
			timeoutMin:         90 * time.Second,
			timeoutMax:         "15s",
			wantExecutionTime:  15 * time.Second,
			pkg:                "example.com/my/package",
			callDir:            "test/dir",
			tags:               "tag1,t1g2",
			wantPath:           "example.com/my/package",
		},
		{
			// The compile allowance moves the context deadline and must leave
			// the run bound alone: it buys time for compiling, not for running.
			name:             "compile-allowance extends the deadline but not the run bound",
			compileAllowance: "3m",
			pkg:              "example.com/my/package",
			callDir:          "test/dir",
			tags:             "tag1,t1g2",
			wantPath:         "example.com/my/package",
		},
		{
			name:             "a malformed compile-allowance falls back to the default",
			compileAllowance: "three minutes",
			pkg:              "example.com/my/package",
			callDir:          "test/dir",
			tags:             "tag1,t1g2",
			wantPath:         "example.com/my/package",
		},
		{
			name:             "a non-positive compile-allowance falls back to the default",
			compileAllowance: "0s",
			pkg:              "example.com/my/package",
			callDir:          "test/dir",
			tags:             "tag1,t1g2",
			wantPath:         "example.com/my/package",
		},
	}
	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			settings := map[string]any{
				configuration.UnleashIntegrationMode: tc.intMode,
				configuration.UnleashTagsKey:         tc.tags,
			}
			if tc.timeoutCoefficient != 0 {
				settings[configuration.UnleashTimeoutCoefficientKey] = tc.timeoutCoefficient
			}
			if tc.timeoutMin != 0 {
				settings[configuration.UnleashTimeoutMinKey] = tc.timeoutMin
			}
			if tc.timeoutMax != "" {
				settings[configuration.UnleashTimeoutMaxKey] = tc.timeoutMax
			}
			if tc.compileAllowance != "" {
				settings[configuration.UnleashCompileAllowanceKey] = tc.compileAllowance
			}
			viperSet(settings)
			defer viperReset()

			mod := gomodule.GoModule{
				Name:       "example.com",
				Root:       ".",
				CallingDir: tc.callDir,
			}
			wdDealer := newWdDealerStub(t)
			holder := &commandHolder{}
			mjd := engine.NewExecutorDealer(mod, wdDealer, expectedTimeout,
				engine.WithExecContext(fakeExecCommandSuccessWithHolder(holder)))
			mut := &mutantStub{
				status:  mutator.Runnable,
				mutType: mutator.ConditionalsBoundary,
				pkg:     tc.pkg,
			}
			outCh := make(chan mutator.Mutator)
			wg := sync.WaitGroup{}
			wg.Add(1)
			executor := mjd.NewExecutor(mut, outCh, &wg)
			w := &workerpool.Worker{
				Name: "test",
				ID:   1,
			}
			go func() {
				<-outCh
				close(outCh)
			}()
			executor.Start(w)
			wg.Wait()

			// -timeout carries the run bound verbatim. Nothing is added to it:
			// the whole point is that the leash Go enforces on the test RUN is
			// the tighter of the two bounds, so a slow compile cannot eat it.
			wantRunBound := expectedTimeout * engine.DefaultTimeoutCoefficient
			if tc.timeoutCoefficient != 0 {
				wantRunBound = expectedTimeout * time.Duration(tc.timeoutCoefficient)
			}
			if tc.wantExecutionTime != 0 {
				wantRunBound = tc.wantExecutionTime
			}
			want := fmt.Sprintf("go test -count=1 -vet=off -tags %s -timeout %s -failfast %s", tc.tags, wantRunBound, tc.wantPath)
			got := fmt.Sprintf("go %v", strings.Join(holder.args, " "))

			if !cmp.Equal(got, want) {
				t.Errorf("\n+ %s\n- %s\n", got, want)
			}

			// The context deadline is the backstop: the run bound PLUS the
			// compile allowance, so compilation is charged to it and not to the
			// run bound above.
			wantAllowance := engine.DefaultCompileAllowance
			if tc.compileAllowance != "" {
				parsed, err := time.ParseDuration(tc.compileAllowance)
				if err == nil && parsed > 0 {
					wantAllowance = parsed
				}
			}
			wantDeadline := wantRunBound + wantAllowance
			// The deadline is read after the context is created, so a little of
			// it has already elapsed; only scheduling slack is tolerated.
			const deadlineSlack = 2 * time.Second
			if d := absTimeDiff(holder.timeout, wantDeadline); d > deadlineSlack {
				t.Errorf("expected the context deadline to be %s (run bound %s + compile allowance %s), got %s",
					wantDeadline, wantRunBound, wantAllowance, holder.timeout)
			}
		})
	}
}

func TestCPU(t *testing.T) {
	testCases := []struct {
		name        string
		testCPU     int
		wantTestCPU int
		intMode     bool
		cpuPresent  bool
	}{
		{
			name:       "default normal mode doesn't set CPU",
			cpuPresent: false,
		},
		{
			name:       "default integration mode doesn't set CPU",
			intMode:    true,
			cpuPresent: false,
		},
		{
			name:        "normal mode can override CPU",
			testCPU:     1,
			wantTestCPU: 1,
			cpuPresent:  true,
		},
		{
			name:        "integration mode overrides CPU to half",
			intMode:     true,
			testCPU:     2,
			wantTestCPU: 1,
			cpuPresent:  true,
		},
	}
	for _, tc := range testCases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			viperSet(map[string]any{
				configuration.UnleashIntegrationMode: tc.intMode,
				configuration.UnleashTestCPUKey:      tc.testCPU,
			})
			defer viperReset()

			mod := gomodule.GoModule{
				Name:       "example.com",
				Root:       ".",
				CallingDir: ".",
			}
			wdDealer := newWdDealerStub(t)
			holder := &commandHolder{}
			mjd := engine.NewExecutorDealer(mod, wdDealer, expectedTimeout,
				engine.WithExecContext(fakeExecCommandSuccessWithHolder(holder)))
			mut := &mutantStub{
				status:  mutator.Runnable,
				mutType: mutator.ConditionalsBoundary,
				pkg:     "test",
			}
			outCh := make(chan mutator.Mutator)
			wg := sync.WaitGroup{}
			wg.Add(1)
			executor := mjd.NewExecutor(mut, outCh, &wg)
			w := &workerpool.Worker{
				Name: "test",
				ID:   1,
			}
			go func() {
				<-outCh
				close(outCh)
			}()
			executor.Start(w)
			wg.Wait()

			for _, arg := range holder.args {
				if !tc.cpuPresent && strings.Contains(arg, "-cpu") {
					t.Fatalf("didn't expect to have -cpu flag")
				}
				if !tc.cpuPresent {
					return
				}
				got := fmt.Sprintf("go %v", strings.Join(holder.args, " "))
				cpuFlag := fmt.Sprintf("-cpu %d", tc.wantTestCPU)
				if strings.Contains(got, cpuFlag) {
					// PASS
					return
				}
				t.Fatalf("want flag %q, got args %s", cpuFlag, holder.args)
			}

		})
	}
}

func absTimeDiff(a, b time.Duration) time.Duration {
	if a > b {
		return a - b
	}

	return b - a
}

func TestCoverageProcessSuccess(_ *testing.T) {
	if os.Getenv("GO_TEST_PROCESS") != "1" {
		return
	}
	os.Exit(0) // skipcq: RVV-A0003
}

// TestProcessTestsFailure prints what go test prints for a failing test, and
// exits as go does: an exit 1 alone is no kill.
func TestProcessTestsFailure(_ *testing.T) {
	if os.Getenv("GO_TEST_PROCESS") != "1" {
		return
	}
	fmt.Fprint(os.Stdout, "--- FAIL: TestX (0.00s)\n    x_test.go:9: boom\nFAIL\nFAIL\texample.com\t0.005s\nFAIL\n")
	os.Exit(1) // skipcq: RVV-A0003
}

// TestProcessGoFailure is go failing before any test runs: exit 1, no test
// binary.
func TestProcessGoFailure(_ *testing.T) {
	if os.Getenv("GO_TEST_PROCESS") != "1" {
		return
	}
	fmt.Fprint(os.Stdout, "go: creating work dir: stat /nonexistent: no such file or directory\n")
	os.Exit(1) // skipcq: RVV-A0003
}

// TestProcessMarkerThenSuccess is the child-process entry point that prints the
// bytes a timed-out test binary prints and then exits 0.
func TestProcessMarkerThenSuccess(_ *testing.T) {
	if os.Getenv("GO_TEST_PROCESS") != "1" {
		return
	}
	fmt.Fprintln(os.Stdout, "panic: test timed out after 10m0s")
	os.Exit(0) // skipcq: RVV-A0003
}

func TestProcessBuildFailure(_ *testing.T) {
	if os.Getenv("GO_TEST_PROCESS") != "1" {
		return
	}
	os.Exit(2) // skipcq: RVV-A0003
}

func TestProcessSignalledTestBinary(_ *testing.T) {
	if os.Getenv("GO_TEST_PROCESS") != "1" {
		return
	}
	fmt.Fprint(os.Stdout, "signal: killed\nFAIL\texample.com\t2.991s\nFAIL\n")
	os.Exit(1) // skipcq: RVV-A0003
}

// TestProcessSleep is the child-process entry point used by the
// SIGTERM-shutdown tests: it sleeps long enough that the parent ctx
// will cancel it. ExecCommandContext kills the process tree on ctx
// cancellation, so this child will exit non-zero (signal kill) and
// the parent ctx.Err() will be non-nil.
func TestProcessSleep(_ *testing.T) {
	if os.Getenv("GO_TEST_PROCESS") != "1" {
		return
	}
	time.Sleep(30 * time.Second)
	os.Exit(0) // skipcq: RVV-A0003 — only reached if no one cancels us
}

func fakeExecCommandSleep(ctx context.Context, command string, args ...string) *exec.Cmd {
	cs := []string{"-test.run=TestProcessSleep", "--", command}
	cs = append(cs, args...)

	return getCmd(ctx, cs)
}

// TestShutdownMidRun pins the fix for the bug where a SIGTERM from a CI
// runner during `gremlins unleash` caused mutants that were still being
// tested to be recorded as LIVED. The expected behaviour now: when the
// engine's root ctx is cancelled mid-run, in-flight mutants are reported
// with the status configured via --on-shutdown-status (default
// not-run -> mutator.NotCovered), never LIVED.
func TestShutdownMidRun(t *testing.T) {
	cases := []struct {
		name       string
		flagValue  string
		wantStatus mutator.Status
	}{
		{name: "default not-run maps to NotCovered", flagValue: "not-run", wantStatus: mutator.NotCovered},
		{name: "timed-out maps to TimedOut", flagValue: "timed-out", wantStatus: mutator.TimedOut},
		{name: "lived preserves legacy behaviour for opt-in", flagValue: "lived", wantStatus: mutator.Lived},
	}
	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			viperSet(map[string]any{
				configuration.UnleashDryRunKey:           false,
				configuration.UnleashOnShutdownStatusKey: tc.flagValue,
			})
			defer viperReset()

			wdDealer := newWdDealerStub(t)
			mod := gomodule.GoModule{Name: "example.com", Root: ".", CallingDir: "."}
			mjd := engine.NewExecutorDealer(mod, wdDealer, expectedTimeout,
				engine.WithExecContext(fakeExecCommandSleep),
			)
			runCtx, cancel := context.WithCancel(context.Background())
			mjd.SetRunCtx(runCtx)

			mut := &mutantStub{
				status:  mutator.Runnable,
				mutType: mutator.ConditionalsBoundary,
				pkg:     "example.com",
			}
			outCh := make(chan mutator.Mutator, 1)
			wg := sync.WaitGroup{}
			wg.Add(1)
			executor := mjd.NewExecutor(mut, outCh, &wg)
			w := &workerpool.Worker{Name: "test", ID: 1}

			// Cancel the run a short moment after the executor starts, so
			// the test subprocess is killed mid-flight.
			go func() {
				time.Sleep(100 * time.Millisecond)
				cancel()
			}()
			executor.Start(w)
			wg.Wait()

			select {
			case got := <-outCh:
				if got.Status() != tc.wantStatus {
					t.Fatalf("shutdown-mid-run: want %v, got %v", tc.wantStatus, got.Status())
				}
			case <-time.After(5 * time.Second):
				t.Fatal("executor never wrote to outCh")
			}
		})
	}
}

func TestMutatorRunInTheCorrectFolder(t *testing.T) {
	t.Run("mutation should run in the correct folder", func(t *testing.T) {
		callingDir := "test/dir"
		mod := gomodule.GoModule{
			Name:       "example.com",
			Root:       ".",
			CallingDir: callingDir,
		}
		wdDealer := newWdDealerStub(t)
		holder := &commandHolder{}
		mjd := engine.NewExecutorDealer(mod, wdDealer, expectedTimeout,
			engine.WithExecContext(fakeExecCommandSuccessWithHolder(holder)))
		mut := &mutantStub{
			status:  mutator.Runnable,
			mutType: mutator.ConditionalsBoundary,
			pkg:     "example.com/my/package",
		}
		outCh := make(chan mutator.Mutator)
		wg := sync.WaitGroup{}
		wg.Add(1)
		executor := mjd.NewExecutor(mut, outCh, &wg)
		w := &workerpool.Worker{
			Name: "test",
			ID:   1,
		}
		go func() {
			<-outCh
			close(outCh)
		}()
		executor.Start(w)
		wg.Wait()

		if mut.Workdir() != holder.cmd.Dir {
			t.Errorf("expected working dir to be %s, got %s", holder.cmd.Dir, mut.Workdir())
		}
	})
	t.Run("integration mode: mutation should run in the module root folder", func(t *testing.T) {
		viperSet(map[string]any{
			configuration.UnleashIntegrationMode: true,
		})
		defer viperReset()
		callingDir := "test/dir"
		mod := gomodule.GoModule{
			Name:       "example.com",
			Root:       ".",
			CallingDir: callingDir,
		}
		wantRootDir, err := filepath.Abs(".")
		if err != nil {
			t.Fatal(err)
		}
		wdDealer := newWdDealerStub(t)

		holder := &commandHolder{}
		mjd := engine.NewExecutorDealer(mod, wdDealer, expectedTimeout,
			engine.WithExecContext(fakeExecCommandSuccessWithHolder(holder)))
		mut := &mutantStub{
			status:  mutator.Runnable,
			mutType: mutator.ConditionalsBoundary,
			pkg:     "example.com/my/package",
		}
		outCh := make(chan mutator.Mutator)
		wg := sync.WaitGroup{}
		wg.Add(1)
		executor := mjd.NewExecutor(mut, outCh, &wg)
		w := &workerpool.Worker{
			Name: "test",
			ID:   1,
		}
		go func() {
			<-outCh
			close(outCh)
		}()
		executor.Start(w)
		wg.Wait()

		if wantRootDir != holder.cmd.Dir {
			t.Errorf("expected working dir to be %q, got %q", wantRootDir, holder.cmd.Dir)
		}
	})
}

func fakeExecCommandSuccess(ctx context.Context, command string, args ...string) *exec.Cmd {
	cs := []string{"-test.run=TestCoverageProcessSuccess", "--", command}
	cs = append(cs, args...)
	// #nosec G204 G702 - We are in tests, we don't care
	cmd := exec.CommandContext(ctx, os.Args[0], cs...)
	// ThreadSanitizer sleeps for a second on the way out of every
	// race-instrumented process, so that a race in a thread still finishing is
	// still reported. A helper process is a stand-in that prints a fixed answer
	// and exits, and a suite starts many of them; there is nothing here for the
	// sleep to catch, and paying it turns a seconds-long package into a
	// minutes-long one under -race.
	cmd.Env = []string{"GO_TEST_PROCESS=1", "GORACE=atexit_sleep_ms=0"}

	return cmd
}

func fakeExecCommandSuccessWithHolder(got *commandHolder) execContext {
	return func(ctx context.Context, command string, args ...string) *exec.Cmd {
		dl, _ := ctx.Deadline()
		got.m.Lock()
		defer got.m.Unlock()

		cs := []string{"-test.run=TestCoverageProcessSuccess", "--", command}
		cs = append(cs, args...)
		cmd := getCmd(ctx, cs)

		got.cmd = cmd
		got.command = command
		got.args = args
		got.timeout = time.Until(dl)

		return cmd
	}
}

func fakeExecCommandWithHolder(got *commandHolder, fakeCmd func(ctx context.Context, command string, args ...string) *exec.Cmd) execContext {
	return func(ctx context.Context, command string, args ...string) *exec.Cmd {
		dl, _ := ctx.Deadline()
		got.m.Lock()
		defer got.m.Unlock()

		cmd := fakeCmd(ctx, command, args...)
		got.cmd = cmd
		got.command = command
		got.args = args
		got.timeout = time.Until(dl)

		return cmd
	}
}

func fakeExecCommandTestsFailure(ctx context.Context, command string, args ...string) *exec.Cmd {
	cs := []string{"-test.run=TestProcessTestsFailure", "--", command}
	cs = append(cs, args...)

	return getCmd(ctx, cs)
}

func fakeExecCommandGoFailure(ctx context.Context, command string, args ...string) *exec.Cmd {
	cs := []string{"-test.run=TestProcessGoFailure", "--", command}
	cs = append(cs, args...)

	return getCmd(ctx, cs)
}

func fakeExecCommandSignalledTestBinary(ctx context.Context, command string, args ...string) *exec.Cmd {
	cs := []string{"-test.run=TestProcessSignalledTestBinary", "--", command}
	cs = append(cs, args...)

	return getCmd(ctx, cs)
}

func fakeExecCommandMarkerThenSuccess(ctx context.Context, command string, args ...string) *exec.Cmd {
	cs := []string{"-test.run=TestProcessMarkerThenSuccess", "--", command}
	cs = append(cs, args...)

	return getCmd(ctx, cs)
}

func fakeExecCommandBuildFailure(ctx context.Context, command string, args ...string) *exec.Cmd {
	cs := []string{"-test.run=TestProcessBuildFailure", "--", command}
	cs = append(cs, args...)

	return getCmd(ctx, cs)
}

func getCmd(ctx context.Context, cs []string) *exec.Cmd {
	// #nosec G204 G702 - We are in tests, we don't care
	cmd := exec.CommandContext(ctx, os.Args[0], cs...)
	// ThreadSanitizer sleeps for a second on the way out of every
	// race-instrumented process, so that a race in a thread still finishing is
	// still reported. A helper process is a stand-in that prints a fixed answer
	// and exits, and a suite starts many of them; there is nothing here for the
	// sleep to catch, and paying it turns a seconds-long package into a
	// minutes-long one under -race.
	cmd.Env = []string{"GO_TEST_PROCESS=1", "GORACE=atexit_sleep_ms=0"}

	return cmd
}

// A test command that never starts reached no verdict: reporting it as LIVED
// would send the reader after a missing test for a run that tested nothing.
func TestTestRunThatCannotStartIsErrored(t *testing.T) {
	viperSet(map[string]any{configuration.UnleashDryRunKey: false})
	defer viperReset()

	out := &bytes.Buffer{}
	log.Init(out, out)
	defer log.Reset()

	wdDealer := newWdDealerStub(t)
	mod := gomodule.GoModule{Name: "example.com", Root: ".", CallingDir: "."}
	mjd := engine.NewExecutorDealer(mod, wdDealer, expectedTimeout,
		engine.WithExecContext(fakeExecCommandCannotStart))
	mut := &mutantStub{status: mutator.Runnable, mutType: mutator.ConditionalsBoundary, pkg: "example.com"}

	outCh := make(chan mutator.Mutator, 1)
	wg := sync.WaitGroup{}
	wg.Add(1)
	mjd.NewExecutor(mut, outCh, &wg).Start(&workerpool.Worker{Name: "test", ID: 1})
	wg.Wait()

	if got := (<-outCh).Status(); got != mutator.Errored {
		t.Errorf("want %s, got %s", mutator.Errored, got)
	}
	if !strings.Contains(out.String(), "could not start") {
		t.Errorf("want the start failure logged, got %q", out.String())
	}
}

func fakeExecCommandCannotStart(ctx context.Context, _ string, _ ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "gremlins-test-command-that-does-not-exist")
}
