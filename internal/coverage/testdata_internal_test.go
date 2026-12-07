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
	"runtime"
	"strings"
	"testing"
)

func testDataSum(t *testing.T, dir string) string {
	t.Helper()

	sum, ok := testDataOf(dir)
	if !ok {
		t.Fatal("cannot hash the testdata")
	}

	return sum
}

func skipWithoutSymlinks(t *testing.T) {
	t.Helper()

	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
}

func symlink(t *testing.T, target, link string) {
	t.Helper()

	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func TestTestDataOfNoTestData(t *testing.T) {
	if sum := testDataSum(t, t.TempDir()); sum != "" {
		t.Errorf("want no testdata to hash as empty, got %q", sum)
	}
	if sum := testDataSum(t, filepath.Join(t.TempDir(), "missing")); sum != "" {
		t.Errorf("want a missing package directory to hash as empty, got %q", sum)
	}
}

func TestTestDataOfSeesEveryChange(t *testing.T) {
	dir := t.TempDir()
	td := filepath.Join(dir, "testdata")
	if err := os.MkdirAll(td, 0o750); err != nil {
		t.Fatal(err)
	}
	empty := testDataSum(t, dir)
	if empty == "" {
		t.Error("want an empty testdata told apart from none")
	}
	writeFile(t, filepath.Join(td, "a.txt"), "1\n")
	writeFile(t, filepath.Join(td, "deep", "b.txt"), "2\n")
	sums := map[string]string{"empty": empty}
	record := func(name string) {
		t.Helper()
		sum := testDataSum(t, dir)
		for was, other := range sums {
			if other == sum {
				t.Errorf("%s hashes like %s", name, was)
			}
		}
		sums[name] = sum
	}
	record("two files")
	if testDataSum(t, dir) != sums["two files"] {
		t.Error("want the same tree to hash the same")
	}
	writeFile(t, filepath.Join(td, "deep", "b.txt"), "3\n")
	record("a nested file's content")
	if err := os.Rename(filepath.Join(td, "a.txt"), filepath.Join(td, "c.txt")); err != nil {
		t.Fatal(err)
	}
	record("a renamed file")
	if err := os.MkdirAll(filepath.Join(td, "empty"), 0o750); err != nil {
		t.Fatal(err)
	}
	record("an empty directory")
	// Content is named by path, so moving it between files is a change.
	writeFile(t, filepath.Join(td, "c.txt"), "1\n3\n")
	record("joined content")
	writeFile(t, filepath.Join(dir, "calc.go"), "package calc\n")
	if testDataSum(t, dir) != sums["joined content"] {
		t.Error("want only testdata in the hash")
	}
}

// The hash does not depend on where the checkout is.
func TestTestDataOfIsTheSameInAnotherCheckout(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	for _, dir := range []string{a, b} {
		writeFile(t, filepath.Join(dir, "testdata", "x", "y.txt"), "same\n")
	}
	if testDataSum(t, a) != testDataSum(t, b) {
		t.Error("want the same tree in two places to hash the same")
	}
}

func TestTestDataOfFollowsLinks(t *testing.T) {
	skipWithoutSymlinks(t)
	dir, shared := t.TempDir(), t.TempDir()
	td := filepath.Join(dir, "testdata")
	writeFile(t, filepath.Join(td, "own.txt"), "own\n")
	writeFile(t, filepath.Join(shared, "file.txt"), "1\n")
	writeFile(t, filepath.Join(shared, "dir", "inner.txt"), "1\n")
	symlink(t, filepath.Join(shared, "file.txt"), filepath.Join(td, "file.txt"))
	symlink(t, filepath.Join(shared, "dir"), filepath.Join(td, "dir"))

	before := testDataSum(t, dir)
	writeFile(t, filepath.Join(shared, "file.txt"), "2\n")
	afterFile := testDataSum(t, dir)
	if afterFile == before {
		t.Error("want a linked file's content in the hash")
	}
	writeFile(t, filepath.Join(shared, "dir", "inner.txt"), "2\n")
	if testDataSum(t, dir) == afterFile {
		t.Error("want a linked directory's content in the hash")
	}

	// testdata itself may be a link.
	linked := t.TempDir()
	symlink(t, td, filepath.Join(linked, "testdata"))
	if testDataSum(t, linked) != testDataSum(t, dir) {
		t.Error("want a linked testdata hashed as its target")
	}
}

func TestTestDataOfStopsAtCycles(t *testing.T) {
	skipWithoutSymlinks(t)
	dir := t.TempDir()
	td := filepath.Join(dir, "testdata")
	writeFile(t, filepath.Join(td, "a", "x.txt"), "1\n")
	symlink(t, td, filepath.Join(td, "a", "up"))
	symlink(t, filepath.Join(td, "a"), filepath.Join(td, "b"))

	before := testDataSum(t, dir)
	writeFile(t, filepath.Join(td, "a", "x.txt"), "2\n")
	if testDataSum(t, dir) == before {
		t.Error("want content inside a cycle in the hash")
	}
}

func TestTestDataOfHashesADanglingLinkAsAbsent(t *testing.T) {
	skipWithoutSymlinks(t)
	dir := t.TempDir()
	td := filepath.Join(dir, "testdata")
	writeFile(t, filepath.Join(td, "a.txt"), "1\n")
	without := testDataSum(t, dir)
	target := filepath.Join(t.TempDir(), "gone.txt")
	symlink(t, target, filepath.Join(td, "gone.txt"))
	dangling := testDataSum(t, dir)
	if dangling == without {
		t.Error("want a dangling link told apart from no entry")
	}
	writeFile(t, target, "")
	if testDataSum(t, dir) == dangling {
		t.Error("want a link that resolves again told apart from a dangling one")
	}

	// A testdata that is itself a dangling link is no testdata, as the tests see it.
	alone := t.TempDir()
	symlink(t, filepath.Join(t.TempDir(), "gone"), filepath.Join(alone, "testdata"))
	if sum := testDataSum(t, alone); sum != "" {
		t.Errorf("want a dangling testdata to hash as none, got %q", sum)
	}
}

func TestTestDataOfIsNotOkWhenAnEntryCannotBeRead(t *testing.T) {
	skipWithoutSymlinks(t)
	for name, setup := range map[string]func(t *testing.T, td string){
		// A link to itself fails to resolve with an error that is not "absent".
		"a link loop": func(t *testing.T, td string) {
			t.Helper()
			symlink(t, filepath.Join(td, "loop"), filepath.Join(td, "loop"))
		},
		"a file below a link loop": func(t *testing.T, td string) {
			t.Helper()
			writeFile(t, filepath.Join(td, "z", "ok.txt"), "1\n")
			symlink(t, filepath.Join(td, "loop"), filepath.Join(td, "loop"))
		},
		"testdata is a link loop": func(t *testing.T, td string) {
			t.Helper()
			if err := os.Remove(td); err != nil {
				t.Fatal(err)
			}
			symlink(t, td, td)
		},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			td := filepath.Join(dir, "testdata")
			if err := os.MkdirAll(td, 0o750); err != nil {
				t.Fatal(err)
			}
			setup(t, td)
			if sum, ok := testDataOf(dir); ok {
				t.Errorf("want testdata with %s unreadable, got %q", name, sum)
			}
		})
	}
}

func TestTestDataOfIsNotOkWithoutPermission(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permissions do not stop this user")
	}
	for name, path := range map[string]string{"a file": "secret.txt", "a directory": "closed"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			td := filepath.Join(dir, "testdata")
			writeFile(t, filepath.Join(td, "closed", "inner.txt"), "1\n")
			writeFile(t, filepath.Join(td, "secret.txt"), "1\n")
			locked := filepath.Join(td, path)
			if err := os.Chmod(locked, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(locked, 0o700) }) //nolint:gosec // G302: restores a test directory so TempDir can remove it
			if _, ok := testDataOf(dir); ok {
				t.Errorf("want %s without permission unreadable", name)
			}
		})
	}
}

func TestHashFileOrAbsent(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "big.txt")
	content := strings.Repeat("streamed through the hash\n", 10000)
	writeFile(t, path, content)
	if got, want := hashFileOrAbsent(path), hashOf([]byte(content)); got != want {
		t.Errorf("hashFileOrAbsent = %s, want the hash of the content, %s", got, want)
	}
	if got := hashFileOrAbsent(filepath.Join(dir, "missing")); got != "absent" {
		t.Errorf("want a missing file absent, got %s", got)
	}
	if got := hashFileOrAbsent(dir); got != "absent" {
		t.Errorf("want a directory, which cannot be read as a file, absent, got %s", got)
	}
}
