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
	"fmt"
	"go/ast"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"

	"github.com/go-gremlins/gremlins/internal/mutator"
)

// statementSites returns the sites of lp that make the mutant i, which edits
// statements. It returns none if the loaded source does not have the mutant
// where the engine found it.
func (p *preparer) statementSites(lp *packages.Package, i int, edits []mutator.Edit) []Site {
	pos := p.muts[i].Position()
	for _, f := range lp.Syntax {
		tf := lp.Fset.File(f.Pos())
		if filepath.Clean(tf.Name()) != p.file(i) {
			continue
		}
		// A line directive moves the position the engine gives, not the offset.
		if at := tf.PositionFor(tf.Pos(pos.Offset), false); at.Line != pos.Line || at.Column != pos.Column {
			return nil
		}
		mu := Mutant{ID: i + 1, Type: p.muts[i].Type()}
		// Pos puts an offset past the end of a file that got shorter at its end,
		// which no statement holds.
		for _, e := range edits {
			mu.Edits = append(mu.Edits, Edit{Text: e.Text, From: tf.Pos(e.From), To: tf.Pos(e.To)})
		}

		return editSites(f, mu)
	}

	return nil
}

// editSites places mu in root: at the smallest statement that holds each edit,
// with that edit, and once at a statement that is the smallest for several edits
// in a row. It returns none if an edit has no statement.
func editSites(root ast.Node, mu Mutant) []Site {
	var sites []Site
	for _, e := range mu.Edits {
		st := smallestStatement(root, []Edit{e})
		if st == nil {
			return nil
		}
		if last := len(sites) - 1; last >= 0 && sites[last].Node == st {
			sites[last].Muts[0].Edits = append(sites[last].Muts[0].Edits, e)

			continue
		}
		site := Site{Node: st, Muts: []Mutant{{ID: mu.ID, Type: mu.Type, Edits: []Edit{e}}}}
		// The operator mutants of a branch statement are at the same site.
		if br, ok := st.(*ast.BranchStmt); ok {
			site.Tok = br.Tok
		}
		sites = append(sites, site)
	}

	return sites
}

// smallestStatement returns the smallest statement in root that holds every one
// of edits, which are in source order, or nil.
func smallestStatement(root ast.Node, edits []Edit) ast.Stmt {
	var smallest ast.Stmt
	ast.Inspect(root, func(n ast.Node) bool {
		if n == nil || !holds(n, edits) {
			return false
		}
		if st, ok := n.(ast.Stmt); ok {
			smallest = st
		}

		return true
	})

	return smallest
}

// holds reports whether n holds every one of edits.
func holds(n ast.Node, edits []Edit) bool {
	return len(edits) > 0 && n.Pos() <= edits[0].From && edits[len(edits)-1].To <= n.End()
}

// returned rewrites a return as a one-line switch on the active mutant, whose
// arms are the mutants, before the original return: it stays the statement
// that ends the function.
func (r *rewriter) returned(s Site, n *ast.ReturnStmt, inner func(ast.Node) string) (string, error) {
	var b strings.Builder
	b.WriteString("switch " + r.prefix + "Active {")
	for i, m := range s.Muts {
		if _, err := ids(Site{Muts: s.Muts[i : i+1]}, mutator.ReturnBool); err != nil {
			return "", err
		}
		if !holds(n, m.Edits) {
			return "", fmt.Errorf("%w: the edits of mutant %d are not in the statement", ErrUnsupported, m.ID)
		}
		fmt.Fprintf(&b, " case %d: %sReached(); %s;", m.ID, r.prefix, edited(n, m.Edits, inner))
	}
	b.WriteString(" }; " + inner(n))

	return b.String(), nil
}

// broken rewrites n, a statement at which a mutant that stops a range loop has an
// edit. At the loop itself that is a label before it, which is there for every
// mutant; at its body, a break before the closing brace, behind the mutant's ID.
func (r *rewriter) broken(s Site, n ast.Stmt, inner func(ast.Node) string) (string, error) {
	id, e, err := breakEdit(s)
	if err != nil {
		return "", err
	}
	if _, ok := n.(*ast.RangeStmt); ok {
		return inner(srcRange{n.Pos(), e.From}) + e.Text + inner(srcRange{e.To, n.End()}), nil
	}

	return inner(srcRange{n.Pos(), e.From}) + "; " + r.when(id, strings.Trim(e.Text, ";}")) + " }" + inner(srcRange{e.To, n.End()}), nil
}

// brokenOr puts the break of a range loop's mutant before the continue n, which
// the site's other mutants, if any, rewrite as branch does.
func (r *rewriter) brokenOr(s Site, n *ast.BranchStmt, inner func(ast.Node) string) (string, error) {
	i := slices.IndexFunc(s.Muts, func(m Mutant) bool { return m.Type == mutator.BreakRange })
	if i < 0 {
		return r.branch(s, n)
	}
	id, e, err := breakEdit(Site{Node: n, Tok: s.Tok, Muts: s.Muts[i : i+1]})
	if err != nil {
		return "", err
	}
	original := inner(n)
	if rest := slices.Delete(slices.Clone(s.Muts), i, i+1); len(rest) > 0 {
		if original, err = r.branch(Site{Node: n, Tok: s.Tok, Muts: rest}, n); err != nil {
			return "", err
		}
	}

	return r.when(id, e.Text) + original, nil
}

// breakEdit returns the ID and the edit of the BREAK_RANGE mutant at s.
func breakEdit(s Site) (int, Edit, error) {
	id, err := ids(s, mutator.BreakRange)
	if err != nil {
		return 0, Edit{}, err
	}
	if edits := s.Muts[0].Edits; len(edits) == 1 && holds(s.Node, edits) {
		return id[0], edits[0], nil
	}

	return 0, Edit{}, fmt.Errorf("%w: mutant %d does not have one edit in the statement", ErrUnsupported, id[0])
}

// when returns a one-line if that does what text says when the mutant id is on.
func (r *rewriter) when(id int, text string) string {
	return fmt.Sprintf("if %[1]sActive == %[2]d { %[1]sReached(); %[3]s }; ", r.prefix, id, text)
}

// edited returns the source of n with edits made.
func edited(n ast.Node, edits []Edit, inner func(ast.Node) string) string {
	var b strings.Builder
	at := n.Pos()
	for _, e := range edits {
		b.WriteString(inner(srcRange{at, e.From}) + e.Text)
		at = e.To
	}
	b.WriteString(inner(srcRange{at, n.End()}))

	return b.String()
}
