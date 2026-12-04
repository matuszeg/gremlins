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

// Package workdir manages the temporary directories workers write mutants into.
package workdir

import (
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/go-gremlins/gremlins/internal/log"
)

// Dealer gives each worker a directory of its own, where it writes the files
// of the mutant it is testing.
//
// It has three methods:
//
//	Get returns the directory of a worker.
//	Clean removes all the created directories.
//	WorkDir returns the directory they are created in.
type Dealer interface {
	Get(idf string) (string, error)
	Clean()
	WorkDir() string
}

// CachedDealer is the implementation of the Dealer interface. From
// NewCachedDealer its directories are empty: the go command lays a mutant's
// files over the module's. From NewCopyDealer each holds a copy of a source
// directory, which is what the schemata path runs its test binaries in.
type CachedDealer struct {
	mutex   *sync.RWMutex
	cache   map[string]string
	workDir string
	srcDir  string
}

// NewCachedDealer instantiates a new Dealer that keeps a cache of the
// instantiated folders, created in workDir. Every time a directory is
// requested with the same identifier, the same folder reference is returned.
func NewCachedDealer(workDir string) *CachedDealer {
	return &CachedDealer{
		mutex:   &sync.RWMutex{},
		cache:   make(map[string]string),
		workDir: workDir,
	}
}

// NewCopyDealer is NewCachedDealer whose directories each hold a full copy of
// srcDir, made the first time one is asked for.
func NewCopyDealer(workDir, srcDir string) *CachedDealer {
	cd := NewCachedDealer(workDir)
	cd.srcDir = srcDir

	return cd
}

// Get provides the directory of the worker idf: empty, or a copy of the source
// directory for a dealer from NewCopyDealer.
func (cd *CachedDealer) Get(idf string) (string, error) {
	dstDir, ok := cd.fromCache(idf)
	if ok {
		return dstDir, nil
	}

	dstDir, err := os.MkdirTemp(cd.workDir, "wd-*")
	if err != nil {
		return "", err
	}
	if cd.srcDir != "" {
		if err := filepath.Walk(cd.srcDir, cd.copyTo(dstDir)); err != nil {
			return "", err
		}
	}

	cd.setCache(idf, dstDir)

	return dstDir, nil
}

// WorkDir provides the root working directory.
func (cd *CachedDealer) WorkDir() string {
	return cd.workDir
}

// Clean frees all the cached folders and removes all of them from disk.
func (cd *CachedDealer) Clean() {
	for _, v := range cd.cache {
		err := os.RemoveAll(v)
		if err != nil {
			log.Errorf("impossible to remove temporary folder %s: %s\n", v, err)
		}
	}
	cd.cache = make(map[string]string)
}

func (cd *CachedDealer) fromCache(idf string) (string, bool) {
	cd.mutex.RLock()
	defer cd.mutex.RUnlock()
	dstDir, ok := cd.cache[idf]

	return dstDir, ok
}

func (cd *CachedDealer) setCache(idf, folder string) {
	cd.mutex.Lock()
	defer cd.mutex.Unlock()
	cd.cache[idf] = folder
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
