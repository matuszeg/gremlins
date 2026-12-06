//go:build unix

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
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-gremlins/gremlins/internal/mutator"
)

// TestSchemaRunsKeepToTheTestMemoryLimit runs the compiled test binary of
// testdata/memlimit, which keeps 800 MiB resident, as a schema null run and
// as a mutant's schema run under a 400 MiB limit: both are ended, and each
// says the limit did it.
func TestSchemaRunsKeepToTheTestMemoryLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the go toolchain")
	}
	modRoot, err := filepath.Abs("testdata/memlimit")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "hog.test")
	// #nosec G204 - fixed arguments
	build := exec.Command("go", "test", "-c", "-o", bin, "./hog")
	build.Dir = modRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	dir := filepath.Join(modRoot, "hog")
	dealer := MutantExecutorDealer{
		execContext:       exec.CommandContext,
		testExecutionTime: time.Minute,
		testMemoryLimit:   400 << 20,
		wdDealer:          wdStub{dir: t.TempDir()},
	}

	t.Run("null run", func(t *testing.T) {
		err := dealer.nullRun(context.Background(), bin, dir, "", nil)
		if err == nil || !strings.Contains(err.Error(), "ended by --test-memory-limit") {
			t.Errorf("err = %v, want one naming --test-memory-limit", err)
		}
	})

	t.Run("mutant run", func(t *testing.T) {
		s := &schemaExecutor{legacy: &mutantExecutor{
			mutant:            &lineMutant{pkg: "memlimit/hog", line: 1},
			runCtx:            context.Background(),
			execContext:       dealer.execContext,
			testExecutionTime: dealer.testExecutionTime,
			testMemoryLimit:   dealer.testMemoryLimit,
			wdDealer:          dealer.wdDealer,
		}, id: 1}
		res, cancelled := s.runOne(filepath.Join(t.TempDir(), "reach"), nil, binaryRun{pkg: "memlimit/hog", bin: bin, dir: dir}, false)
		if cancelled || !res.noVerdict || !strings.Contains(res.explanation, "ended by --test-memory-limit") {
			t.Errorf("runOne = %+v, cancelled %v; want no verdict, explained by --test-memory-limit", res, cancelled)
		}
		if res.status != mutator.Errored {
			t.Errorf("status = %s, want %s", res.status, mutator.Errored)
		}
	})
}
