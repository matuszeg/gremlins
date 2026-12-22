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

package schemata_test

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"slices"
	"testing"

	"github.com/go-gremlins/gremlins/internal/mutator"
)

// fixture is a module under testdata/<name> that the behaviour harness runs
// under each of its mutants, with and without schemata: <name>_go is its package, and
// <name>_test_go its TestPrint, which prints what the package does for chosen
// values. Its functions keep no state between calls and end under every mutant.
type fixture struct {
	name string
	// mutators are the types whose mutants the harness runs in the fixture: each
	// must have one that the schema runs.
	mutators []mutator.Type
	// mutants is how many mutants the schema runs in a function, by "Function
	// TYPE", for the functions whose sites are easy to lose.
	mutants map[string]int
	// refused is how many mutants of a function, by "Function TYPE", have a site
	// with no form: they run on the per-mutant runner. Any other refusal fails
	// the harness.
	refused map[string]int
	// prints are lines the original must print, those that show the fixture
	// still exercises what it is there for.
	prints []string
	// noFuzz are the functions not to call with random values, and why.
	noFuzz map[string]string
}

// fixtures are the modules the harness runs. A new mutator's goes here.
var fixtures = []fixture{
	{
		name: "forms",
		mutators: []mutator.Type{
			mutator.ArithmeticBase, mutator.ConditionalsBoundary, mutator.ConditionalsNegation,
			mutator.IncrementDecrement, mutator.InvertNegatives, mutator.InvertBitwise, mutator.InvertLogical,
		},
		// recover still catching, and the side-effecting key evaluated once.
		prints: []string{"Recovered: true", "IncMap: [map[k:1] 1]", "Closures: [0 1 2]", "Order: [false 6]"},
	},
	{
		name: "stmt",
		// ARITHMETIC_BASE is for the sites nested in others.
		mutators: []mutator.Type{
			mutator.InvertAssignments, mutator.InvertBitwiseAssignments, mutator.RemoveSelfAssignments, mutator.ArithmeticBase,
		},
		// The helper form of a shift whose count is a constant, with its
		// x = count mutant.
		mutants: map[string]int{"SimpleShiftConst REMOVE_SELF_ASSIGNMENTS": 9},
		// Each side effect once, the label taken, the closures per iteration.
		prints: []string{
			"AddAssignSideEffectLHS: [[1 4 3] 1]", "AddAssignSideEffectRHS: [6 1]",
			"MapAssignNamedMap: [map[a:9 b:9] 2]", "LabelledAssign: [4 13]", "ForPostAddAssign: [0 3 6 9]",
			"SimpleShiftConst: [[48 6 96 6] map[0:48 1:1 2:24] 128 33]",
		},
	},
	{
		name:     "loopctrl",
		mutators: []mutator.Type{mutator.InvertLoopControl},
		mutants: map[string]int{
			"BreakInSwitchInLoop INVERT_LOOP_CONTROL": 1, "BreakInSelectInLoop INVERT_LOOP_CONTROL": 1,
			"LabelledBreak INVERT_LOOP_CONTROL": 1, "LabelledContinueOuter INVERT_LOOP_CONTROL": 1,
			"RangeOverFuncBreak INVERT_LOOP_CONTROL": 1, "RangeOverFuncContinue INVERT_LOOP_CONTROL": 1,
			// A continue there would not compile.
			"BreakOutsideLoop INVERT_LOOP_CONTROL": 0, "LabelledSwitchBreak INVERT_LOOP_CONTROL": 0,
		},
		prints: []string{
			"BreakInFor: [0 1 2]", "ContinueInFor: [0 2 4]", "BreakInSwitchInLoop: [0 0 10 2 20 3 30]",
			"BreakInSelectInLoop: [0 0 10 2 20]", "LabelledBreak: [0]", "LabelledContinueOuter: [0 10 20]",
			"RangeOverFuncBreak: [0 1 2]", "RangeOverFuncContinue: [1 3]",
		},
	},
	{
		// Sites in constants. Those whose value the compiler needs outside any
		// function are refused.
		name: "constant",
		mutators: []mutator.Type{
			mutator.ArithmeticBase, mutator.ConditionalsBoundary, mutator.ConditionalsNegation,
			mutator.InvertNegatives, mutator.InvertBitwise, mutator.InvertLogical,
		},
		refused: map[string]int{"doubled ARITHMETIC_BASE": 1, "table ARITHMETIC_BASE": 1},
		prints: []string{
			"Group: []interface {}{19}", "Rune: []interface {}{98, 3, 0x61}", "TypeOnly: []interface {}{3, 0x6}",
			"PanicsShort: panic: runtime error: index out of range [2] with length 1",
		},
	},
	{
		// Sites in constants the compiler needs: under each mutant a function
		// must behave, down to its line numbers and its caller, as the plain
		// mutant's does. Only sites outside any function body are refused.
		name: "compiletime",
		mutators: []mutator.Type{
			mutator.ArithmeticBase, mutator.ConditionalsBoundary, mutator.ConditionalsNegation,
			mutator.InvertNegatives, mutator.InvertBitwise, mutator.InvertLogical,
		},
		refused: map[string]int{"outside ARITHMETIC_BASE": 1, "grid ARITHMETIC_BASE": 1, "Param ARITHMETIC_BASE": 1},
		prints: []string{
			"Init: 5", "Recovered: boom4", "Lines: [-9 144 TestPrint 147]", "LineAfter: 153", "NoResult: [2 2]",
			"Reuse: [100 deferred 5]",
		},
		noFuzz: map[string]string{"Labels": "makes a slice of n rows"},
	},
	{
		// Sites that take an untyped operand's type from their context: the
		// schema must not compute in int.
		name:     "untyped",
		mutators: []mutator.Type{mutator.ArithmeticBase, mutator.InvertNegatives},
		prints:   []string{"Mask: [7 18446744073709551615]", "Third: [1 0]", "Neg: -32", "Typed: 13", "Len: 5"},
	},
	{
		// Operands that print their name, in the forms of every mutator.
		name:     "operands",
		mutators: mutator.Types,
		// Those a helper would evaluate before a call or a panic that comes first
		// in the plain source.
		refused: map[string]int{
			"Quotients ARITHMETIC_BASE": 2, "Shifts INVERT_BITWISE": 1, "Mixed ARITHMETIC_BASE": 2,
			"Reads ARITHMETIC_BASE": 4, "Reads CONDITIONALS_BOUNDARY": 1, "Reads CONDITIONALS_NEGATION": 1,
			"Swap ARITHMETIC_BASE": 1, "Swap INVERT_BITWISE": 1, "Select ARITHMETIC_BASE": 1,
			"Panics ARITHMETIC_BASE": 4, "Panics INVERT_BITWISE": 1, "Store ARITHMETIC_BASE": 3,
			"Compare CONDITIONALS_NEGATION": 1,
		},
		prints: []string{"GuardNil: false", "Sum: a b c 7"},
	},
}

// perMutantOnly holds the mutators with no schemata form, whose mutants always
// run on the per-mutant runner, each with the reason it has none.
var perMutantOnly = map[mutator.Type]string{}

// TestEveryMutatorHasAFixture requires of each mutator type a fixture for the
// harness, which then holds its schemata form to its plain mutant, or an entry
// in perMutantOnly with its reason.
func TestEveryMutatorHasAFixture(t *testing.T) {
	t.Parallel()
	for _, p := range mutatorsUnchecked(mutator.Types, fixtures, perMutantOnly) {
		t.Error(p)
	}
	for _, fx := range fixtures {
		found := map[mutator.Type]bool{}
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join("testdata", fx.name, fx.name+"_go"), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range discover(f) {
			for _, m := range s.Muts {
				found[m.Type] = true
			}
		}
		for _, mt := range fx.mutators {
			if !found[mt] {
				t.Errorf("fixture %s states %s and has no site of it", fx.name, mt)
			}
		}
	}
}

// mutatorsUnchecked says what is wrong with each of types that is not either
// in a fixture or in perMutant with a reason.
func mutatorsUnchecked(types []mutator.Type, fxs []fixture, perMutant map[mutator.Type]string) []string {
	var problems []string
	for _, mt := range types {
		covered := slices.ContainsFunc(fxs, func(fx fixture) bool { return slices.Contains(fx.mutators, mt) })
		reason, listed := perMutant[mt]
		switch {
		case !covered && !listed:
			problems = append(problems, mt.String()+" has no fixture, and no reason in perMutantOnly to have none")
		case covered && listed:
			problems = append(problems, mt.String()+" has a fixture, so it cannot be in perMutantOnly")
		case listed && reason == "":
			problems = append(problems, mt.String()+" is in perMutantOnly without a reason")
		}
	}

	return problems
}

// TestAnUncheckedMutatorIsReported shows the completeness check failing for each
// way a mutator can escape it.
func TestAnUncheckedMutatorIsReported(t *testing.T) {
	t.Parallel()
	mt := mutator.InvertLogical
	with := []fixture{{name: "x", mutators: []mutator.Type{mt}}}
	for name, tc := range map[string]struct {
		fixtures  []fixture
		perMutant map[mutator.Type]string
		want      int
	}{
		"fixture":          {fixtures: with},
		"reason":           {perMutant: map[mutator.Type]string{mt: "a reason"}},
		"neither":          {want: 1},
		"both":             {fixtures: with, perMutant: map[mutator.Type]string{mt: "a reason"}, want: 1},
		"no reason":        {perMutant: map[mutator.Type]string{mt: ""}, want: 1},
		"another's reason": {perMutant: map[mutator.Type]string{mutator.InvertBitwise: "a reason"}, want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if got := mutatorsUnchecked([]mutator.Type{mt}, tc.fixtures, tc.perMutant); len(got) != tc.want {
				t.Errorf("got %q, want %d problems", got, tc.want)
			}
		})
	}
}
