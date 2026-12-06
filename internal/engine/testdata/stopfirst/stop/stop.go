// Package stop has one mutant that a quick parallel test kills while a slow
// one is still running.
package stop

// Add is pinned by TestQuick and run by TestSlow.
func Add(a, b int) int { return a + b }
