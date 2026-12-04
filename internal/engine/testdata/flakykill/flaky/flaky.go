// Package flaky has one mutant a test kills every time, and one that only a
// test failing at random seems to kill.
package flaky

// Add is pinned by TestAdd: its mutant is KILLED on every run.
func Add(a, b int) int { return a + b }

// Mul is run by TestFlaky, which cannot tell its mutant from the original
// and fails the first time it runs under a mutant: its honest verdict is
// LIVED, and a single run books it KILLED.
func Mul(a, b int) int { return a * b }
