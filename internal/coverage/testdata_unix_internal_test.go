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

package coverage

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestTestDataOfNamesAPipeWithoutReadingIt(t *testing.T) {
	dir := t.TempDir()
	td := filepath.Join(dir, "testdata")
	if err := os.MkdirAll(td, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(td, "pipe"), 0o600); err != nil {
		t.Skipf("cannot make a pipe: %v", err)
	}
	// Opening the pipe for reading would block with no writer.
	if sum := testDataSum(t, dir); sum == "" {
		t.Error("want the pipe in the hash")
	}
}
