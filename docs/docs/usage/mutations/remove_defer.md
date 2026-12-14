---
title: Remove defer
---

# Remove defer

_Remove defer_ drops the `defer` keyword, so the call runs where it is written
instead of when the function returns. Unlike removing the call, the call still
happens, only too early: a survivor names a resource that no test checks stays
usable until the function returns, or cleanup that no test sees run after the
work it guards.

## Mutation table

|      Original       |    Mutated    |
|:-------------------:|:-------------:|
| `defer f.Close()`   | `f.Close()`   |

## Examples

=== "Original"

    ```go
    f, err := os.Create(name)
    if err != nil {
        return err
    }
    defer f.Close()
    _, err = f.Write(data)
    ```

=== "Mutated"

    ```go
    f, err := os.Create(name)
    if err != nil {
        return err
    }
    f.Close()
    _, err = f.Write(data)
    ```

A deferred function literal, `defer func() { … }()`, is called at once, so a
`recover()` inside it catches nothing.

A deferred `Unlock()` or `RUnlock()` is left alone. Unlocking at once leaves
the rest of the function unguarded, which only a test racing two callers can
see, so those mutants almost always survive without naming a missing test.
