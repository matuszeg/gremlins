# Mutant schemata

`--schemata` changes how Gremlins builds the tests it runs against each
mutant. It is the technique of R. H. Untch, A. J. Offutt and M. J. Harrold,
[*Mutation Analysis Using Mutant Schemata*][paper], ISSTA 1993,
pp. 139-148.

[paper]: https://doi.org/10.1145/154183.154265

## One build per run, not one per mutant

Without the flag, each mutant's test run is a `go test` with that one mutant
laid over the source, so the package's tests are compiled again for every
mutant. On a module whose tests take long to build, compiling is most of the
run.

With the flag, Gremlins writes one *schema file* for each mutated file: the
original code with every mutation site replaced by a call to a small helper
that takes the site's mutant IDs. `a < b` becomes, in effect,
`_gLSS(7, 8, a, b)`, which returns `a < b` unless mutant 7 (`a <= b`) or
mutant 8 (`a >= b`) is the one switched on. Each package's tests are built
once with the schema files laid over the source, and each mutant's run starts
that same binary with the `GREMLINS_MUTANT` environment variable set to its
ID. The build that used to happen per mutant now happens once per package per
run.

The helper also records that the switched-on mutant was reached, so a
mutant's tests that pass without reaching it make it `NOT COVERED`, and
tests that fail without reaching it make it `ERRORED`: they failed for some
other reason.

## Sites the rewrite can't place yet

A site can only become a helper call where Go allows a function call:

- an operator in a constant expression, whose value the compiler needs: a
  `const` declaration, an array length such as `len` of an array, `iota`
  arithmetic;
- an operator in a type constraint, such as the `|` in `~int | ~string`;
- an operator whose operands are both untyped without their context, such
  as `1<<n - 1` assigned to a `uint64`: as helper arguments they would be
  `int`;
- a floating-point or complex `*` outside a conversion: the compiler may
  fuse it with a later add into one instruction that rounds once (on arm64,
  ppc64le, s390x and riscv64), which a helper call would round twice;
- an operand whose type the helper's constraint can't name.

The mutants at such sites, and every mutant of a package whose rewritten
files don't build, are tested as without the flag, one `go test` each, and
the log names each one and why. So are the mutants of a package whose
binary fails, or is too slow or uses too much memory, on its first run with
no mutant switched on; a mutant whose selected tests fail with no mutant
switched on reaches no verdict and is `ERRORED`.

## Results compared with the default runner

On gremlins' own tree (1,652 mutants, 4 workers, a warm build cache), the
default runner took 22 minutes and `--schemata` 8 minutes 47 seconds. The
rewrite placed 1,617 mutants; 18 went through the per-mutant path, almost all
`-` or `*` in a constant expression.

The verdicts differed on two mutants, and neither difference came from
schemata. One was killed by a test that collided with a hash-named directory
only some of the time. The other lived under `--schemata` because gremlins'
own test fake accepted an overlay it inherited from the outer run's
environment. Both tests are fixed, and with them every verdict matches.

## Limits

- The flag has no effect in [integration mode](index.md#integration-mode) or
  a dry run.
- The [verdict cache](index.md#cache-dir) serves only the mutants tested
  without schemata.
- A test that starts a copy of its own binary, or a program built from the
  module, with an environment of its own runs that copy without the mutant.
