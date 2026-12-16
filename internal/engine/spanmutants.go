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
	"go/ast"
	"go/token"
	"slices"
	"strconv"
	"strings"

	"github.com/go-gremlins/gremlins/internal/mutator"
)

// spanMutation replaces the source from start to end with text: a mutation no
// swap of one operator token can make, such as a returned expression made a
// constant.
type spanMutation struct {
	text  string
	mt    mutator.Type
	start token.Pos
	end   token.Pos
	// at, when set, is where the mutant is reported and whose coverage
	// decides it, in place of the span: an inserted break is about the body
	// it ends having run.
	at token.Pos
	// more are further edits of the same mutant, none overlapping another.
	more []spanEdit
}

// spanEdit replaces the source from start to end with text.
type spanEdit struct {
	text       string
	start, end token.Pos
}

// edits is every edit of the mutant, the span's own first.
func (s spanMutation) edits() []spanEdit {
	return append([]spanEdit{{text: s.text, start: s.start, end: s.end}}, s.more...)
}

func (s spanMutation) reportedAt() token.Pos {
	if s.at.IsValid() {
		return s.at
	}

	return s.start
}

func (s spanMutation) reportedEnd() token.Pos {
	if s.at.IsValid() {
		return s.at
	}

	return s.end
}

// spanFinder finds the span mutants of one file.
type spanFinder struct {
	// labels names the label of each labelled range loop.
	labels map[*ast.RangeStmt]string
	// names holds every identifier and label of the file, for a label the
	// mutant adds to be new.
	names map[string]bool
	// fmtName is the name the file imports fmt under, empty when it can't
	// call fmt.Errorf by a qualified name.
	fmtName string
}

func newSpanFinder(file *ast.File) spanFinder {
	f := spanFinder{labels: map[*ast.RangeStmt]string{}, names: map[string]bool{}}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.Ident:
			f.names[n.Name] = true
		case *ast.LabeledStmt:
			if loop, ok := n.Stmt.(*ast.RangeStmt); ok {
				f.labels[loop] = n.Label.Name
			}
		}

		return true
	})
	for _, imp := range file.Imports {
		if path, _ := strconv.Unquote(imp.Path.Value); path != "fmt" {
			continue
		}
		name := "fmt"
		if imp.Name != nil {
			name = imp.Name.Name
		}
		// Neither import gives fmt a name to call Errorf by.
		if name == "_" || name == "." {
			continue
		}
		f.fmtName = name
	}

	return f
}

// mutations returns the span mutants node holds.
func (f spanFinder) mutations(node ast.Node) []spanMutation {
	switch n := node.(type) {
	case *ast.FuncDecl:
		return boolReturns(n.Type, n.Body)
	case *ast.FuncLit:
		return boolReturns(n.Type, n.Body)
	case *ast.CallExpr:
		return f.wrapVerbs(n)
	case *ast.ForStmt:
		return falseCondition(n)
	case *ast.RangeStmt:
		return f.breakAfterFirst(n)
	case *ast.DeferStmt:
		// The call then runs where it is written, not when the function returns.
		if releasesLock(n.Call) {
			return nil
		}

		return []spanMutation{{mt: mutator.RemoveDefer, start: n.Defer, end: n.Call.Pos()}}
	default:
		return nil
	}
}

// wrapVerbs makes each %w verb in the format of a fmt.Errorf call a %v, which
// keeps the message and drops the wrapped error from the chain.
func (f spanFinder) wrapVerbs(call *ast.CallExpr) []spanMutation {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || f.fmtName == "" || sel.Sel.Name != "Errorf" || len(call.Args) == 0 {
		return nil
	}
	if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != f.fmtName {
		return nil
	}
	lit, ok := call.Args[0].(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return nil
	}
	var mutations []spanMutation
	// The source text, so an offset in it is an offset in the file.
	for _, at := range wrapVerbOffsets(lit.Value) {
		start := lit.ValuePos + token.Pos(at)
		mutations = append(mutations, spanMutation{mt: mutator.UnwrapError, start: start, end: start + 1, text: "v"})
	}

	return mutations
}

// wrapVerbOffsets returns the offset of the verb letter of each %w in a
// format string, skipping %% and reading past flags, width and precision.
func wrapVerbOffsets(format string) []int {
	var offsets []int
	// A range loop, so no mutant can make the scan run forever; done marks
	// where the last verb ended.
	done := -1
	for i := range len(format) {
		if i <= done || format[i] != '%' {
			continue
		}
		j := i + 1
		for j < len(format) && strings.IndexByte("+-# 0123456789.*[]", format[j]) >= 0 {
			j++
		}
		if j < len(format) && format[j] == 'w' {
			offsets = append(offsets, j)
		}
		done = j
	}

	return offsets
}

// boolReturns makes each expression a function whose one result is a bool
// returns into true, and into false, unless it already is that constant.
func boolReturns(fn *ast.FuncType, body *ast.BlockStmt) []spanMutation {
	if body == nil || !returnsOneBool(fn) {
		return nil
	}
	var mutations []spanMutation
	ast.Inspect(body, func(node ast.Node) bool {
		switch n := node.(type) {
		case *ast.FuncLit:
			// Its returns are its own, and mutations visits it.
			return false
		case *ast.ReturnStmt:
			// A bare return of a named result has no expression to replace.
			if len(n.Results) != 1 {
				return false
			}
			expr := n.Results[0]
			for _, constant := range []string{"true", falseLiteral} {
				if id, ok := expr.(*ast.Ident); ok && id.Name == constant {
					continue
				}
				mutations = append(mutations, spanMutation{
					mt: mutator.ReturnBool, start: expr.Pos(), end: expr.End(), text: constant,
				})
			}

			return false
		}

		return true
	})

	return mutations
}

// returnsOneBool reports whether a function has a single result of the
// predeclared type bool. A named type of bool is not recognised.
func returnsOneBool(fn *ast.FuncType) bool {
	if fn.Results == nil || len(fn.Results.List) != 1 || len(fn.Results.List[0].Names) > 1 {
		return false
	}
	id, ok := fn.Results.List[0].Type.(*ast.Ident)

	return ok && id.Name == "bool"
}

const falseLiteral = "false"

// falseCondition makes a for loop's condition false, so its body never runs.
func falseCondition(loop *ast.ForStmt) []spanMutation {
	if loop.Cond == nil {
		return nil
	}
	if id, ok := loop.Cond.(*ast.Ident); ok && id.Name == falseLiteral {
		return nil
	}

	return []spanMutation{{mt: mutator.SkipLoop, start: loop.Cond.Pos(), end: loop.Cond.End(), text: falseLiteral}}
}

// breakAfterFirst makes a range loop stop after its first element on every
// path: a break ends its body, and each continue that would start the next
// element becomes a break. A continue inside a switch or select needs the
// loop's label to break it, so the mutant gives the loop one if it has none.
// It is reported at the body's first statement, whose coverage says the body
// ran. A loop it would not change, empty or ending by leaving with no
// continue of its own, has no mutant.
func (f spanFinder) breakAfterFirst(loop *ast.RangeStmt) []spanMutation {
	body := loop.Body.List
	if len(body) == 0 {
		return nil
	}
	label := f.labels[loop]
	var edits []spanEdit
	var needLabel []*ast.BranchStmt
	for _, c := range loopContinues(loop.Body, label) {
		switch {
		case c.Label != nil:
			edits = append(edits, spanEdit{start: c.Pos(), end: c.End(), text: "break " + label})
		case c.inSwitch:
			needLabel = append(needLabel, c.BranchStmt)
		default:
			edits = append(edits, spanEdit{start: c.Pos(), end: c.End(), text: "break"})
		}
	}
	if len(needLabel) > 0 && label == "" {
		label = f.newLabel()
		edits = append(edits, spanEdit{start: loop.For, end: loop.For, text: label + ": "})
	}
	for _, c := range needLabel {
		edits = append(edits, spanEdit{start: c.Pos(), end: c.End(), text: "break " + label})
	}
	// Semicolons, so the break stands as its own statement wherever the
	// closing brace sits.
	if !leaves(body[len(body)-1]) {
		edits = append([]spanEdit{{start: loop.Body.Rbrace, end: loop.Body.Rbrace, text: ";break;"}}, edits...)
	}
	if len(edits) == 0 {
		return nil
	}
	slices.SortFunc(edits, func(a, b spanEdit) int { return int(a.start) - int(b.start) })

	return []spanMutation{{
		mt: mutator.BreakRange, start: edits[0].start, end: edits[0].end, text: edits[0].text,
		more: edits[1:], at: body[0].Pos(),
	}}
}

// loopContinue is a continue that starts a loop's next iteration, and whether
// it stands inside a switch or select of the loop's body.
type loopContinue struct {
	*ast.BranchStmt
	inSwitch bool
}

// loopContinues returns the continues in body that continue its loop: those
// with its label, and those with none outside a nested loop. A function
// literal's continues are its own.
func loopContinues(body *ast.BlockStmt, label string) []loopContinue {
	var out []loopContinue
	var walk func(n ast.Node, inLoop, inSwitch bool)
	walk = func(n ast.Node, inLoop, inSwitch bool) {
		ast.Inspect(n, func(c ast.Node) bool {
			if c == n {
				return true
			}
			switch c := c.(type) {
			case *ast.FuncLit:
				return false
			case *ast.ForStmt, *ast.RangeStmt:
				walk(c, true, inSwitch)

				return false
			case *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
				walk(c, inLoop, true)

				return false
			case *ast.BranchStmt:
				ours := c.Label == nil && !inLoop || c.Label != nil && label != "" && c.Label.Name == label
				if c.Tok == token.CONTINUE && ours {
					out = append(out, loopContinue{BranchStmt: c, inSwitch: inSwitch})
				}
			}

			return true
		})
	}
	walk(body, false, false)

	return out
}

// newLabel returns a label no name of the file has, and takes it.
func (f spanFinder) newLabel() string {
	name := "gremlinsRange"
	for n := 2; f.names[name]; n++ {
		name = "gremlinsRange" + strconv.Itoa(n)
	}
	f.names[name] = true

	return name
}

// leaves reports whether stmt ends the iteration it closes: a return, a
// branch or a panic.
func leaves(stmt ast.Stmt) bool {
	switch s := stmt.(type) {
	case *ast.ReturnStmt, *ast.BranchStmt:
		return true
	case *ast.ExprStmt:
		call, ok := s.X.(*ast.CallExpr)
		if !ok {
			return false
		}
		id, ok := call.Fun.(*ast.Ident)

		return ok && id.Name == "panic"
	default:
		return false
	}
}

// releasesLock reports whether call is x.Unlock() or x.RUnlock(). Unlocking
// at once leaves the rest of the function unguarded, which only a test racing
// two callers can see, so such mutants mostly survive as noise.
func releasesLock(call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)

	return ok && len(call.Args) == 0 && (sel.Sel.Name == "Unlock" || sel.Sel.Name == "RUnlock")
}
