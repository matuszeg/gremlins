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
	"go/token"
	"os"
	"path/filepath"
	"testing"
)

// writeTwoPackageModule writes a module with packages a and b, each one
// function whose line 3 is `return x + 1`, and returns the module root.
func writeTwoPackageModule(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	files := map[string]string{
		"go.mod": "module example.com/two\n\ngo 1.22\n",
		"a/a.go": "package a\n\nfunc F(x int) int {\n\treturn x + 1\n}\n",
		"b/b.go": "package b\n\nfunc G(x int) int {\n\treturn x + 1\n}\n",
	}
	for name, body := range files {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return root
}

// A loaded package pins its whole dependency graph -- syntax and types -- so
// a cache of every package the walk visits grows with the module: 7.75 GB of
// resident memory on a 260-package module before a single test ran. Only the
// package being walked is kept, and one asked about again is loaded again
// with the same answers.
func TestTypeViabilityKeepsOnlyThePackageItIsChecking(t *testing.T) {
	t.Parallel()

	root := writeTwoPackageModule(t)
	v := NewTypeViability(root, "")
	plus := func(pkg string) token.Position {
		return token.Position{Filename: filepath.Join(root, pkg, pkg+".go"), Line: 4, Column: 11}
	}

	for _, pkg := range []string{"a", "b", "a"} {
		if !v.Viable(plus(pkg), token.SUB) {
			t.Errorf("%s: x - 1 judged not viable", pkg)
		}
		if v.Viable(plus(pkg), token.LAND) {
			t.Errorf("%s: x && 1 judged viable", pkg)
		}
		if len(v.packages) != 1 {
			t.Fatalf("after asking about %s, %d packages are cached, want 1", pkg, len(v.packages))
		}
		if _, ok := v.packages[filepath.Join(root, pkg)]; !ok {
			t.Fatalf("after asking about %s, the cache holds %v", pkg, v.packages)
		}
	}
}
