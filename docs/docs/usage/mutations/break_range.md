---
title: Break range
---

# Break range

_Break range_ ends the body of a `range` loop with a `break`, so the loop
handles only its first element. A test that feeds the loop one element, or
elements that all give the same result, passes either way: a survivor names a
loop that no test runs over more than one element that matters.

## Examples

=== "Original"

    ```go
    for _, x := range xs {
        total += x
    }
    ```

=== "Mutated"

    ```go
    for _, x := range xs {
        total += x
    ;break;}
    ```

The `break` is written before the closing brace, so every line keeps its
number. The mutant is reported at the body's first statement: it is covered
only when the body ran.

## Skipped loops

A body that is empty, or whose last statement already leaves the iteration
(`return`, `break`, `continue`, `goto` or a call of `panic`), is not mutated.
A `continue` earlier in the body still skips the added `break` on that pass.
