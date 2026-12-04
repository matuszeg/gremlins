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

package workdir_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/hectane/go-acl"

	"github.com/go-gremlins/gremlins/internal/engine/workdir"
)

// The schemata path runs its test binaries in copies of the module, so a
// dealer from NewCopyDealer copies the source into every directory it deals.

func TestCopyFolder(t *testing.T) {
	srcDir := t.TempDir()
	populateSrcDir(t, srcDir, 3)
	wdDir := t.TempDir()

	dealer := workdir.NewCopyDealer(wdDir, srcDir)
	defer dealer.Clean()

	dstDir, err := dealer.Get("test")
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Dir(dstDir) != wdDir {
		t.Errorf("want the copy in %s, got %s", wdDir, dstDir)
	}

	err = filepath.Walk(srcDir, checkForDifferentFile(t, srcDir, dstDir))
	if err != nil {
		t.Fatal(err)
	}
}

func TestCopyIsCachedPerWorker(t *testing.T) {
	srcDir := t.TempDir()
	populateSrcDir(t, srcDir, 1)
	dealer := workdir.NewCopyDealer(t.TempDir(), srcDir)
	defer dealer.Clean()

	first, err := dealer.Get("worker-1")
	if err != nil {
		t.Fatal(err)
	}
	// A file written into the copy stays there: the second Get must not
	// copy again over it.
	marker := filepath.Join(first, "marker")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	second, err := dealer.Get("worker-1")
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Errorf("want the cached copy %s, got %s", first, second)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("the cached copy was replaced: %v", err)
	}
}

// TestCopyLeavesNoFileOpen holds the copy to closing every file it opens. A
// handle left open locks the file on Windows, so the work directory could not
// be removed while gremlins runs; elsewhere it is a descriptor per file copied.
func TestCopyLeavesNoFileOpen(t *testing.T) {
	srcDir := t.TempDir()
	populateSrcDir(t, srcDir, 3)
	dealer := workdir.NewCopyDealer(t.TempDir(), srcDir)
	defer dealer.Clean()

	before := openFiles(t)
	dstDir, err := dealer.Get("test")
	if err != nil {
		t.Fatal(err)
	}
	if after := openFiles(t); after > before {
		t.Errorf("%d files open before the copy, %d after it", before, after)
	}
	if err := os.RemoveAll(dstDir); err != nil {
		t.Errorf("the copy cannot be removed: %v", err)
	}
}

func TestCopyErrors(t *testing.T) {
	t.Run("srcDir is not a path", func(t *testing.T) {
		dealer := workdir.NewCopyDealer(t.TempDir(), "not a dir")

		if _, err := dealer.Get("test"); err == nil {
			t.Errorf("expected an error")
		}
	})

	t.Run("srcDir is not readable", func(t *testing.T) {
		srcDir := t.TempDir()
		err := os.Chmod(srcDir, 0000)
		clean := os.Chmod
		if runtime.GOOS == "windows" {
			err = acl.Chmod(srcDir, 0000)
			clean = acl.Chmod
		}
		if err != nil {
			t.Fatal(err)
		}
		defer func(d string) {
			_ = clean(d, 0700)
		}(srcDir)

		dealer := workdir.NewCopyDealer(t.TempDir(), srcDir)

		if _, err := dealer.Get("test"); err == nil {
			t.Errorf("expected an error")
		}
	})
}

// openFiles counts this process's open descriptors where the platform lists
// them, and is 0 where it does not: on Windows the removal in the test is
// what shows an open handle, since an open file cannot be deleted there.
func openFiles(t *testing.T) int {
	t.Helper()
	for _, dir := range []string{"/proc/self/fd", "/dev/fd"} {
		if entries, err := os.ReadDir(dir); err == nil {
			return len(entries)
		}
	}

	return 0
}

func checkForDifferentFile(t *testing.T, srcDir string, dstDir string) func(path string, srcFileInfo fs.FileInfo, err error) error {
	t.Helper()

	return func(path string, srcFileInfo fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(srcDir, path)
		if err != nil {
			t.Fatal(err)
		}
		if relPath == "." {
			return nil
		}
		dstPath := filepath.Join(dstDir, relPath)
		dstFileInfo, err := os.Lstat(dstPath)
		if err != nil {
			t.Fatal(err)
		}

		if os.SameFile(dstFileInfo, srcFileInfo) {
			t.Error("expected file to be different, got the same file")
		}
		if !cmp.Equal(dstFileInfo.Name(), srcFileInfo.Name()) {
			t.Errorf("expected Name to be %v, got %v", srcFileInfo.Name(), dstFileInfo.Name())
		}
		if !cmp.Equal(dstFileInfo.Mode(), srcFileInfo.Mode()) {
			t.Error(cmp.Diff(srcFileInfo.Mode(), dstFileInfo.Mode()))
		}
		if srcFileInfo.Mode().IsRegular() && dstFileInfo.Size() != srcFileInfo.Size() {
			t.Errorf("%s: want %d bytes, got %d", relPath, srcFileInfo.Size(), dstFileInfo.Size())
		}

		return nil
	}
}

// populateSrcDir writes ten files and, to the given depth, ten directories
// each populated the same way.
func populateSrcDir(t *testing.T, srcDir string, depth int) {
	t.Helper()
	if depth == 0 {
		return
	}

	for i := 0; i < 10; i++ {
		dirName := filepath.Join(srcDir, fmt.Sprintf("srcdir-%d", i))
		if err := os.Mkdir(dirName, 0700); err != nil {
			t.Fatal(err)
		}
		populateSrcDir(t, dirName, depth-1)
	}

	for i := 0; i < 10; i++ {
		fileName := filepath.Join(srcDir, fmt.Sprintf("srcfile-%d", i))
		content := fmt.Sprintf("package p\n\n// file %d\n", i)
		if err := os.WriteFile(fileName, []byte(content), 0400); err != nil {
			t.Fatal(err)
		}
	}
}
