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

package procgroup_test

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-gremlins/gremlins/internal/procgroup"
)

// helperEnv makes the test binary play a part in the process tree instead of
// running the tests: "parent" starts a "child" and prints its ID, and both
// then wait to be killed. A "leaver" does the same but exits at once, leaving
// its child orphaned, as a go command that exits before its test binary does.
const helperEnv = "GREMLINS_PROCGROUP_HELPER"

func TestMain(m *testing.M) {
	switch role := os.Getenv(helperEnv); role {
	case "parent", "leaver":
		child := exec.Command(os.Args[0]) //nolint:gosec // G204: the test binary itself
		child.Env = append(os.Environ(), helperEnv+"=child")
		if err := child.Start(); err != nil {
			_, _ = fmt.Fprintln(os.Stdout, "start:", err)
			os.Exit(3)
		}
		_, _ = fmt.Fprintln(os.Stdout, child.Process.Pid)
		if role == "parent" {
			time.Sleep(time.Minute)
		}
		os.Exit(0)
	case "child":
		time.Sleep(time.Minute)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// TestKillTakesTheWholeTree holds Kill to what it is for: a timed-out `go
// test` is killed together with the test binary it started, which otherwise
// runs on, and on Windows keeps the work directory's files locked. It does so
// even when go has already exited and left the test binary orphaned.
func TestKillTakesTheWholeTree(t *testing.T) {
	for _, role := range []string{"parent", "leaver"} {
		t.Run(role, func(t *testing.T) {
			killsTheTree(t, role)
		})
	}
}

func killsTheTree(t *testing.T, role string) {
	t.Helper()
	cmd := exec.Command(os.Args[0]) //nolint:gosec // G204: the test binary itself
	cmd.Env = append(os.Environ(), helperEnv+"="+role)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	procgroup.Setup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	procgroup.Track(cmd)
	line, err := bufio.NewReader(out).ReadString('\n')
	if err != nil {
		_ = procgroup.Kill(cmd)
		_ = cmd.Wait()
		t.Fatalf("the parent printed no child: %v", err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		_ = procgroup.Kill(cmd)
		_ = cmd.Wait()
		t.Fatalf("the parent printed %q, not a process ID", line)
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(child); err == nil {
			_ = p.Kill()
		}
	})

	if role == "leaver" {
		_ = cmd.Wait()
	}
	if err := procgroup.Kill(cmd); err != nil && role == "parent" {
		t.Errorf("Kill: %v", err)
	}
	_ = cmd.Wait()

	for deadline := time.Now().Add(10 * time.Second); alive(child); {
		if time.Now().After(deadline) {
			t.Fatal("the child of the killed process is still running")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestKillWithoutAProcessDoesNothing covers a command that never started.
func TestKillWithoutAProcessDoesNothing(t *testing.T) {
	if err := procgroup.Kill(exec.Command("unstarted")); err != nil {
		t.Errorf("Kill of a command that never started: %v", err)
	}
}
