---
title: Skip loop
---

# Skip loop

_Skip loop_ replaces the condition of a `for` loop with `false`, so the body
never runs. A test that passes whether the loop runs or not never checks its
work: a survivor names a loop whose effect no test sees.

## Mutation table

|           Original            |            Mutated            |
|:-----------------------------:|:-----------------------------:|
| `for init; cond; post { … }`  | `for init; false; post { … }` |
|       `for cond { … }`        |       `for false { … }`       |

## Examples

=== "Original"

    ```go
    for i := 0; i < len(xs); i++ {
        total += xs[i]
    }
    ```

=== "Mutated"

    ```go
    for i := 0; false; i++ {
        total += xs[i]
    }
    ```

## Skipped loops

A loop without a condition, `for { … }`, and one whose condition is already
`false` are not mutated, nor is a `range` loop: see
[break range](break_range.md). A condition that was the only use of a
variable leaves it unused, which the compiler rejects; Gremlins type-checks
the package with the edit and does not generate those
(see [about mutations](index.md#mutants-gremlins-does-not-generate)).
