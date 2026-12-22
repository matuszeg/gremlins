---
title: Unwrap error
---

# Unwrap error <small>[:material-layers-triple: schemata](../commands/unleash/schemata.md#which-mutants-run-against-the-build)</small> <small>[:material-numeric-1-box-multiple: per-mutant](../commands/unleash/schemata.md#which-mutants-run-against-the-build)</small>

_Unwrap error_ turns each `%w` verb in the format of a `fmt.Errorf` call into
`%v`. The message reads the same, but the error is no longer wrapped, so
`errors.Is` and `errors.As` stop finding it. Only a test that checks the error
chain kills the mutant: a survivor names a wrap that no test relies on.

## Mutation table

| Original | Mutated |
|:--------:|:-------:|
|   `%w`   |  `%v`   |

## Examples

=== "Original"

    ```go
    if err != nil {
        return fmt.Errorf("read config: %w", err)
    }
    ```

=== "Mutated"

    ```go
    if err != nil {
        return fmt.Errorf("read config: %v", err)
    }
    ```

## Skipped calls

Only a call of `Errorf` on the package the file imports as `fmt`, under any
name, whose format is a string literal is mutated. A format held in a variable
or a constant is not read, and `%%w` is a literal percent sign followed by a
`w`, not a verb. A raw string that spans lines ending in CRLF is left alone.
