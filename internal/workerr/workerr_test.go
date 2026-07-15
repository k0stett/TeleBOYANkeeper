package workerr

import (
	"errors"
	"fmt"
	"testing"
)

func TestPermanentSurvivesWrapping(t *testing.T) {
	base := errors.New("bad image")
	err := fmt.Errorf("consume: %w", Permanent(base))
	if !IsPermanent(err) {
		t.Fatal("wrapped permanent error was not recognized")
	}
	if !errors.Is(err, base) {
		t.Fatal("original cause is not discoverable")
	}
	if IsPermanent(errors.New("network")) {
		t.Fatal("ordinary error was classified as permanent")
	}
}
