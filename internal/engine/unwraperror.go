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

// unwrappedErrors makes each %w verb in the format of a fmt.Errorf call a %v,
// which keeps the message and drops the wrapped error from the chain. fmtName
// is the name the file calls fmt by.
func unwrappedErrors(mutations map[ast.Node][]StatementMutation, file *token.File, call *ast.CallExpr, fmtName string) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || fmtName == "" || sel.Sel.Name != "Errorf" || len(call.Args) == 0 {
		return
	}
	if pkg, ok := sel.X.(*ast.Ident); !ok || pkg.Name != fmtName {
		return
	}
	format, ok := call.Args[0].(*ast.BasicLit)
	// The parser drops the carriage returns of a raw string, and an offset in
	// what is left is not one in the file.
	if !ok || format.Kind != token.STRING || int(format.ValueEnd-format.ValuePos) != len(format.Value) {
		return
	}
	for _, v := range wrapVerbs(format.Value) {
		w := file.Offset(format.ValuePos) + v.letter
		mutations[call] = append(mutations[call], StatementMutation{
			Type: mutator.UnwrapError, Compiles: true,
			Pos: format.ValuePos + token.Pos(v.start), End: format.ValuePos + token.Pos(v.letter+1),
			Edits: []mutator.Edit{{Text: "v", From: w, To: w + 1}},
		})
	}
}

// fmtName returns the name file imports fmt under, or "" when it can't call
// fmt.Errorf by a qualified name.
func fmtName(file *ast.File) string {
	name := ""
	for _, imp := range file.Imports {
		switch path, _ := strconv.Unquote(imp.Path.Value); {
		case path != "fmt":
		case imp.Name == nil:
			name = "fmt"
		case imp.Name.Name != "_" && imp.Name.Name != ".":
			name = imp.Name.Name
		}
	}

	return name
}

// wrapVerb is a %w in a format string: the offsets of its percent sign and of
// its letter.
type wrapVerb struct{ start, letter int }

// wrapVerbs returns the %w verbs of a format string, skipping %% and reading
// past flags, width, precision and argument indexes.
func wrapVerbs(format string) []wrapVerb {
	var verbs []wrapVerb
	// A range loop, so no mutant can make the scan run forever; done marks
	// where the last verb ended.
	done := -1
	for i := range len(format) {
		if i <= done || format[i] != '%' {
			continue
		}
		rest := strings.TrimLeft(format[i+1:], "+-# 0123456789.*[]")
		done = len(format) - len(rest)
		if strings.HasPrefix(rest, "w") {
			verbs = append(verbs, wrapVerb{start: i, letter: done})
		}
	}

	return verbs
}
