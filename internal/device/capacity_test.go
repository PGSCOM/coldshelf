package device

import (
	"errors"
	"testing"
)

func TestCapacityReadsTheVolumeOfAPath(t *testing.T) {
	space, err := Capacity(t.TempDir())
	if errors.Is(err, errors.ErrUnsupported) {
		t.Skip("volume size is not supported on this platform")
	}
	if err != nil {
		t.Fatal(err)
	}
	if space.Total == 0 || space.Free > space.Total {
		t.Fatalf("Capacity = %+v, want 0 < free <= total", space)
	}
	if _, err := Capacity(t.TempDir() + "/missing"); err == nil {
		t.Fatal("Capacity of a missing path succeeded")
	}
}
