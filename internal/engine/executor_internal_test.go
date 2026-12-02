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
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/go-gremlins/gremlins/internal/mutator"
)

func TestGetTestArgs(t *testing.T) {
	t.Parallel()

	testCases := map[string]struct {
		buildTags         string
		testExecutionTime time.Duration
		testCPU           int
		integrationMode   bool
		pkg               string
		tests             []string
		want              []string
	}{
		"should_not_include_tags_flag_when_build_tags_are_empty": {
			testExecutionTime: 10 * time.Second,
			pkg:               "example.com/my/package",
			want:              []string{"test", "-count=1", "-vet=off", "-timeout", "10s", "-failfast", "example.com/my/package"},
		},
		"should_include_tags_flag_when_build_tags_are_set": {
			buildTags:         "tag1,tag2",
			testExecutionTime: 10 * time.Second,
			pkg:               "example.com/my/package",
			want:              []string{"test", "-count=1", "-vet=off", "-tags", "tag1,tag2", "-timeout", "10s", "-failfast", "example.com/my/package"},
		},
		"should_pass_the_run_bound_verbatim_so_compile_time_is_not_charged_to_it": {
			testExecutionTime: 30 * time.Second,
			pkg:               "example.com/my/package",
			want:              []string{"test", "-count=1", "-vet=off", "-timeout", "30s", "-failfast", "example.com/my/package"},
		},
		"should_not_include_cpu_flag_when_test_cpu_is_zero": {
			testExecutionTime: 10 * time.Second,
			testCPU:           0,
			pkg:               "example.com/my/package",
			want:              []string{"test", "-count=1", "-vet=off", "-timeout", "10s", "-failfast", "example.com/my/package"},
		},
		"should_include_cpu_flag_when_test_cpu_is_nonzero": {
			testExecutionTime: 10 * time.Second,
			testCPU:           4,
			pkg:               "example.com/my/package",
			want:              []string{"test", "-count=1", "-vet=off", "-timeout", "10s", "-failfast", "-cpu", "4", "example.com/my/package"},
		},
		"should_use_package_path_when_integration_mode_is_disabled": {
			testExecutionTime: 10 * time.Second,
			integrationMode:   false,
			pkg:               "example.com/my/package",
			want:              []string{"test", "-count=1", "-vet=off", "-timeout", "10s", "-failfast", "example.com/my/package"},
		},
		"should_use_dot_dot_dot_path_when_integration_mode_is_enabled": {
			testExecutionTime: 10 * time.Second,
			integrationMode:   true,
			pkg:               "example.com/my/package",
			want:              []string{"test", "-count=1", "-vet=off", "-timeout", "10s", "-failfast", "./..."},
		},
		"should_include_all_flags_when_all_options_are_configured": {
			buildTags:         "integration",
			testExecutionTime: 10 * time.Second,
			testCPU:           2,
			integrationMode:   true,
			pkg:               "example.com/my/package",
			want:              []string{"test", "-count=1", "-vet=off", "-tags", "integration", "-timeout", "10s", "-failfast", "-cpu", "2", "./..."},
		},
		"should_run_only_the_selected_tests_when_the_map_named_them": {
			testExecutionTime: 10 * time.Second,
			pkg:               "example.com/my/package",
			tests:             []string{"TestOne", "TestTwo"},
			want: []string{"test", "-count=1", "-vet=off", "-timeout", "10s", "-failfast",
				"-run", "^(TestOne|TestTwo)$", "example.com/my/package"},
		},
		"should_run_the_whole_suite_when_no_test_was_selected": {
			testExecutionTime: 10 * time.Second,
			pkg:               "example.com/my/package",
			tests:             []string{},
			want:              []string{"test", "-count=1", "-vet=off", "-timeout", "10s", "-failfast", "example.com/my/package"},
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sut := &mutantExecutor{
				buildTags:         tc.buildTags,
				testExecutionTime: tc.testExecutionTime,
				testCPU:           tc.testCPU,
				testSelection:     testSelection{integrationMode: tc.integrationMode},
			}

			sel := testRun{pkgs: []string{tc.pkg}, tests: tc.tests}
			if diff := cmp.Diff(tc.want, sut.getTestArgs(sel)); diff != "" {
				t.Errorf("getTestArgs() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// TestOutputScanner pins the two properties the verdict classification depends
// on: a marker is recognised however the child's output happens to be chunked,
// and the scanner never grows with the volume it is fed.
func TestOutputScanner(t *testing.T) {
	t.Parallel()

	t.Run("recognises a marker split across writes", func(t *testing.T) {
		t.Parallel()

		// The pipe between `go test` and gremlins chunks at whatever boundary
		// the kernel chooses, so the marker is split at every offset in turn
		// rather than at one arbitrary place.
		for i := 1; i < len(testTimeoutMarker); i++ {
			sut := newOutputScanner()
			mustWrite(t, sut, "some earlier output\n"+testTimeoutMarker[:i])
			mustWrite(t, sut, testTimeoutMarker[i:]+"10s\n\ngoroutine 1 [running]:\n")

			if !sut.sawTestTimeout() {
				t.Fatalf("marker split after %d bytes went unnoticed", i)
			}
			if sut.sawBuildFailure() {
				t.Fatalf("marker split after %d bytes was also read as a build failure", i)
			}
		}
	})

	t.Run("recognises a build failure", func(t *testing.T) {
		t.Parallel()

		sut := newOutputScanner()
		mustWrite(t, sut, "# example.com/pkg [example.com/pkg.test]\n"+
			"./x.go:5:2: undefined: missing\nFAIL\texample.com/pkg [build failed]\n")

		if !sut.sawBuildFailure() {
			t.Error("build failure went unnoticed")
		}
		if sut.sawTestTimeout() {
			t.Error("build failure was also read as a timeout")
		}
	})

	t.Run("a setup failure is not a build failure", func(t *testing.T) {
		t.Parallel()

		// A package go could not load says nothing about whether the mutant
		// compiles: NOT VIABLE would drop an environment failure out of the
		// denominator without a word, where ERRORED reports it.
		sut := newOutputScanner()
		mustWrite(t, sut, "FAIL\texample.com/pkg [setup failed]\n")

		if sut.sawBuildFailure() {
			t.Error("a setup failure was read as a build failure")
		}
	})

	t.Run("an ordinary failure trips neither marker", func(t *testing.T) {
		t.Parallel()

		sut := newOutputScanner()
		mustWrite(t, sut, "--- FAIL: TestX (0.00s)\n    x_test.go:9: boom\nFAIL\texample.com/pkg\t0.005s\n")

		if sut.sawTestTimeout() || sut.sawBuildFailure() {
			t.Error("a failing test must be left to the exit status, which makes it a detection")
		}
	})

	t.Run("retains a constant amount however much it is fed", func(t *testing.T) {
		t.Parallel()

		// A runaway mutant can print without bound; buffering that output would
		// trade the resource exhaustion this fork exists to prevent for another.
		sut := newOutputScanner()
		const chunk = 64 * 1024
		const chunks = 64
		for i := 0; i < chunks; i++ {
			mustWrite(t, sut, strings.Repeat("x", chunk))
		}

		if len(sut.tail) > sut.carry {
			t.Errorf("retained %d bytes after %d, want at most %d", len(sut.tail), chunk*chunks, sut.carry)
		}
	})
}

// TestScannerSeesAFailedTestRun pins the evidence that turns go test's exit 1
// into a kill: go's own FAIL line for a package whose test binary ran and
// failed, "FAIL\t<pkg>\t<seconds>s". go prints it for a failing test, a
// panic and a binary that exits non-zero on its own, and for nothing else
// that exits 1, except a binary that never started or never finished, which
// it announces on the line before.
func TestScannerSeesAFailedTestRun(t *testing.T) {
	t.Parallel()

	testCases := map[string]struct {
		output string
		want   bool
	}{
		"a failing test": {
			output: "--- FAIL: TestX (0.00s)\n    x_test.go:9: boom\nFAIL\nFAIL\texample.com/pkg\t0.005s\nFAIL\n",
			want:   true,
		},
		"a test binary that exited 1 without output": {
			output: "exit status 1\nFAIL\texample.com/pkg\t0.006s\nFAIL\n",
			want:   true,
		},
		"a panic": {
			output: "panic: boom\n\ngoroutine 7 [running]:\nexit status 2\nFAIL\texample.com/pkg\t0.013s\nFAIL\n",
			want:   true,
		},
		"one failing package among several": {
			output: "ok  \texample.com/a\t0.004s\n--- FAIL: TestX (0.00s)\nFAIL\nFAIL\texample.com/b\t0.005s\nFAIL\n",
			want:   true,
		},
		"Windows line endings": {
			output: "--- FAIL: TestX (0.00s)\r\nFAIL\r\nFAIL\texample.com/pkg\t0.005s\r\nFAIL\r\n",
			want:   true,
		},
		"a missing GOTMPDIR": {
			output: "go: creating work dir: stat /nonexistent: no such file or directory\n",
		},
		"a module that cannot be found": {
			output: "go: finding module for package example.com/x\n# example.com/pkg\n" +
				"x.go:2:8: cannot find module providing package example.com/x\nFAIL\texample.com/pkg [setup failed]\nFAIL\n",
		},
		"a build failure": {
			output: "# example.com/pkg [example.com/pkg.test]\n./x.go:5:2: undefined: missing\n" +
				"FAIL\texample.com/pkg [build failed]\nFAIL\n",
		},
		"no Go files": {
			output: "# ./empty\nno Go files in /tmp/empty\nFAIL\t./empty [setup failed]\nFAIL\n",
		},
		"a test binary that could not start": {
			output: "fork/exec /tmp/pkg.test: exec format error\nFAIL\texample.com/pkg\t0.001s\nFAIL\n",
		},
		"a test binary go could not find to run": {
			output: "exec: \"supervisor\": executable file not found in $PATH\nFAIL\texample.com/pkg\t0.000s\nFAIL\n",
		},
		"a test binary go killed for running too long": {
			output: "*** Test killed with quit: ran too long (11m0s).\nFAIL\texample.com/pkg\t660.001s\nFAIL\n",
		},
		"a test binary that left its output open": {
			output: "PASS\n*** Test I/O incomplete 1m0s after exiting.\nexec: WaitDelay expired before I/O complete\n" +
				"FAIL\texample.com/pkg\t60.002s\nFAIL\n",
		},
		"the final FAIL alone": {
			output: "FAIL\n",
		},
		"a FAIL line that does not end": {
			output: "FAIL\texample.com/pkg\t0.005s",
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			// Every split point, as the pipe chunks wherever it likes.
			for i := 0; i <= len(tc.output); i++ {
				sut := newOutputScanner()
				mustWrite(t, sut, tc.output[:i])
				mustWrite(t, sut, tc.output[i:])
				if got := sut.sawFailedTestRun(); got != tc.want {
					t.Fatalf("split at %d: sawFailedTestRun() = %v, want %v", i, got, tc.want)
				}
			}
		})
	}

	t.Run("a long line is bounded and still ends", func(t *testing.T) {
		t.Parallel()

		sut := newOutputScanner()
		mustWrite(t, sut, strings.Repeat("x", 64*1024)+"\n")
		if len(sut.line) > maxScannedLine || len(sut.prev) > maxScannedLine {
			t.Fatalf("kept %d and %d bytes of a line, want at most %d", len(sut.line), len(sut.prev), maxScannedLine)
		}
		mustWrite(t, sut, "FAIL\texample.com/pkg\t0.005s\n")
		if !sut.sawFailedTestRun() {
			t.Fatal("a FAIL line after a long line went unnoticed")
		}
	})
}

// TestScannerBoundsALineAcrossWrites keeps a line that arrives in pieces to
// maxScannedLine bytes in all, not per piece, and still reads a FAIL line
// that is exactly maxScannedLine long: only a longer one is cut, and a cut
// line is never a test result.
func TestScannerBoundsALineAcrossWrites(t *testing.T) {
	t.Parallel()

	t.Run("pieces", func(t *testing.T) {
		t.Parallel()
		sut := newOutputScanner()
		mustWrite(t, sut, strings.Repeat("x", 10))
		mustWrite(t, sut, strings.Repeat("y", maxScannedLine)+"\n")
		if got := len(sut.firstLine()); got != maxScannedLine {
			t.Errorf("kept %d bytes of the line, want %d", got, maxScannedLine)
		}
	})
	t.Run("exactly the bound", func(t *testing.T) {
		t.Parallel()
		const head, tail = "FAIL\texample.com/", "\t0.005s"
		line := head + strings.Repeat("p", maxScannedLine-len(head)-len(tail)) + tail
		sut := newOutputScanner()
		mustWrite(t, sut, line+"\n")
		if !sut.sawFailedTestRun() {
			t.Errorf("a FAIL line of %d bytes went unnoticed", len(line))
		}
	})
}

// TestScannerFirstLine pins what the log says a run with no verdict printed.
func TestScannerFirstLine(t *testing.T) {
	t.Parallel()

	for output, want := range map[string]string{
		"":                                      "(no output)",
		"\n  \n":                                "(no output)",
		"\ngo: creating work dir: boom\nmore\n": "go: creating work dir: boom",
		"go: unfinished":                        "go: unfinished",
		"first\r\nsecond\r\n":                   "first",
	} {
		sut := newOutputScanner()
		mustWrite(t, sut, output)
		if got := sut.firstLine(); got != want {
			t.Errorf("firstLine() after %q = %q, want %q", output, got, want)
		}
	}
}

func mustWrite(t *testing.T, sut *outputScanner, s string) {
	t.Helper()

	n, err := sut.Write([]byte(s))
	if err != nil || n != len(s) {
		t.Fatalf("Write(%d bytes) = %d, %v", len(s), n, err)
	}
}

func TestGetTestFailedStatus(t *testing.T) {
	t.Parallel()

	testCases := map[string]struct {
		want      mutator.Status
		exitCode  int
		failedRun bool
	}{
		"a failing test suite killed the mutant": {
			exitCode:  1,
			failedRun: true,
			want:      mutator.Killed,
		},
		// go exits 1 for whatever stops it, before or outside any test.
		"exit 1 with no test binary that failed reached no verdict": {
			exitCode: 1,
			want:     mutator.Errored,
		},
		"a build failure means the mutant is not viable": {
			exitCode: 2,
			want:     mutator.NotViable,
		},
		// os/exec reports a negative exit code for a process that did not exit on
		// its own but was terminated by a signal — an OOM kill, for instance. That
		// run reached no verdict, so it is neither a surviving mutant nor a killed
		// one.
		"a signal-terminated run reached no verdict": {
			exitCode: -1,
			want:     mutator.Errored,
		},
		"any other exit code leaves the mutant alive": {
			exitCode: 3,
			want:     mutator.Lived,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			if got := getTestFailedStatus(tc.exitCode, tc.failedRun); got != tc.want {
				t.Errorf("getTestFailedStatus(%d, %v) = %s, want %s", tc.exitCode, tc.failedRun, got, tc.want)
			}
		})
	}
}

func TestScannerSeesASignalledTestBinary(t *testing.T) {
	t.Parallel()

	testCases := map[string]struct {
		output string
		want   bool
	}{
		// This is what `go test` prints when the test binary it spawned was killed
		// by a signal: the reason on its own line, then the ordinary FAIL summary,
		// and an exit code of 1 that is indistinguishable from a failing assertion.
		"go reports the test binary was signalled": {
			output: "signal: killed\nFAIL\toomtest\t2.991s\nFAIL\n",
			want:   true,
		},
		"a segmentation violation is reported the same way": {
			output: "signal: segmentation fault\nFAIL\tpkg\t0.004s\nFAIL\n",
			want:   true,
		},
		"an ordinary test failure is not": {
			output: "--- FAIL: TestSomething (0.00s)\n    a_test.go:9: boom\nFAIL\npkg\t0.005s\nFAIL\n",
			want:   false,
		},
		// A test that prints the words itself has not been signalled: the line only
		// counts where go puts it, immediately before the FAIL summary.
		"a test printing the words is not": {
			output: "signal: this is test output\nok\tpkg\t0.005s\n",
			want:   false,
		},
		"no output at all is not": {
			output: "",
			want:   false,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			scanner := newOutputScanner()
			if _, err := scanner.Write([]byte(tc.output)); err != nil {
				t.Fatalf("write to the scanner: %v", err)
			}
			if got := scanner.sawSignalledTestBinary(); got != tc.want {
				t.Errorf("sawSignalledTestBinary() = %t, want %t", got, tc.want)
			}
		})
	}
}

// TestScannerSeesASignalledTestBinarySplitAcrossWrites pins the reason the
// scanner keeps a tail at all. The marker is two lines with a variable middle,
// and the child writes when it pleases, so the pattern arrives split far more
// often than not.
func TestScannerSeesASignalledTestBinarySplitAcrossWrites(t *testing.T) {
	t.Parallel()

	scanner := newOutputScanner()
	for _, chunk := range []string{"signal: ", "killed\nFA", "IL\tpkg\t2.9s\nFAIL\n"} {
		if _, err := scanner.Write([]byte(chunk)); err != nil {
			t.Fatalf("write to the scanner: %v", err)
		}
	}
	if !scanner.sawSignalledTestBinary() {
		t.Error("sawSignalledTestBinary() = false for a marker split across three writes, want true")
	}
}
