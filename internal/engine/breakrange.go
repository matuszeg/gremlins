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

	"github.com/go-gremlins/gremlins/internal/mutator"
)

// breakAfterFirst makes a range loop stop after its first element on every
// path: a break ends its body, and each continue that would start the next
// element becomes a break. A continue inside a switch or select needs the
// loop's label to break it, so the mutant gives the loop one if it has none.
// It is reported at the body's first statement, whose coverage says the body
// ran. A loop it would not change, empty or ending by leaving with no
// continue of its own, has no mutant.
func breakAfterFirst(mutations map[ast.Node][]StatementMutation, file *token.File, loop *ast.RangeStmt, labels rangeLabels) {
	body := loop.Body.List
	if len(body) == 0 {
		return
	}
	var edits []mutator.Edit
	edit := func(from, to token.Pos, text string) {
		edits = append(edits, mutator.Edit{Text: text, From: file.Offset(from), To: file.Offset(to)})
	}
	label := labels.of[loop]
	for _, c := range loopContinues(loop.Body, label) {
		text := "break"
		if c.Label != nil || c.inSwitch {
			if label == "" {
				label = labels.add()
				edit(loop.For, loop.For+token.Pos(len("for")), label+": for")
			}
			text += " " + label
		}
		edit(c.Pos(), c.End(), text)
	}
	// Semicolons, so the break stands as its own statement wherever the
	// closing brace sits.
	if !leaves(body[len(body)-1]) {
		edit(loop.Body.Rbrace, loop.Body.End(), ";break;}")
	}
	if len(edits) == 0 {
		return
	}
	// The label can come after a continue outside the switch.
	slices.SortFunc(edits, func(a, b mutator.Edit) int { return a.From - b.From })
	mutations[loop] = append(mutations[loop], StatementMutation{
		Type: mutator.BreakRange, Pos: body[0].Pos(), End: body[0].End(), Edits: edits,
	})
}

// rangeLabels are the labels of a function's range loops, and all its labels,
// for one that a mutant adds to be new.
type rangeLabels struct {
	of    map[*ast.RangeStmt]string
	taken map[string]bool
}

func newRangeLabels(root ast.Node) rangeLabels {
	labels := rangeLabels{of: map[*ast.RangeStmt]string{}, taken: map[string]bool{}}
	ast.Inspect(root, func(n ast.Node) bool {
		if n, ok := n.(*ast.LabeledStmt); ok {
			labels.taken[n.Label.Name] = true
			if loop, ok := n.Stmt.(*ast.RangeStmt); ok {
				labels.of[loop] = n.Label.Name
			}
		}

		return true
	})

	return labels
}

// add returns a label that is not taken yet, and takes it.
func (l rangeLabels) add() string {
	name := "gremlinsRange"
	for n := 2; l.taken[name]; n++ {
		name = "gremlinsRange" + strconv.Itoa(n)
	}
	l.taken[name] = true

	return name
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
				ours := !inLoop
				if c.Label != nil {
					ours = c.Label.Name == label
				}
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

// leaves reports whether stmt ends the iteration it closes: a return, a
// branch or a panic.
func leaves(stmt ast.Stmt) bool {
	switch s := stmt.(type) {
	case *ast.ReturnStmt, *ast.BranchStmt:
		return true
	case *ast.ExprStmt:
		if call, ok := s.X.(*ast.CallExpr); ok {
			id, ok := call.Fun.(*ast.Ident)

			return ok && id.Name == "panic"
		}
	}

	return false
}
