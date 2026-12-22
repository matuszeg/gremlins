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

	"github.com/go-gremlins/gremlins/internal/mutator"
)

// breakRangeEdits returns, for each BREAK_RANGE mutant in src, the source its
// edits replace and their replacements.
func breakRangeEdits(t *testing.T, src string) []string {
	t.Helper()
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "a.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	mutations := StatementMutations(set.File(file.Pos()), file)
	var got []string
	ast.Inspect(file, func(n ast.Node) bool {
		for _, sm := range mutations[n] {
			if sm.Type != mutator.BreakRange {
				continue
			}
			var edits []string
			for _, e := range sm.Edits {
				edits = append(edits, fmt.Sprintf("%q -> %q", src[e.From:e.To], e.Text))
			}
			got = append(got, "BREAK_RANGE "+strings.Join(edits, ", "))
		}

		return true
	})

	return got
}

func TestBreakRangeMutants(t *testing.T) {
	t.Parallel()
	testCases := map[string]struct {
		src  string
		want []string
	}{
		"a range body gets a break before its closing brace": {
			src:  "package a\n\nfunc F(xs []int) (s int) {\n\tfor _, x := range xs {\n\t\ts += x\n\t}\n\treturn\n}\n",
			want: []string{`BREAK_RANGE "}" -> ";break;}"`},
		},
		"a range body that already leaves the loop, or is empty, is left": {
			src: "package a\n\nfunc F(xs []int) int {\n\tfor range xs {\n\t}\n\tfor _, x := range xs {\n\t\treturn x\n\t}\n" +
				"\tfor range xs {\n\t\tbreak\n\t}\n\tfor range xs {\n\t\tpanic(1)\n\t}\n\treturn 0\n}\n",
		},
		// The loop stops after its first element on every path: a continue
		// of its own becomes a break.
		"a continue of the loop becomes a break": {
			src:  "package a\n\nfunc F(xs []int) (s int) {\n\tfor _, x := range xs {\n\t\tif x < 0 {\n\t\t\tcontinue\n\t\t}\n\t\ts += x\n\t}\n\treturn\n}\n",
			want: []string{`BREAK_RANGE "continue" -> "break", "}" -> ";break;}"`},
		},
		"a body ending in continue gets no break of its own": {
			src:  "package a\n\nfunc F(xs []int, f func(int)) {\n\tfor _, x := range xs {\n\t\tf(x)\n\t\tcontinue\n\t}\n}\n",
			want: []string{`BREAK_RANGE "continue" -> "break"`},
		},
		"a continue in a switch breaks the loop by a new label": {
			src:  "package a\n\nfunc F(xs []int) (s int) {\n\tfor _, x := range xs {\n\t\tswitch x {\n\t\tcase 0:\n\t\t\tcontinue\n\t\t}\n\t\ts += x\n\t}\n\treturn\n}\n",
			want: []string{`BREAK_RANGE "for" -> "gremlinsRange: for", "continue" -> "break gremlinsRange", "}" -> ";break;}"`},
		},
		"a new label comes before a continue that needs none": {
			src:  "package a\n\nfunc F(xs []int) {\n\tfor _, x := range xs {\n\t\tif x < 0 {\n\t\t\tcontinue\n\t\t}\n\t\tswitch {\n\t\tdefault:\n\t\t\tcontinue\n\t\t}\n\t}\n}\n",
			want: []string{`BREAK_RANGE "for" -> "gremlinsRange: for", "continue" -> "break", "continue" -> "break gremlinsRange", "}" -> ";break;}"`},
		},
		"a new label is one the function does not use": {
			src:  "package a\n\nfunc F(xs []int, c chan int) {\ngremlinsRange:\n\tfor {\n\t\tbreak gremlinsRange\n\t}\n\tfor range xs {\n\t\tselect {\n\t\tcase <-c:\n\t\t\tcontinue\n\t\t}\n\t}\n}\n",
			want: []string{`BREAK_RANGE "for" -> "gremlinsRange2: for", "continue" -> "break gremlinsRange2", "}" -> ";break;}"`},
		},
		"a new label skips every name taken": {
			src: "package a\n\nfunc F(xs []int) {\n\tfor range xs {\n\t\tswitch {\n\t\tdefault:\n\t\t\tcontinue\n\t\t}\n\t}\n\tgoto gremlinsRange2\ngremlinsRange2:\n\tfor range xs {\n\t\tswitch {\n\t\tdefault:\n\t\t\tcontinue\n\t\t}\n\t}\n\tfor range xs {\n\t\tswitch {\n\t\tdefault:\n\t\t\tcontinue\n\t\t}\n\t}\n}\n",
			want: []string{
				`BREAK_RANGE "for" -> "gremlinsRange: for", "continue" -> "break gremlinsRange", "}" -> ";break;}"`,
				`BREAK_RANGE "continue" -> "break gremlinsRange2", "}" -> ";break;}"`,
				`BREAK_RANGE "for" -> "gremlinsRange3: for", "continue" -> "break gremlinsRange3", "}" -> ";break;}"`,
			},
		},
		"a labelled loop keeps its label, and its continues from nested loops": {
			src: "package a\n\nfunc F(xss [][]int) (s int) {\nouter:\n\tfor _, xs := range xss {\n\t\tfor _, x := range xs {\n\t\t\tif x < 0 {\n\t\t\t\tcontinue outer\n\t\t\t}\n\t\t\tif x == 0 {\n\t\t\t\tcontinue\n\t\t\t}\n\t\t\ts += x\n\t\t}\n\t\tswitch {\n\t\tcase s > 9:\n\t\t\tcontinue\n\t\t}\n\t}\n\treturn\n}\n",
			want: []string{
				`BREAK_RANGE "continue outer" -> "break outer", "continue" -> "break outer", "}" -> ";break;}"`,
				`BREAK_RANGE "continue" -> "break", "}" -> ";break;}"`,
			},
		},
		"a function literal's continue is its own": {
			src:  "package a\n\nfunc F(xs []int) {\n\tfor range xs {\n\t\tfunc() {\n\t\t\tfor range xs {\n\t\t\t\tcontinue\n\t\t\t}\n\t\t}()\n\t\treturn\n\t}\n}\n",
			want: []string{`BREAK_RANGE "continue" -> "break"`},
		},
		"a function literal's label is its own": {
			src:  "package a\n\nfunc F(xs []int) {\nouter:\n\tfor range xs {\n\t\tfunc() {\n\t\touter:\n\t\t\tfor range xs {\n\t\t\t\tfor {\n\t\t\t\t\tcontinue outer\n\t\t\t\t}\n\t\t\t}\n\t\t}()\n\t\tif len(xs) > 1 {\n\t\t\tcontinue outer\n\t\t}\n\t\treturn\n\t}\n}\n",
			want: []string{`BREAK_RANGE "continue outer" -> "break outer"`, `BREAK_RANGE "continue outer" -> "break outer", "}" -> ";break;}"`},
		},
		"a range body that ends in another call": {
			src:  "package a\n\nfunc F(xs []int, f func(int)) {\n\tfor _, x := range xs {\n\t\tf(x)\n\t}\n}\n",
			want: []string{`BREAK_RANGE "}" -> ";break;}"`},
		},
	}
	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if diff := cmp.Diff(tc.want, breakRangeEdits(t, tc.src)); diff != "" {
				t.Errorf("break_range mutants (-want +got):\n%s", diff)
			}
		})
	}
}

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
	var found []StatementMutation
	for _, sms := range StatementMutations(set.File(file.Pos()), file) {
		found = append(found, sms...)
	}
	if len(found) != 1 {
		t.Fatalf("got %d mutants, want 1", len(found))
	}
	m := newStatementMutant("example.com/a", set, file, found[0])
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
	// The select, whose coverage says the body ran.
	if pos, end := m.Position(), m.EndPosition(); pos.Line != 5 || pos.Column != 3 || end.Line != 9 || end.Column != 4 {
		t.Errorf("reported at %s to %s, want 5:3 to 9:4", pos, end)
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
