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

package engine_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/go-gremlins/gremlins/internal/configuration"
	"github.com/go-gremlins/gremlins/internal/engine"
	"github.com/go-gremlins/gremlins/internal/engine/workerpool"
	"github.com/go-gremlins/gremlins/internal/gomodule"
	"github.com/go-gremlins/gremlins/internal/log"
	"github.com/go-gremlins/gremlins/internal/mutator"
)

// fakeExecSequence runs each call's command from cmds in turn, repeating the
// last, and counts the calls.
func fakeExecSequence(calls *atomic.Int32, cmds ...execContext) execContext {
	return func(ctx context.Context, command string, args ...string) *exec.Cmd {
		i := int(calls.Add(1)) - 1

		return cmds[min(i, len(cmds)-1)](ctx, command, args...)
	}
}

// TestRecheckKills runs the legacy executor's mutant with --recheck-kills on
// and off, against test runs that fail, pass, or fail once and then pass.
func TestRecheckKills(t *testing.T) {
	testCases := []struct {
		name      string
		runs      []execContext
		wantLog   string
		want      mutator.Status
		wantCalls int32
		recheck   bool
	}{
		{
			name:      "off, a failing run is KILLED after one run",
			runs:      []execContext{fakeExecCommandTestsFailure, fakeExecCommandSuccess},
			want:      mutator.Killed,
			wantCalls: 1,
		},
		{
			name:      "on, a kill that repeats is KILLED",
			recheck:   true,
			runs:      []execContext{fakeExecCommandTestsFailure},
			want:      mutator.Killed,
			wantCalls: 2,
		},
		{
			name:      "on, a kill that does not repeat is ERRORED",
			recheck:   true,
			runs:      []execContext{fakeExecCommandTestsFailure, fakeExecCommandSuccess},
			want:      mutator.Errored,
			wantCalls: 2,
			wantLog:   "was KILLED, then LIVED when its tests ran again",
		},
		{
			name:      "on, a mutant that lived is not run again",
			recheck:   true,
			runs:      []execContext{fakeExecCommandSuccess, fakeExecCommandTestsFailure},
			want:      mutator.Lived,
			wantCalls: 1,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			viperSet(map[string]any{
				configuration.UnleashDryRunKey:       false,
				configuration.UnleashRecheckKillsKey: tc.recheck,
			})
			defer viperReset()
			logged := &bytes.Buffer{}
			log.Init(logged, logged)
			defer log.Reset()
			var calls atomic.Int32
			mod := gomodule.GoModule{Name: "example.com", Root: ".", CallingDir: "."}
			mjd := engine.NewExecutorDealer(mod, newWdDealerStub(t), expectedTimeout,
				engine.WithExecContext(fakeExecSequence(&calls, tc.runs...)))
			mut := &mutantStub{status: mutator.Runnable, mutType: mutator.ConditionalsBoundary, pkg: "example.com"}
			outCh := make(chan mutator.Mutator, 1)
			wg := sync.WaitGroup{}
			wg.Add(1)
			mjd.NewExecutor(mut, outCh, &wg).Start(&workerpool.Worker{Name: "test", ID: 1})
			wg.Wait()

			if got := (<-outCh).Status(); got != tc.want {
				t.Errorf("want %v, got %v", tc.want, got)
			}
			if got := calls.Load(); got != tc.wantCalls {
				t.Errorf("want %d test runs, got %d", tc.wantCalls, got)
			}
			switch {
			case tc.wantLog != "" && !strings.Contains(logged.String(), tc.wantLog):
				t.Errorf("the log does not say %q:\n%s", tc.wantLog, logged.String())
			case tc.wantLog == "" && strings.Contains(logged.String(), "when its tests ran again"):
				t.Errorf("unexpected recheck log:\n%s", logged.String())
			}
		})
	}
}

// TestRecheckKillsSchemata runs --schemata over testdata/flakykill, whose
// TestFlaky fails the first time it runs under a mutant. Without
// --recheck-kills that failure books Mul's mutant KILLED; with it, the second
// run passes, so the mutant is ERRORED. Add's mutant, which TestAdd kills on
// every run, is KILLED either way.
func TestRecheckKillsSchemata(t *testing.T) {
	modRoot, err := filepath.Abs("testdata/flakykill")
	if err != nil {
		t.Fatal(err)
	}
	mod := gomodule.GoModule{Name: "flakykill", Root: modRoot, CallingDir: "."}
	selection := map[string]any{configuration.UnleashTestSelectionKey: true}
	prof, opts := paritySelection(t, mod, selection)
	add := "flaky/flaky.go:6:35 ARITHMETIC_BASE"
	mul := "flaky/flaky.go:11:35 ARITHMETIC_BASE"
	for _, tc := range []struct {
		wantMul mutator.Status
		recheck bool
		stop    bool
	}{
		{recheck: false, wantMul: mutator.Killed},
		{recheck: true, wantMul: mutator.Errored},
		// Stopped at TestFlaky's failure, the mutant is judged by TestFlaky
		// alone, which passes, then by the whole selection, which passes too:
		// the failure repeated nowhere.
		{stop: true, wantMul: mutator.Errored},
		{recheck: true, stop: true, wantMul: mutator.Errored},
	} {
		t.Run(fmt.Sprintf("recheck=%t,stop=%t", tc.recheck, tc.stop), func(t *testing.T) {
			t.Setenv("FLAKY_MARKER", filepath.Join(t.TempDir(), "failed-once"))
			extra := map[string]any{
				configuration.UnleashRecheckKillsKey:       tc.recheck,
				configuration.UnleashStopAtFirstFailureKey: tc.stop,
			}
			maps.Copy(extra, selection)
			got, _, _ := runParityWith(t, mod, prof, true, extra, opts...)
			want := map[string]mutator.Status{add: mutator.Killed, mul: tc.wantMul}
			if !maps.Equal(got, want) {
				t.Errorf("statuses = %v, want %v", got, want)
			}
		})
	}
}

// TestStopAtFirstFailure runs --schemata over testdata/stopfirst, where
// TestQuick kills Add's mutant at once and TestSlow, run in parallel beside
// it, takes three seconds and then marks that it ran to its end. Without
// --stop-at-first-failure -test.failfast lets TestSlow finish; with it the
// run ends at TestQuick's failure, and TestQuick alone confirms the kill.
func TestStopAtFirstFailure(t *testing.T) {
	modRoot, err := filepath.Abs("testdata/stopfirst")
	if err != nil {
		t.Fatal(err)
	}
	mod := gomodule.GoModule{Name: "stopfirst", Root: modRoot, CallingDir: "."}
	selection := map[string]any{configuration.UnleashTestSelectionKey: true}
	prof, opts := paritySelection(t, mod, selection)
	add := "stop/stop.go:6:35 ARITHMETIC_BASE"
	// Room for both tests to run at once.
	t.Setenv("GOMAXPROCS", "4")
	for _, stop := range []bool{false, true} {
		for _, recheck := range []bool{false, true} {
			t.Run(fmt.Sprintf("stop=%t,recheck=%t", stop, recheck), func(t *testing.T) {
				marker := filepath.Join(t.TempDir(), "slow-finished")
				t.Setenv("STOP_MARKER", marker)
				extra := map[string]any{
					configuration.UnleashStopAtFirstFailureKey: stop,
					configuration.UnleashRecheckKillsKey:       recheck,
					configuration.UnleashTimeoutMaxKey:         "30s",
				}
				maps.Copy(extra, selection)
				got, _, _ := runParityWith(t, mod, prof, true, extra, opts...)
				if want := map[string]mutator.Status{add: mutator.Killed}; !maps.Equal(got, want) {
					t.Errorf("statuses = %v, want %v", got, want)
				}
				_, statErr := os.Stat(marker)
				if finished := statErr == nil; finished == stop {
					t.Errorf("TestSlow ran to its end: %t, want %t", finished, !stop)
				}
			})
		}
	}
}
