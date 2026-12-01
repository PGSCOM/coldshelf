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
		healthy.Device != "/dev/sdb" || healthy.Serial != "3GHXXXXX" || healthy.Protocol != "ATA" || healthy.ExitStatus != 0 {
		t.Fatalf("healthy: %+v", healthy)
	}
	// naa 5, oui 3274, id 41234567890, as Linux names it in /dev/disk/by-id/wwn-*.
	if healthy.WWN != "0x5000cca999c592d2" {
		t.Fatalf("healthy WWN = %q", healthy.WWN)
	}
	if warnings := Warnings(healthy, nil); len(warnings) != 0 {
		t.Fatalf("healthy warnings: %q", warnings)
	}

	failing := parseFixture(t, "failing.json")
	got := strings.Join(Warnings(failing, &Report{UDMACRCErrors: value(3)}), "|")
	want := "SMART overall self-assessment FAILED|attributes at or below threshold now: 5 Reallocated_Sector_Ct|" +
		"the device error log has error records|the device self-test log has errors|2048 reallocated sectors|16 pending sectors|" +
		"16 offline uncorrectable sectors|UDMA CRC errors rose from 3 to 7 (check the cable or USB bridge)"
	if got != want {
		t.Fatalf("failing warnings:\n%s\nwant\n%s", got, want)
	}

	// A bridge without SMART: no health data is "not available", never "no warnings".
	bridge := parseFixture(t, "scsi-nosmart.json")
	if bridge.Available() || bridge.Passed != nil || bridge.PowerOnHours != nil || len(Warnings(bridge, &Report{UDMACRCErrors: value(1)})) != 0 {
		t.Fatalf("bridge without SMART: %+v", bridge)
	}

	if _, err := Parse([]byte("smartctl: not JSON")); err == nil {
		t.Fatal("non-JSON output parsed")
	}
}

// smartctl's own verdicts count even when the sector counters are clean.
func TestWarningsFromExitBitsAndAttributes(t *testing.T) {
	for name, want := range map[string]string{
		"selftest-fail.json":    "the device error log has error records|the device self-test log has errors",
		"read-data-failed.json": "some SMART commands failed, so this report may be incomplete",
		"prefail-now.json":      "attributes at or below threshold now: 1 Raw_Read_Error_Rate",
		"nvme-worn.json": "12 NVMe media errors|NVMe critical warning 0x04|NVMe rated endurance used up (104%)|" +
			"NVMe available spare 3% below its 10% threshold",
	} {
		report := parseFixture(t, name)
		if got := strings.Join(Warnings(report, nil), "|"); !report.Available() || got != want {
			t.Fatalf("%s: warnings %q, want %q", name, got, want)
		}
	}
	passed := true
	past := Report{Passed: &passed, ExitStatus: 32, FailedPast: []string{"194 Temperature_Celsius"}}
	if got := strings.Join(Warnings(past, nil), "|"); got != "attributes were at or below threshold in the past: 194 Temperature_Celsius" {
		t.Fatalf("past: %q", got)
	}
	if got := strings.Join(Warnings(Report{Passed: &passed, ExitStatus: 8 | 16}, nil), "|"); got != "SMART overall self-assessment FAILED|prefail attributes at or below threshold now" {
		t.Fatalf("bits 3 and 4 alone: %q", got)
	}
}

func TestParseRefusesOutputThatReadNothing(t *testing.T) {
	for _, name := range []string{"usb-nosmart.json", "unknown-bridge.json"} {
		raw, err := os.ReadFile(filepath.Join("testdata", name))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(raw); err == nil || !strings.Contains(err.Error(), "could not read the device") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

func TestCheckTypeAllowsOnlyReadOnlyTypes(t *testing.T) {
	for _, ok := range []string{"", "auto", "sat", "sat,12", "nvme", "sntjmicron", "usbjmicron,p,1"} {
		if err := CheckType(ok); err != nil {
			t.Fatalf("%q refused: %v", ok, err)
		}
	}
	for _, writer := range []string{"jmb39x,0", "jmb39x-q,1,s34,force", "jms56x,1,s34,force", "intelliprop,1+sat"} {
		if err := CheckType(writer); err == nil || !strings.Contains(err.Error(), "can write to the disk") {
			t.Fatalf("%q: %v", writer, err)
		}
	}
	for _, other := range []string{"usbjmicron,x", "usbcypress,0x24", "megaraid,0", "test", "SAT", "-T permissive"} {
		if err := CheckType(other); err == nil {
			t.Fatalf("%q accepted", other)
		}
	}
}

func TestWarningsCRCNeedsBothCounts(t *testing.T) {
	passed := true
	cur := Report{Passed: &passed, UDMACRCErrors: value(5)}
	for _, previous := range []*Report{nil, {}, {UDMACRCErrors: value(5)}, {UDMACRCErrors: value(9)}} {
		if warnings := Warnings(cur, previous); len(warnings) != 0 {
			t.Fatalf("previous %+v: %q", previous, warnings)
		}
	}
}
