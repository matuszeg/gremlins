package flaky

import (
	"os"
	"testing"
)

func TestAdd(t *testing.T) {
	if Add(2, 3) != 5 {
		t.Fatal("Add(2, 3) != 5")
	}
}

// TestFlaky fails once, the first time it runs with a mutant switched on and
// FLAKY_MARKER naming a file that does not exist yet, and passes after.
func TestFlaky(t *testing.T) {
	_ = Mul(1, 1)
	marker := os.Getenv("FLAKY_MARKER")
	if marker == "" || os.Getenv("GREMLINS_MUTANT") == "" {
		return
	}
	if _, err := os.Stat(marker); err == nil {
		return
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Fatal("failing at random")
}
