---
title: Break range
---

# Break range <small>[:material-layers-triple: schemata](../commands/unleash/schemata.md#which-mutants-run-against-the-build)</small> <small>[:material-numeric-1-box-multiple: per-mutant](../commands/unleash/schemata.md#which-mutants-run-against-the-build)</small>

_Break range_ makes a `range` loop stop after its first element, whichever
path the first element takes: a `break` ends the body, and each `continue`
that would start the next element becomes a `break`. A test that feeds the
loop one element, or elements that all give the same result, passes either
way: a survivor names a loop that no test runs over more than one element
that matters.

## Examples

=== "Original"

    ```go
    for _, x := range xs {
        if x < 0 {
            continue
        }
        total += x
    }
    ```

=== "Mutated"

    ```go
    for _, x := range xs {
        if x < 0 {
            break
        }
        total += x
    ;break;}
    ```

The `break` is written before the closing brace, so every line keeps its
number. The mutant is reported at the body's first statement, since it is
covered only when the body ran. A
[directive](../nomutant-directive.md) that suppresses it goes on that line.

A `continue` inside a `switch` or `select` would only leave that statement
as a plain `break`, so it becomes a `break` naming the loop's label. A loop
without a label gets one, written before `for` on the same line:

```go
gremlinsRange: for _, x := range xs {
    switch x {
    case 0:
        break gremlinsRange
    }
    total += x
;break;}
```

A `continue` of a nested loop, or inside a function literal, is left alone;
one that names this loop's label from a nested loop becomes `break` with the
label.

## Loops over a map

Go visits a map in random order, so the element such a loop stops after
changes from run to run. A test that needs one certain entry may kill the
mutant in one run and not in the next. A test that needs every entry of a map
with several kills it always.

## Skipped loops

A body that is empty is not mutated, nor is one whose last statement already
leaves the iteration (`return`, `break`, `goto` or a call of `panic`) and
that has no `continue` of the loop.
