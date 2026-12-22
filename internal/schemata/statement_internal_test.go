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

package schemata

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/tools/go/packages"

	"github.com/go-gremlins/gremlins/internal/gomodule"
	"github.com/go-gremlins/gremlins/internal/mutator"
)

// TestSitesOfStatementMutants places mutants made of edits at the smallest statement
// that holds each edit, one site per statement, and nets the ones the loaded
// source does not hold where the engine found them.
func TestSitesOfStatementMutants(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(string(filepath.Separator), "m", "p")
	src := "package p\n\nfunc F(a int) bool { if a > 1 { return a > 2 }; return a > 3 }\n\nvar v = 4\n"
	fset := token.NewFileSet()
	var files []*ast.File
	for _, name := range []string{"other.go", "p.go"} {
		f, err := parser.ParseFile(fset, filepath.Join(dir, name), src, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, f)
	}
	at := func(text string) token.Position {
		off := strings.Index(src, text)
		line := strings.Count(src[:off], "\n") + 1

		return token.Position{Filename: filepath.Join(dir, "p.go"), Offset: off, Line: line, Column: off - strings.LastIndex(src[:off], "\n")}
	}
	edit := func(old, text string) mutator.Edit {
		off := strings.Index(src, old)

		return mutator.Edit{Text: text, From: off, To: off + len(old)}
	}
	first, moved, shifted := at("return a > 2"), at("return a > 2"), at("return a > 2")
	moved.Line++
	shifted.Column++
	past := edit("a > 2", "true")
	past.To = len(src) + 1
	muts := []mutator.Mutator{
		fakeMutant{typ: mutator.ReturnBool, pos: moved, edits: []mutator.Edit{edit("a > 2", "true")}},
		fakeMutant{typ: mutator.ReturnBool, pos: shifted, edits: []mutator.Edit{edit("a > 2", "true")}},
		fakeMutant{typ: mutator.ReturnBool, pos: first, edits: []mutator.Edit{past}},
		fakeMutant{typ: mutator.ReturnBool, pos: at("v = 4"), edits: []mutator.Edit{edit("4", "5")}},
		fakeMutant{typ: mutator.ReturnBool, pos: first, edits: []mutator.Edit{edit("a > 2", "true")}},
		fakeMutant{typ: mutator.ReturnBool, pos: at("return a > 3"), edits: []mutator.Edit{edit("a > 3", "true")}},
		fakeMutant{typ: mutator.ReturnBool, pos: first, edits: []mutator.Edit{edit("a > 2", "false")}},
		fakeMutant{typ: mutator.ReturnBool, pos: at("if a"), edits: []mutator.Edit{edit("a > 1", "true"), edit("a > 2", "true")}},
	}
	p := &preparer{mod: gomodule.GoModule{Root: "/"}, muts: muts, reasons: make([]string, len(muts))}
	sites := p.sites(&packages.Package{Fset: fset, Syntax: files}, []int{0, 1, 2, 3, 4, 5, 6, 7})
	for i, reason := range p.reasons {
		if netted := strings.Contains(reason, "no statement at"); netted != (i < 4) || !netted && reason != "" {
			t.Errorf("mutant %d: reason %q", i, reason)
		}
	}
	type placed struct {
		text string
		ids  []int
	}
	want := []placed{{"return a > 2", []int{5, 7, 8}}, {"return a > 3", []int{6}}, {"if a > 1 { return a > 2 }", []int{8}}}
	if len(sites) != len(want) {
		t.Fatalf("%d sites, want %d", len(sites), len(want))
	}
	for i, s := range sites {
		if tf := fset.File(s.Node.Pos()); tf.Name() != filepath.Join(dir, "p.go") || src[tf.Offset(s.Node.Pos()):tf.Offset(s.Node.End())] != want[i].text {
			t.Errorf("site %d is not at %q of p.go", i, want[i].text)
		}
		if len(s.Muts) != len(want[i].ids) {
			t.Fatalf("site %d has %d mutants, want %d", i, len(s.Muts), len(want[i].ids))
		}
		for j, m := range s.Muts {
			if m.ID != want[i].ids[j] || m.Type != mutator.ReturnBool || len(m.Edits) != 1 {
				t.Errorf("site %d: mutant %+v, want ID %d with one edit", i, m, want[i].ids[j])
			}
		}
	}
}

// TestReturnForm checks the text a return becomes, and the sites refused.
func TestReturnForm(t *testing.T) {
	t.Parallel()
	const src = "package p\n\nfunc F(a int) bool { return /* c */ a > 2 }\n"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	file := fset.File(f.Pos())
	pos := func(text string) token.Pos { return file.Pos(strings.Index(src, text)) }
	expr, end := pos("a > 2"), pos(" }\n")
	edit := func(text string) []Edit { return []Edit{{Text: text, From: expr, To: end}} }
	ret := smallestStatement(f, edit(""))
	const rt, other = mutator.ReturnBool, mutator.ArithmeticBase
	for name, tc := range map[string]struct {
		want, refusal string
		muts          []Mutant
	}{
		"both": {
			muts: []Mutant{{ID: 3, Type: rt, Edits: edit("true")}, {ID: 4, Type: rt, Edits: edit("false")}},
			want: "switch zActive { case 3: zReached(); return /* c */ true; case 4: zReached(); return /* c */ false; }; return /* c */ a > 2",
		},
		"two edits": {
			muts: []Mutant{{ID: 1, Type: rt, Edits: []Edit{{Text: "b", From: expr, To: expr + 1}, {Text: "3", From: end - 1, To: end}}}},
			want: "switch zActive { case 1: zReached(); return /* c */ b > 3; }; return /* c */ a > 2",
		},
		"another mutator": {muts: []Mutant{{ID: 1, Type: other, Edits: edit("true")}}, refusal: "no form for ARITHMETIC_BASE"},
		"a second mutant's": {
			muts:    []Mutant{{ID: 1, Type: rt, Edits: edit("true")}, {ID: 0, Type: rt, Edits: edit("false")}},
			refusal: "IDs start at 1",
		},
		"no edits":       {muts: []Mutant{{ID: 1, Type: rt}}, refusal: "are not in the statement"},
		"edits before":   {muts: []Mutant{{ID: 1, Type: rt, Edits: []Edit{{From: ret.Pos() - 1, To: end}}}}, refusal: "are not in the statement"},
		"edits past it":  {muts: []Mutant{{ID: 1, Type: rt, Edits: []Edit{{From: expr, To: end + 1}}}}, refusal: "are not in the statement"},
		"no mutant":      {refusal: "no mutants"},
		"from its start": {muts: []Mutant{{ID: 1, Type: rt, Edits: []Edit{{Text: "panic(1)", From: ret.Pos(), To: end}}}}, want: "switch zActive { case 1: zReached(); panic(1); }; return /* c */ a > 2"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rw := NewRewriter(nil, []*ast.File{f}, "z", &HelperSet{})
			got, err := rw(Site{Node: ret, Muts: tc.muts}, func(n ast.Node) string {
				return src[file.Offset(n.Pos()):file.Offset(n.End())]
			})
			if got != tc.want || (tc.refusal != "") != errors.Is(err, ErrUnsupported) || err != nil && !strings.Contains(err.Error(), tc.refusal) {
				t.Errorf("got %q, %v; want %q, refusal %q", got, err, tc.want, tc.refusal)
			}
		})
	}
}

// TestBreakForms places a mutant that edits a range loop in several places and
// checks the text of each site, and the sites refused.
func TestBreakForms(t *testing.T) {
	t.Parallel()
	const src = "package p\n\nfunc F(s []int) { for range s { if s == nil { continue }; f(s); g(s) } }\n"
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, "p.go", src, parser.ParseComments)
	if err != nil {
		t.Fatal(err)
	}
	file := fset.File(f.Pos())
	edit := func(old, text string) Edit {
		from := file.Pos(strings.Index(src, old))

		return Edit{Text: text, From: from, To: from + token.Pos(len(old))}
	}
	label, cont := edit("for", "l: for"), edit("continue", "break l")
	end := edit("} }\n", ";break;}")
	end.To = end.From + 1
	const br, inv = mutator.BreakRange, mutator.InvertLoopControl

	sites := editSites(f, Mutant{ID: 5, Type: br, Edits: []Edit{label, cont, end}})
	if len(sites) != 3 {
		t.Fatalf("%d sites, want one for each edit", len(sites))
	}
	loop, branch, body := sites[0], sites[1], sites[2]
	if two := editSites(f, Mutant{ID: 5, Type: br, Edits: []Edit{edit("f(s", "h(t"), edit("g(s", "h(t")}}); len(two) != 2 {
		t.Errorf("edits of two statements placed at %v", two)
	}
	arg := edit("f(s", "")
	arg.From = arg.To - 1
	if row := editSites(f, Mutant{ID: 5, Type: br, Edits: []Edit{edit("f(", "h("), arg, edit("g(s", "h(t")}}); len(row) != 2 || len(row[0].Muts[0].Edits) != 2 {
		t.Errorf("two edits of one statement, and one of the next, placed at %v", row)
	}
	if none := editSites(f, Mutant{ID: 5, Type: br, Edits: []Edit{cont, edit("package", "")}}); none != nil {
		t.Errorf("an edit outside a statement placed at %v", none)
	}

	with := func(s Site, muts ...Mutant) Site {
		return Site{Node: s.Node, Tok: s.Tok, Muts: muts}
	}
	for name, tc := range map[string]struct {
		want, refusal string
		site          Site
	}{
		"the label, for every mutant": {site: loop, want: "l: for range s { if s == nil { continue }; f(s); g(s) }"},
		"the end of the body": {
			site: body, want: "{ if s == nil { continue }; f(s); g(s) ; if zActive == 5 { zReached(); break };  }",
		},
		"a continue": {site: branch, want: "if zActive == 5 { zReached(); break l }; continue"},
		"a continue with another mutant": {
			site: with(branch, Mutant{ID: 4, Type: inv}, branch.Muts[0]),
			want: "if zActive == 5 { zReached(); break l }; if zXor(4, false) { break } else { continue }",
		},
		"a continue with a mutant of no form": {
			site: with(branch, branch.Muts[0], Mutant{ID: 4, Type: mutator.ReturnBool}), refusal: "no form for RETURN_BOOL",
		},
		"a loop with another mutant": {site: with(loop, Mutant{ID: 4, Type: mutator.ReturnBool}), refusal: "no form for RETURN_BOOL"},
		"no ID":                      {site: with(branch, Mutant{Type: br, Edits: []Edit{cont}}), refusal: "IDs start at 1"},
		"two edits":                  {site: with(body, Mutant{ID: 5, Type: br, Edits: []Edit{cont, end}}), refusal: "does not have one edit"},
		"an edit of another node":    {site: with(branch, Mutant{ID: 5, Type: br, Edits: []Edit{end}}), refusal: "does not have one edit"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			rw := NewRewriter(nil, []*ast.File{f}, "z", &HelperSet{})
			got, err := rw(tc.site, func(n ast.Node) string {
				return src[file.Offset(n.Pos()):file.Offset(n.End())]
			})
			if got != tc.want || (tc.refusal != "") != errors.Is(err, ErrUnsupported) || err != nil && !strings.Contains(err.Error(), tc.refusal) {
				t.Errorf("got %q, %v; want %q, refusal %q", got, err, tc.want, tc.refusal)
			}
		})
	}
}
