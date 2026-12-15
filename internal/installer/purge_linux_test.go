package installer

import (
	"errors"
	"testing"
)

func TestRefuseMountRoot(t *testing.T) {
	// /proc is a distinct mount in our isolated Linux test container.
	// Inventory only: this must reject the root before opening any child.
	if _, err := purgeInventory("/proc"); !errors.Is(err, errBoundary) {
		t.Fatalf("accepted mount: %v", err)
	}
}
