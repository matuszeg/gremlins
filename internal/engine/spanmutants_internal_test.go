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
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"
)

// spansIn returns, for each span mutant in src, its type, the source it
// replaces and its replacement.
func spansIn(t *testing.T, src string) []string {
	t.Helper()
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "a.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	finder := newSpanFinder(file)
	ast.Inspect(file, func(n ast.Node) bool {
		for _, s := range finder.mutations(n) {
			var edits []string
			for _, e := range s.edits() {
				from, to := set.Position(e.start).Offset, set.Position(e.end).Offset
				edits = append(edits, fmt.Sprintf("%q -> %q", src[from:to], e.text))
			}
			got = append(got, fmt.Sprintf("%s %s", s.mt, strings.Join(edits, ", ")))
		}

		return true
	})

	return got
}

func TestReturnBoolMutants(t *testing.T) {
	t.Parallel()
	testCases := map[string]struct {
		src  string
		want []string
	}{
		"an expression becomes true and false": {
			src:  "package a\n\nfunc F(x int) bool { return x > 0 }\n",
			want: []string{`RETURN_BOOL "x > 0" -> "true"`, `RETURN_BOOL "x > 0" -> "false"`},
		},
		"a constant becomes only the other one": {
			src:  "package a\n\nfunc F() bool {\n\tif g() {\n\t\treturn true\n\t}\n\treturn false\n}\n",
			want: []string{`RETURN_BOOL "true" -> "false"`, `RETURN_BOOL "false" -> "true"`},
		},
		"a named result": {
			src:  "package a\n\nfunc F(x int) (ok bool) { return x > 0 }\n",
			want: []string{`RETURN_BOOL "x > 0" -> "true"`, `RETURN_BOOL "x > 0" -> "false"`},
		},
		"a function literal": {
			src:  "package a\n\nvar f = func(x int) bool { return x > 0 }\n",
			want: []string{`RETURN_BOOL "x > 0" -> "true"`, `RETURN_BOOL "x > 0" -> "false"`},
		},
		"a literal's returns are its own, not the function's around it": {
			src: "package a\n\nfunc F() bool {\n\tg := func() int { return 1 }\n\treturn g() > 0\n}\n\n" +
				"func G() int {\n\th := func() bool { return true }\n\t_ = h\n\treturn 1\n}\n",
			want: []string{`RETURN_BOOL "g() > 0" -> "true"`, `RETURN_BOOL "g() > 0" -> "false"`, `RETURN_BOOL "true" -> "false"`},
		},
		"a bare return has nothing to replace": {
			src: "package a\n\nfunc F() (ok bool) {\n\tok = true\n\treturn\n}\n",
		},
		"not a single bool result": {
			src: "package a\n\ntype B bool\n\nfunc F() (int, bool) { return 1, true }\n\nfunc G() (a, b bool) { return true, true }\n\n" +
				"func H() B { return true }\n\nfunc I() int { return 1 }\n\nfunc J() {}\n",
		},
		"a declaration without a body": {
			src: "package a\n\nfunc F() bool\n",
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tc.want, spansIn(t, tc.src)); diff != "" {
				t.Errorf("span mutants (-want +got):\n%s", diff)
			}
		})
	}
}

func TestSpanMutantAppliesItsTextInPlace(t *testing.T) {
	t.Parallel()
	const src = "package a\n\n// F says whether x is positive.\nfunc F(x int) bool {\n\treturn x > 0 // positive\n}\n"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "a.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	var spans []spanMutation
	finder := newSpanFinder(file)
	ast.Inspect(file, func(n ast.Node) bool {
		spans = append(spans, finder.mutations(n)...)

		return true
	})
	m := newSpanMutant("example.com/a", set, file, spans[1])
	m.SetWorkdir(dir)
	out := t.TempDir()

	overlay, err := m.Apply(out)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(out, "a.go")) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	want := "package a\n\n// F says whether x is positive.\nfunc F(x int) bool {\n\treturn false // positive\n}\n"
	if string(got) != want {
		t.Errorf("mutated file:\n%s\nwant:\n%s", got, want)
	}
	if overlay != filepath.Join(out, "overlay.json") {
		t.Errorf("overlay at %s", overlay)
	}
	if pos, end := m.Position(), m.EndPosition(); pos.Line != 5 || pos.Column != 9 || end.Column != 14 {
		t.Errorf("reported at %d:%d to column %d, want 5:9 to 14", pos.Line, pos.Column, end.Column)
	}
	if m.Type().String() != "RETURN_BOOL" {
		t.Errorf("type %s", m.Type())
	}
	if !bytes.Contains(m.MutatedSnippet(), []byte("\treturn false // positive\n")) {
		t.Errorf("mutated snippet %q", m.MutatedSnippet())
	}
}

func TestTypeViabilityJudgesASpanEdit(t *testing.T) {
	t.Parallel()
	const src = "package a\n\nimport \"strings\"\n\nfunc F(x int) bool {\n\ty := x > 0\n\treturn y\n}\n\n" +
		"func G(s string) bool {\n\treturn strings.HasPrefix(s, \"a\")\n}\n\nfunc H(x int) bool {\n\treturn x > 0\n}\n"
	root := writeModule(t, map[string]string{
		"a/a.go":       src,
		"a/ignored.go": "//go:build ignore\n\npackage a\n\nfunc I() bool { return true }\n",
	})
	v := NewTypeViability(root, "")
	file := filepath.Join(root, "a", "a.go")
	at := func(line, col, offset int) token.Position {
		return token.Position{Filename: file, Line: line, Column: col, Offset: offset}
	}
	offset := func(s string) int {
		for i := range len(src) - len(s) + 1 {
			if src[i:i+len(s)] == s {
				return i
			}
		}
		t.Fatalf("%q not in the source", s)

		return 0
	}

	y := offset("y\n}")
	if v.ViableEdit(at(7, 9, y), at(7, 10, y+1), "true") {
		t.Error("return true judged viable where it leaves y unused")
	}
	call := offset("strings.HasPrefix")
	if v.ViableEdit(at(11, 9, call), at(11, 9, call+len(`strings.HasPrefix(s, "a")`)), "false") {
		t.Error("return false judged viable where it leaves strings unused")
	}
	cmp := offset("x > 0\n}\n")
	if !v.ViableEdit(at(15, 9, cmp), at(15, 9, cmp+len("x > 0")), "true") {
		t.Error("return true judged not viable")
	}
	if v.ViableEdit(at(15, 9, cmp), at(15, 9, cmp+len("x > 0")), "x >") {
		t.Error("an edit that does not parse judged viable")
	}
	if v.ViableEdit(at(16, 2, len(src)), at(16, 2, len(src)), "func X() { y := 1 }\n") {
		t.Error("an edit at the end of the file that leaves y unused judged viable")
	}
	if !v.ViableEdit(token.Position{Filename: "missing/m.go"}, token.Position{}, "true") {
		t.Error("a file it cannot check judged not viable")
	}
	ignored := token.Position{Filename: filepath.Join(root, "a", "ignored.go"), Line: 5, Column: 24, Offset: 53}
	if !v.ViableEdit(ignored, ignored, "false") {
		t.Error("a file outside the loaded package judged not viable")
	}
	if !v.ViableEdit(at(15, 9, cmp), at(16, 2, len(src)+1), "true") {
		t.Error("an edit past the end of the file judged not viable")
	}
}

func TestUnwrapErrorMutants(t *testing.T) {
	t.Parallel()
	testCases := map[string]struct {
		src  string
		want []string
	}{
		"each %w becomes a %v": {
			src:  "package a\n\nimport \"fmt\"\n\nfunc F(a, b error) error { return fmt.Errorf(\"%w: %d: %w\", a, 1, b) }\n",
			want: []string{`UNWRAP_ERROR "w" -> "v"`, `UNWRAP_ERROR "w" -> "v"`},
		},
		"past flags, an argument index and %%": {
			src:  "package a\n\nimport \"fmt\"\n\nfunc F(a error) error { return fmt.Errorf(\"100%% %-3[1]w\", a) }\n",
			want: []string{`UNWRAP_ERROR "w" -> "v"`},
		},
		"in a raw string": {
			src:  "package a\n\nimport \"fmt\"\n\nfunc F(a error) error { return fmt.Errorf(`read: %w`, a) }\n",
			want: []string{`UNWRAP_ERROR "w" -> "v"`},
		},
		"fmt imported under another name": {
			src:  "package a\n\nimport f \"fmt\"\n\nfunc F(a error) error { return f.Errorf(\"%w\", a) }\n",
			want: []string{`UNWRAP_ERROR "w" -> "v"`},
		},
		"not fmt.Errorf": {
			src: "package a\n\nimport (\n\t\"errors\"\n\t\"fmt\"\n)\n\ntype e struct{}\n\nfunc (e) Errorf(string, ...any) error { return nil }\n\n" +
				"func F(a error, format string) error {\n\t_ = fmt.Sprintf(\"%w\", a)\n\t_ = e{}.Errorf(\"%w\", a)\n\t_ = fmt.Errorf(format, a)\n\treturn errors.New(\"%w\")\n}\n",
		},
		"%% then w is no verb": {
			src: "package a\n\nimport \"fmt\"\n\nfunc F() error { return fmt.Errorf(\"%%w\") }\n",
		},
		"without fmt": {
			src: "package a\n\ntype p struct{}\n\nfunc (p) Errorf(string, ...any) error { return nil }\n\nvar fmt p\n\nvar err = fmt.Errorf(\"%w\", nil)\n",
		},
		"fmt imported by name beside a blank import": {
			src:  "package a\n\nimport (\n\t\"fmt\"\n\t_ \"fmt\"\n)\n\nfunc F(a error) error { return fmt.Errorf(\"%w\", a) }\n",
			want: []string{`UNWRAP_ERROR "w" -> "v"`},
		},
		"an Errorf that is no selector": {
			src: "package a\n\nimport \"fmt\"\n\nfunc Errorf(string, ...any) error { return nil }\n\nvar _ = fmt.Sprint\n\nvar err = Errorf(\"%w\", nil)\n",
		},
		"fmt imported for its side effects": {
			src: "package a\n\nimport _ \"fmt\"\n\ntype p struct{}\n\nfunc (p) Errorf(string, ...any) error { return nil }\n\nvar fmt p\n\nvar err = fmt.Errorf(\"%w\", nil)\n",
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tc.want, spansIn(t, tc.src)); diff != "" {
				t.Errorf("span mutants (-want +got):\n%s", diff)
			}
		})
	}
}

func TestWrapVerbOffsets(t *testing.T) {
	t.Parallel()
	for format, want := range map[string][]int{
		`"%w"`:       {2},
		`"%v %w %s"`: {5},
		`"%%w %w"`:   {6},
		`"%+.2[2]w"`: {8},
		`"%"`:        nil,
		`"plain"`:    nil,
		`"%d%w"`:     {4},
		`%`:          nil,
		`%+`:         nil,
		`%w%%%w`:     {1, 5},
	} {
		if diff := cmp.Diff(want, wrapVerbOffsets(format)); diff != "" {
			t.Errorf("%s (-want +got):\n%s", format, diff)
		}
	}
}

func TestLoopMutants(t *testing.T) {
	t.Parallel()
	testCases := map[string]struct {
		src  string
		want []string
	}{
		"a for condition becomes false": {
			src:  "package a\n\nfunc F(n int) (s int) {\n\tfor i := 0; i < n; i++ {\n\t\ts += i\n\t}\n\treturn\n}\n",
			want: []string{`SKIP_LOOP "i < n" -> "false"`},
		},
		"a while loop": {
			src:  "package a\n\nfunc F(n int) {\n\tfor n > 0 {\n\t\tn--\n\t}\n}\n",
			want: []string{`SKIP_LOOP "n > 0" -> "false"`},
		},
		"a loop with no condition, or a false one, is left": {
			src: "package a\n\nfunc F() {\n\tfor {\n\t\tbreak\n\t}\n\tfor false {\n\t}\n}\n",
		},
		"a range body gets a break before its closing brace": {
			src:  "package a\n\nfunc F(xs []int) (s int) {\n\tfor _, x := range xs {\n\t\ts += x\n\t}\n\treturn\n}\n",
			want: []string{`BREAK_RANGE "" -> ";break;"`},
		},
		"a range body that already leaves the loop, or is empty, is left": {
			src: "package a\n\nfunc F(xs []int) int {\n\tfor range xs {\n\t}\n\tfor _, x := range xs {\n\t\treturn x\n\t}\n" +
				"\tfor range xs {\n\t\tbreak\n\t}\n\tfor range xs {\n\t\tpanic(1)\n\t}\n\treturn 0\n}\n",
		},
		// The loop stops after its first element on every path: a continue
		// of its own becomes a break.
		"a continue of the loop becomes a break": {
			src:  "package a\n\nfunc F(xs []int) (s int) {\n\tfor _, x := range xs {\n\t\tif x < 0 {\n\t\t\tcontinue\n\t\t}\n\t\ts += x\n\t}\n\treturn\n}\n",
			want: []string{`BREAK_RANGE "continue" -> "break", "" -> ";break;"`},
		},
		"a body ending in continue gets no break of its own": {
			src:  "package a\n\nfunc F(xs []int, f func(int)) {\n\tfor _, x := range xs {\n\t\tf(x)\n\t\tcontinue\n\t}\n}\n",
			want: []string{`BREAK_RANGE "continue" -> "break"`},
		},
		"a continue in a switch breaks the loop by a new label": {
			src:  "package a\n\nfunc F(xs []int) (s int) {\n\tfor _, x := range xs {\n\t\tswitch x {\n\t\tcase 0:\n\t\t\tcontinue\n\t\t}\n\t\ts += x\n\t}\n\treturn\n}\n",
			want: []string{`BREAK_RANGE "" -> "gremlinsRange: ", "continue" -> "break gremlinsRange", "" -> ";break;"`},
		},
		"a new label is one the file does not use": {
			src:  "package a\n\nvar gremlinsRange int\n\nfunc F(xs []int, c chan int) {\n\tfor range xs {\n\t\tselect {\n\t\tcase <-c:\n\t\t\tcontinue\n\t\t}\n\t}\n}\n",
			want: []string{`BREAK_RANGE "" -> "gremlinsRange2: ", "continue" -> "break gremlinsRange2", "" -> ";break;"`},
		},
		"a new label skips every name taken": {
			src:  "package a\n\nvar gremlinsRange, gremlinsRange2 int\n\nfunc F(xs []int) {\n\tfor range xs {\n\t\tswitch {\n\t\tdefault:\n\t\t\tcontinue\n\t\t}\n\t}\n}\n",
			want: []string{`BREAK_RANGE "" -> "gremlinsRange3: ", "continue" -> "break gremlinsRange3", "" -> ";break;"`},
		},
		"a labelled loop keeps its label, and its continues from nested loops": {
			src: "package a\n\nfunc F(xss [][]int) (s int) {\nouter:\n\tfor _, xs := range xss {\n\t\tfor _, x := range xs {\n\t\t\tif x < 0 {\n\t\t\t\tcontinue outer\n\t\t\t}\n\t\t\tif x == 0 {\n\t\t\t\tcontinue\n\t\t\t}\n\t\t\ts += x\n\t\t}\n\t\tswitch {\n\t\tcase s > 9:\n\t\t\tcontinue\n\t\t}\n\t}\n\treturn\n}\n",
			want: []string{
				`BREAK_RANGE "continue outer" -> "break outer", "continue" -> "break outer", "" -> ";break;"`,
				`BREAK_RANGE "continue" -> "break", "" -> ";break;"`,
			},
		},
		"a function literal's continue is its own": {
			src:  "package a\n\nfunc F(xs []int) {\n\tfor range xs {\n\t\tfunc() {\n\t\t\tfor range xs {\n\t\t\t\tcontinue\n\t\t\t}\n\t\t}()\n\t\treturn\n\t}\n}\n",
			want: []string{`BREAK_RANGE "continue" -> "break"`},
		},
		"a range body that ends in another call": {
			src:  "package a\n\nfunc F(xs []int, f func(int)) {\n\tfor _, x := range xs {\n\t\tf(x)\n\t}\n}\n",
			want: []string{`BREAK_RANGE "" -> ";break;"`},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tc.want, spansIn(t, tc.src)); diff != "" {
				t.Errorf("span mutants (-want +got):\n%s", diff)
			}
		})
	}
}

func TestRemoveDeferMutants(t *testing.T) {
	t.Parallel()
	// An unlock is left deferred; a call named Unlock that takes an argument
	// is not a lock's.
	const src = "package a\n\nimport \"sync\"\n\nfunc F(mu *sync.RWMutex, u interface{ Unlock(int) }) {\n\tmu.Lock()\n\tdefer mu.Unlock()\n\tdefer mu.RUnlock()\n\tdefer u.Unlock(1)\n\tdefer func() {\n\t\t_ = recover()\n\t}()\n}\n"
	want := []string{`REMOVE_DEFER "defer " -> ""`, `REMOVE_DEFER "defer " -> ""`}
	if diff := cmp.Diff(want, spansIn(t, src)); diff != "" {
		t.Errorf("span mutants (-want +got):\n%s", diff)
	}
}

func TestBreakRangeIsReportedAtTheBodyAndBreaksTheLoop(t *testing.T) {
	t.Parallel()
	const src = "package a\n\nfunc F(xs []int) (s int) {\n\tfor _, x := range xs {\n\t\ts += x // add\n\t}\n\treturn\n}\n"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "a.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	var spans []spanMutation
	finder := newSpanFinder(file)
	ast.Inspect(file, func(n ast.Node) bool {
		spans = append(spans, finder.mutations(n)...)

		return true
	})
	m := newSpanMutant("example.com/a", set, file, spans[0])
	m.SetWorkdir(dir)
	out := t.TempDir()
	if _, err := m.Apply(out); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(out, "a.go")) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	want := "package a\n\nfunc F(xs []int) (s int) {\n\tfor _, x := range xs {\n\t\ts += x // add\n\t;break;}\n\treturn\n}\n"
	if string(got) != want {
		t.Errorf("mutated file:\n%s\nwant:\n%s", got, want)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "a.go", got, 0); err != nil {
		t.Errorf("the mutated file does not parse: %v", err)
	}
	if pos, end := m.Position(), m.EndPosition(); pos.Line != 5 || pos.Column != 3 || end != pos {
		t.Errorf("reported at %s to %s, want 5:3 for both", pos, end)
	}
}

// TestBreakRangeAppliesEveryEditAndCompiles applies a BREAK_RANGE mutant that
// labels its loop and turns continues into breaks, and type-checks the result:
// a continue inside a select can only leave the loop by a labelled break.
func TestBreakRangeAppliesEveryEditAndCompiles(t *testing.T) {
	t.Parallel()
	const src = "package a\n\nfunc F(xs []int, c chan int) (s int) {\n\tfor _, x := range xs {\n\t\tselect {\n\t\tcase <-c:\n\t\t\tcontinue\n\t\tdefault:\n\t\t}\n\t\tif x < 0 {\n\t\t\tcontinue\n\t\t}\n\t\ts += x\n\t}\n\treturn\n}\n"
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "a.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	var spans []spanMutation
	finder := newSpanFinder(file)
	ast.Inspect(file, func(n ast.Node) bool {
		spans = append(spans, finder.mutations(n)...)

		return true
	})
	if len(spans) != 1 {
		t.Fatalf("got %d mutants, want 1", len(spans))
	}
	m := newSpanMutant("example.com/a", set, file, spans[0])
	m.SetWorkdir(dir)
	out := t.TempDir()
	if _, err := m.Apply(out); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(out, "a.go")) //nolint:gosec // the test's own directory
	if err != nil {
		t.Fatal(err)
	}
	want := "package a\n\nfunc F(xs []int, c chan int) (s int) {\n\tgremlinsRange: for _, x := range xs {\n\t\tselect {\n\t\tcase <-c:\n\t\t\tbreak gremlinsRange\n\t\tdefault:\n\t\t}\n\t\tif x < 0 {\n\t\t\tbreak\n\t\t}\n\t\ts += x\n\t;break;}\n\treturn\n}\n"
	if string(got) != want {
		t.Errorf("mutated file:\n%s\nwant:\n%s", got, want)
	}
	mset := token.NewFileSet()
	f, err := parser.ParseFile(mset, "a.go", got, 0)
	if err != nil {
		t.Fatalf("the mutated file does not parse: %v", err)
	}
	if _, err := (&types.Config{}).Check("a", mset, []*ast.File{f}, nil); err != nil {
		t.Errorf("the mutated file does not type-check: %v", err)
	}
}
