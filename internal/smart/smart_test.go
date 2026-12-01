package smart

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func parseFixture(t *testing.T, name string) Report {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	report, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return report
}

func value(v int64) *int64 { return &v }

func TestParseCapturedOutputs(t *testing.T) {
	healthy := parseFixture(t, "healthy.json")
	if !healthy.Available() || healthy.Passed == nil || !*healthy.Passed || *healthy.PowerOnHours != 12345 || *healthy.TemperatureC != 34 ||
		*healthy.Reallocated != 0 || *healthy.Pending != 0 || *healthy.OfflineUncorrectable != 0 || *healthy.UDMACRCErrors != 0 ||
		healthy.Device != "/dev/sdb" || healthy.Serial != "3GHXXXXX" {
		t.Fatalf("healthy: %+v", healthy)
	}
	if warnings := Warnings(healthy, nil); len(warnings) != 0 {
		t.Fatalf("healthy warnings: %q", warnings)
	}

	failing := parseFixture(t, "failing.json")
	got := strings.Join(Warnings(failing, &Report{UDMACRCErrors: value(3)}), "|")
	want := "SMART overall self-assessment FAILED|2048 reallocated sectors|16 pending sectors|16 offline uncorrectable sectors|UDMA CRC errors rose from 3 to 7 (check the cable or USB bridge)"
	if got != want {
		t.Fatalf("failing warnings:\n%s\nwant\n%s", got, want)
	}

	bridge := parseFixture(t, "usb-nosmart.json")
	if bridge.Available() || bridge.Passed != nil || bridge.PowerOnHours != nil || len(Warnings(bridge, &Report{UDMACRCErrors: value(1)})) != 0 {
		t.Fatalf("bridge without SMART: %+v", bridge)
	}

	if _, err := Parse([]byte("smartctl: not JSON")); err == nil {
		t.Fatal("non-JSON output parsed")
	}
}

func TestWarningsCRCNeedsBothCounts(t *testing.T) {
	cur := Report{UDMACRCErrors: value(5)}
	for _, previous := range []*Report{nil, {}, {UDMACRCErrors: value(5)}, {UDMACRCErrors: value(9)}} {
		if warnings := Warnings(cur, previous); len(warnings) != 0 {
			t.Fatalf("previous %+v: %q", previous, warnings)
		}
	}
	if warnings := Warnings(Report{}, &Report{UDMACRCErrors: value(1)}); len(warnings) != 0 {
		t.Fatalf("no current count: %q", warnings)
	}
}
