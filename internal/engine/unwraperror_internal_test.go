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
	"go/parser"
	"go/token"
	"testing"

	"github.com/google/go-cmp/cmp"
)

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
		"in a raw string over several lines": {
			src:  "package a\n\nimport \"fmt\"\n\nvar e = fmt.Errorf(`read:\n%w`, nil)\n",
			want: []string{`UNWRAP_ERROR "w" -> "v"`},
		},
		"a raw string with carriage returns": {
			src: "package a\n\nimport \"fmt\"\n\nvar e = fmt.Errorf(`read:\r\n%w`, nil)\n",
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
		"a call without arguments, and a format that is no string": {
			src: "package a\n\nimport \"fmt\"\n\nvar a, b = fmt.Errorf(), fmt.Errorf('w')\n",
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
			if diff := cmp.Diff(tc.want, statementEdits(t, tc.src)); diff != "" {
				t.Errorf("statement mutants (-want +got):\n%s", diff)
			}
		})
	}
}

// TestUnwrapErrorIsReportedAtItsVerb also checks that no type check is asked
// for: a verb can't stop the code compiling.
func TestUnwrapErrorIsReportedAtItsVerb(t *testing.T) {
	t.Parallel()
	set := token.NewFileSet()
	file, err := parser.ParseFile(set, "a.go", "package a\n\nimport \"fmt\"\n\nvar e = fmt.Errorf(\"a %-3w\", nil)\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, sms := range StatementMutations(set.File(file.Pos()), file) {
		for _, sm := range sms {
			found++
			if pos, end := set.Position(sm.Pos), set.Position(sm.End); pos.Line != 5 || pos.Column != 23 || end.Column != 27 {
				t.Errorf("reported at %s to %s, want 5:23 to 27", pos, end)
			}
			if !sm.Compiles {
				t.Error("asks for a type check")
			}
		}
	}
	if found != 1 {
		t.Errorf("%d mutants, want 1", found)
	}
}

func TestWrapVerbs(t *testing.T) {
	t.Parallel()
	for format, want := range map[string][]wrapVerb{
		`"%w"`:       {{1, 2}},
		`"%v %w %s"`: {{4, 5}},
		`"%%w %w"`:   {{5, 6}},
		`"%+.2[2]w"`: {{1, 8}},
		`"%"`:        nil,
		`"plain"`:    nil,
		`"%d%w"`:     {{3, 4}},
		`%`:          nil,
		`%+`:         nil,
		`%w%%%w`:     {{0, 1}, {4, 5}},
	} {
		if diff := cmp.Diff(want, wrapVerbs(format), cmp.AllowUnexported(wrapVerb{})); diff != "" {
			t.Errorf("%s (-want +got):\n%s", format, diff)
		}
	}
}
