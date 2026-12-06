package stop

import (
	"os"
	"testing"
	"time"
)

func TestQuick(t *testing.T) {
	t.Parallel()
	if Add(2, 3) != 5 {
		t.Fatal("Add(2, 3) != 5")
	}
}

// TestSlow passes under any mutant, and once it has run to its end under a
// mutant it creates the file STOP_MARKER names.
func TestSlow(t *testing.T) {
	t.Parallel()
	_ = Add(1, 1)
	time.Sleep(3 * time.Second)
	marker := os.Getenv("STOP_MARKER")
	if marker == "" || os.Getenv("GREMLINS_MUTANT") == "" {
		return
	}
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
