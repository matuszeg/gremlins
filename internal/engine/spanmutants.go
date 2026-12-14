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
	// fmtName is the name the file imports fmt under, empty when it can't
	// call fmt.Errorf by a qualified name.
	fmtName string
}

func newSpanFinder(file *ast.File) spanFinder {
	var f spanFinder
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
		return breakAfterFirst(n)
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

// breakAfterFirst ends a range loop's body with a break, so it handles only
// the first element. It is reported at the body's first statement, whose
// coverage says the body ran. A body that already ends by leaving the
// iteration gains nothing.
func breakAfterFirst(loop *ast.RangeStmt) []spanMutation {
	body := loop.Body.List
	if len(body) == 0 {
		return nil
	}
	if leaves(body[len(body)-1]) {
		return nil
	}
	// Semicolons, so the break stands as its own statement wherever the
	// closing brace sits.
	rbrace := loop.Body.Rbrace

	return []spanMutation{{mt: mutator.BreakRange, start: rbrace, end: rbrace, text: ";break;", at: body[0].Pos()}}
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
