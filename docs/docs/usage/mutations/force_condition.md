---
title: Force condition
---

# Force condition <small>[:material-layers-triple: schemata](../commands/unleash/schemata.md#which-mutants-run-against-the-build)</small> <small>[:material-numeric-1-box-multiple: per-mutant](../commands/unleash/schemata.md#which-mutants-run-against-the-build)</small>

_Force condition_ replaces the condition of an `if` with `true`, and in a
second mutant with `false`, and the condition of a `for` loop with `false`.
The branch is then always or never taken, and the loop never runs. A survivor
usually means that no test checks what the branch or the loop does.

## Mutation table

|           Original            |            Mutated            |
|:-----------------------------:|:-----------------------------:|
|        `if cond { … }`        |        `if true { … }`        |
|        `if cond { … }`        |       `if false { … }`        |
|       `for cond { … }`        |       `for false { … }`       |
| `for init; cond; post { … }`  | `for init; false; post { … }` |

A loop's condition is not made `true`, which could keep the loop from ever
ending. A condition that is already `true` or `false` gets only the other
constant.

## Examples

=== "Original"

    ```go
    if n := len(name); n > limit {
        log.Printf("cut %d bytes", n-limit)
    }
    ```

=== "Mutated"

    ```go
    if n := len(name); true {
        log.Printf("cut %d bytes", n-limit)
    }
    ```

An init statement stays, and still runs.

## Skipped conditions

A loop without a condition, `for { … }`, is not mutated, nor is a `range`
loop.

A constant can leave a variable or an import unused, as it would `n` in the
example if the body didn't read it, and the compiler rejects that. Gremlins
type-checks the package with the edit, as for the
[other mutants](index.md#mutants-gremlins-does-not-generate), and does not
generate those.
