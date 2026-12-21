## Proposed changes

Part 2 of #533, closes #587: `--schemata` (off by default; `unleash.schemata`, `GREMLINS_UNLEASH_SCHEMATA`) builds every placed mutant into one set of test binaries and runs each mutant through them with `GREMLINS_MUTANT` set to its ID. The default runner and the PR self-run are unchanged.

- **One build per run.** Each package under test is rewritten with #384's rewriter, type-checked, and its test binary built once with `-overlay`, so the module's files are never written. The build, the null run and the mutant runs all happen in the module's own package directories.
- **A bound of its own.** `--schemata-build-timeout` bounds the whole-run build, separately from the per-mutant `--compile-allowance`. `0s` (the default) gives it the allowance for each package built, at least 10 minutes.
- **Safety net.** Every mutant the build can't run falls back to the default runner, once, and the log says why: a site the rewriter refuses, a package whose rewrite doesn't type-check or build, and a package whose binary has a failing test, panics, crashes, is too slow or uses too much memory on the null run (one run with no mutant switched on, within a mutant's first-run bound).
- **Statuses from the tests**, as with the default runner: a failing run KILLS, a passing one LIVES. The per-mutant timeout is #575's selected-tests timeout, a TIMED OUT retry runs against the build too, and `killed_by` names the failing tests. Reach recording is left for #588.
- **Summary.** The run ends with `Schemata: N mutant(s) ran against the schema build, M fell back to one build each`. Integration mode and `--dry-run` build nothing and say so.
- **Parity.** `TestSchemataMatchesTheDefaultRunner` runs a fixture with a site for every mutator in `mutator.Types`, a NOT COVERED and a RUN TIMED OUT mutant, and a package whose null run is red, through both runners with `--test-selection`, and wants the same status at every position. The schemata package's behaviour tests compare each schema mutant's output with the plain mutant's.
- **Comparison job.** `compare-runners` in `gremlins.yml` runs on pushes to main only. It runs the self-check with and without `--schemata`, prints both run times and the fallback count, and fails if any mutant's status or the exit code differs, or if a run left no report or no mutants (`.github/scripts/compare-runners.sh`).
- **Docs.** The new page `docs/docs/usage/commands/unleash/schemata.md` explains the rewrite and why it means one build per run, the sites that fall back and their cost, and how results compare with the default runner, citing Untch, Offutt and Harrold (ISSTA 1993). `--schemata` and `--schemata-build-timeout` are in the unleash docs, `--help` and the configuration schema. The JSON report gains nothing, so the agent plugin needs no change.

**Measured on gremlins itself** (1,815 mutants, a 4-core machine, each run with an empty Go build cache and test map of its own, `--schemata` first): the default runner took 25m38s and `--schemata` 14m06s. 1,776 mutants ran against the build and 31 fell back, among them 25 operators in a constant expression and 5 floating-point `*`. Every mutant got the same status from both runners, and both exited 0. A diff-scoped `--schemata --tags ""` run over `internal/schemata`, `internal/engine` and `cmd/gremlins` kills all 251 new mutants; `waitDelay` in `build.go` keeps a `//nomutant` saying why no test can see it (the process-group kill closes the output first).

**Self-run timeout.** The new packages add about 450 mutants, many of them in `internal/schemata`, whose tests are slow to build, so the PR self-run (still the default runner) takes about 25 minutes. It hit the 30-minute limit on my fork's CI, so `gremlins.yml` now allows 45; that still stops a hung run.

The process-group code moved from `internal/engine` to `internal/procgroup`, so the schemata build and the engine share it. The new package-level constants carry no `//nomutant`, since #493 tests them, except `waitDelay`, for the reason above.

## Types of changes

- [ ] Bugfix (non-breaking change which fixes an issue)
- [x] New feature (non-breaking change which adds functionality)
- [ ] Breaking change (fix or feature that would cause existing functionality to not work as expected)
- [x] Documentation Update (if none of the other choices apply)

## Checklist

- [x] I have read the [CONTRIBUTING](https://github.com/go-gremlins/gremlins/docs/CONTRIBUTING.md) doc
- [x] Lint and unit tests pass locally with my changes (`make all`)
- [x] I have added tests that prove my fix is effective or that my feature works
- [x] I have added necessary documentation (if appropriate)
- [x] Any dependent changes have been merged and published in downstream modules
