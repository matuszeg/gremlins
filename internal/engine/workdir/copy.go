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

package workdir

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

// Copy provides a directory holding full copies of the files of the source
// directory given with WithSource. Every time it is asked for the same
// identifier it returns the same directory.
func (cd *CachedDealer) Copy(idf string) (string, error) {
	if cd.srcDir == "" {
		return "", errors.New("workdir: no source directory to copy")
	}
	cd.mutex.RLock()
	dstDir, ok := cd.copies[idf]
	cd.mutex.RUnlock()
	if ok {
		return dstDir, nil
	}

	dstDir, err := os.MkdirTemp(cd.workDir, "wd-*")
	if err != nil {
		return "", err
	}
	if err = filepath.Walk(cd.srcDir, cd.copyTo(dstDir)); err != nil {
		return "", err
	}

	cd.mutex.Lock()
	defer cd.mutex.Unlock()
	cd.copies[idf] = dstDir

	return dstDir, nil
}

func (cd *CachedDealer) copyTo(dstDir string) func(srcPath string, info fs.FileInfo, err error) error {
	return func(srcPath string, info fs.FileInfo, err error) error {
		if err != nil {
			return err
		}
		relPath, err := filepath.Rel(cd.srcDir, srcPath)
		if err != nil {
			return err
		}
		if relPath == "." {
			return nil
		}
		dstPath := filepath.Join(dstDir, relPath)

		return copyPath(srcPath, dstPath, info)
	}
}

func copyPath(srcPath, dstPath string, info fs.FileInfo) error {
	switch mode := info.Mode(); {
	case mode.IsDir():
		if err := os.Mkdir(dstPath, mode); err != nil && !os.IsExist(err) {
			return err
		}
	case mode.IsRegular():
		if err := doCopy(srcPath, dstPath, mode); err != nil {
			return err
		}
	}

	return nil
}

// doCopy copies one file and closes both ends before it returns. An open
// handle is more than a leaked descriptor on Windows: it locks the file, so a
// work directory whose copies were left open cannot be removed until gremlins
// exits.
func doCopy(srcPath, dstPath string, fileMode fs.FileMode) (err error) {
	//nolint:gosec // srcPath is internally controlled, not user input
	s, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer func() { _ = s.Close() }()
	//nolint:gosec // dstPath is internally controlled, not user input
	d, err := os.OpenFile(dstPath, os.O_CREATE|os.O_RDWR, fileMode)
	if err != nil {
		return err
	}
	// A write the OS only reports on close is a failed copy, not a silent
	// short file.
	defer func() {
		if cerr := d.Close(); err == nil {
			err = cerr
		}
	}()

	_, err = io.Copy(d, s)

	return err
}
