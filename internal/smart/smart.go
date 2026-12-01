// Package smart reads a disk's SMART data with smartctl (smartmontools) and
// turns it into a few health indicators. SMART is an indicator, never a
// guarantee: a disk can fail with clean SMART data, and USB bridges often hide
// it entirely.
package smart

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"
)

// Report holds the fields ColdShelf tracks. nil means "not reported"; a disk
// behind a USB bridge without SMART passthrough reports none of them.
type Report struct {
	Passed               *bool  `json:"passed"`
	PowerOnHours         *int64 `json:"power_on_hours"`
	Reallocated          *int64 `json:"reallocated"`
	Pending              *int64 `json:"pending"`
	OfflineUncorrectable *int64 `json:"offline_uncorrectable"`
	UDMACRCErrors        *int64 `json:"udma_crc_errors"`
	TemperatureC         *int64 `json:"temperature_c"`
	Device               string `json:"device,omitempty"`
	Protocol             string `json:"protocol,omitempty"`
	Model                string `json:"model,omitempty"`
	Serial               string `json:"serial,omitempty"`
	// WWN is the disk's world wide name as Linux names it in
	// /dev/disk/by-id/wwn-0x..., or "" when smartctl reports none.
	WWN string `json:"wwn,omitempty"`
	// ExitStatus is smartctl's exit status bitmask, from its JSON output.
	ExitStatus int `json:"exit_status"`
	// FailingNow and FailedPast name ATA attributes at or below their
	// threshold now, or at some time in the past.
	FailingNow []string `json:"failing_now,omitempty"`
	FailedPast []string `json:"failed_past,omitempty"`
	// NVMe health log and SCSI grown defect list.
	NVMeCriticalWarning *int64 `json:"nvme_critical_warning,omitempty"`
	NVMeMediaErrors     *int64 `json:"nvme_media_errors,omitempty"`
	NVMePercentageUsed  *int64 `json:"nvme_percentage_used,omitempty"`
	NVMeAvailableSpare  *int64 `json:"nvme_available_spare,omitempty"`
	NVMeSpareThreshold  *int64 `json:"nvme_available_spare_threshold,omitempty"`
	SCSIGrownDefects    *int64 `json:"scsi_grown_defects,omitempty"`
}

// Available reports whether smartctl returned any health data. A report
// without it is "not available", never "no warnings".
func (r Report) Available() bool {
	return r.Passed != nil || r.Reallocated != nil || r.Pending != nil || r.OfflineUncorrectable != nil ||
		r.UDMACRCErrors != nil || r.NVMeCriticalWarning != nil || r.NVMeMediaErrors != nil || r.SCSIGrownDefects != nil
}

type output struct {
	Smartctl struct {
		ExitStatus int `json:"exit_status"`
		Messages   []struct {
			String string `json:"string"`
		} `json:"messages"`
	} `json:"smartctl"`
	Device struct {
		Name     string `json:"name"`
		Protocol string `json:"protocol"`
	} `json:"device"`
	ModelName    string `json:"model_name"`
	SerialNumber string `json:"serial_number"`
	WWN          *struct {
		NAA uint64 `json:"naa"`
		OUI uint64 `json:"oui"`
		ID  uint64 `json:"id"`
	} `json:"wwn"`
	LogicalUnitID string `json:"logical_unit_id"`
	SmartStatus   *struct {
		Passed *bool `json:"passed"`
	} `json:"smart_status"`
	PowerOnTime struct {
		Hours *int64 `json:"hours"`
	} `json:"power_on_time"`
	Temperature struct {
		Current *int64 `json:"current"`
	} `json:"temperature"`
	ATAAttributes struct {
		Table []struct {
			ID         int    `json:"id"`
			Name       string `json:"name"`
			WhenFailed string `json:"when_failed"`
			Raw        struct {
				Value int64 `json:"value"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
	NVMe *struct {
		CriticalWarning         *int64 `json:"critical_warning"`
		AvailableSpare          *int64 `json:"available_spare"`
		AvailableSpareThreshold *int64 `json:"available_spare_threshold"`
		PercentageUsed          *int64 `json:"percentage_used"`
		MediaErrors             *int64 `json:"media_errors"`
	} `json:"nvme_smart_health_information_log"`
	SCSIGrownDefects *int64 `json:"scsi_grown_defect_list"`
}

// Parse reads smartctl --json output. It refuses output whose exit status
// has bit 0 or 1 set (bad command line, device not opened): nothing was read.
func Parse(raw []byte) (Report, error) {
	var out output
	if err := json.Unmarshal(raw, &out); err != nil {
		return Report{}, fmt.Errorf("parse smartctl JSON output: %w", err)
	}
	if out.Smartctl.ExitStatus&0b11 != 0 {
		return Report{}, fmt.Errorf("smartctl could not read the device (exit status %d): %s", out.Smartctl.ExitStatus, messages(out))
	}
	report := Report{
		PowerOnHours: out.PowerOnTime.Hours, TemperatureC: out.Temperature.Current, ExitStatus: out.Smartctl.ExitStatus,
		Device: out.Device.Name, Protocol: out.Device.Protocol, Model: out.ModelName, Serial: strings.TrimSpace(out.SerialNumber),
		SCSIGrownDefects: out.SCSIGrownDefects,
	}
	if out.WWN != nil {
		report.WWN = fmt.Sprintf("0x%x%06x%09x", out.WWN.NAA, out.WWN.OUI, out.WWN.ID)
	} else if out.LogicalUnitID != "" {
		report.WWN = strings.ToLower(out.LogicalUnitID)
	}
	if out.SmartStatus != nil {
		report.Passed = out.SmartStatus.Passed
	}
	for _, attribute := range out.ATAAttributes.Table {
		value := attribute.Raw.Value
		switch attribute.ID {
		case 5:
			report.Reallocated = &value
		case 197:
			report.Pending = &value
		case 198:
			report.OfflineUncorrectable = &value
		case 199:
			report.UDMACRCErrors = &value
		}
		name := fmt.Sprintf("%d %s", attribute.ID, attribute.Name)
		switch attribute.WhenFailed {
		case "now":
			report.FailingNow = append(report.FailingNow, name)
		case "past":
			report.FailedPast = append(report.FailedPast, name)
		}
	}
	if nvme := out.NVMe; nvme != nil {
		report.NVMeCriticalWarning, report.NVMeMediaErrors, report.NVMePercentageUsed = nvme.CriticalWarning, nvme.MediaErrors, nvme.PercentageUsed
		report.NVMeAvailableSpare, report.NVMeSpareThreshold = nvme.AvailableSpare, nvme.AvailableSpareThreshold
	}
	return report, nil
}

// Warnings lists what deserves attention in cur. previous is the drive's
// prior report with a CRC counter, or nil; a rising CRC count usually points
// at the cable or the USB bridge rather than the platters. A report without
// health data has no warnings: it is "not available" (see Available).
func Warnings(cur Report, previous *Report) []string {
	if !cur.Available() {
		return nil
	}
	var out []string
	bit := func(n int) bool { return cur.ExitStatus&(1<<n) != 0 }
	if (cur.Passed != nil && !*cur.Passed) || bit(3) {
		out = append(out, "SMART overall self-assessment FAILED")
	}
	switch {
	case len(cur.FailingNow) > 0:
		out = append(out, "attributes at or below threshold now: "+strings.Join(cur.FailingNow, ", "))
	case bit(4):
		out = append(out, "prefail attributes at or below threshold now")
	}
	switch {
	case len(cur.FailedPast) > 0:
		out = append(out, "attributes were at or below threshold in the past: "+strings.Join(cur.FailedPast, ", "))
	case bit(5):
		out = append(out, "attributes were at or below threshold in the past")
	}
	if bit(6) {
		out = append(out, "the device error log has error records")
	}
	if bit(7) {
		out = append(out, "the device self-test log has errors")
	}
	if bit(2) {
		out = append(out, "some SMART commands failed, so this report may be incomplete")
	}
	counter := func(value *int64, what string) {
		if value != nil && *value > 0 {
			out = append(out, fmt.Sprintf("%d %s", *value, what))
		}
	}
	counter(cur.Reallocated, "reallocated sectors")
	counter(cur.Pending, "pending sectors")
	counter(cur.OfflineUncorrectable, "offline uncorrectable sectors")
	counter(cur.NVMeMediaErrors, "NVMe media errors")
	counter(cur.SCSIGrownDefects, "grown defects")
	if cur.NVMeCriticalWarning != nil && *cur.NVMeCriticalWarning != 0 {
		out = append(out, fmt.Sprintf("NVMe critical warning 0x%02x", *cur.NVMeCriticalWarning))
	}
	if cur.NVMePercentageUsed != nil && *cur.NVMePercentageUsed >= 100 {
		out = append(out, fmt.Sprintf("NVMe rated endurance used up (%d%%)", *cur.NVMePercentageUsed))
	}
	if cur.NVMeAvailableSpare != nil && cur.NVMeSpareThreshold != nil && *cur.NVMeAvailableSpare < *cur.NVMeSpareThreshold {
		out = append(out, fmt.Sprintf("NVMe available spare %d%% below its %d%% threshold", *cur.NVMeAvailableSpare, *cur.NVMeSpareThreshold))
	}
	if previous != nil && previous.UDMACRCErrors != nil && cur.UDMACRCErrors != nil && *cur.UDMACRCErrors > *previous.UDMACRCErrors {
		out = append(out, fmt.Sprintf("UDMA CRC errors rose from %d to %d (check the cable or USB bridge)", *previous.UDMACRCErrors, *cur.UDMACRCErrors))
	}
	return out
}

// ErrNotInstalled reports that smartctl is not on PATH.
var ErrNotInstalled = errors.New("smartctl not found on PATH; install smartmontools to read SMART data")

// ReadOnlyTypes are the smartctl -d values ColdShelf passes: types that only
// send read commands (smartctl 7.5 man page). Excluded on purpose: jmb39x and
// jms56x (pass-through by writing a sector of the disk), intelliprop (switches
// the controller's active port), usbjmicron,x (may disconnect the drive),
// usbcypress,0xN (documented risk of damage) and RAID controller types.
var ReadOnlyTypes = []string{
	"auto", "ata", "scsi", "nvme", "sat", "sat,12", "sat,16", "sat,auto",
	"usbcypress", "usbjmicron", "usbjmicron,0", "usbjmicron,1", "usbjmicron,p", "usbjmicron,p,0", "usbjmicron,p,1",
	"usbprolific", "usbsunplus", "usbasm1352r,0", "usbasm1352r,1", "sntasmedia", "sntjmicron", "sntrealtek",
}

// CheckType refuses a smartctl device type outside ReadOnlyTypes.
func CheckType(deviceType string) error {
	if deviceType == "" || slices.Contains(ReadOnlyTypes, deviceType) {
		return nil
	}
	for _, writer := range []string{"jmb39x", "jms56x", "intelliprop"} {
		if strings.HasPrefix(deviceType, writer) {
			return fmt.Errorf("device type %q is refused: smartctl's %s type can write to the disk", deviceType, writer)
		}
	}
	return fmt.Errorf("device type %q is not one of the read-only types ColdShelf passes to smartctl: %s",
		deviceType, strings.Join(ReadOnlyTypes, ", "))
}

// Read runs "smartctl --json -a [-d TYPE] DEVICE", which only reads
// identity, health, attributes and logs: it never starts a self-test or
// changes a setting. TYPE "" or "auto" lets smartctl choose; "sat" is the
// usual fix for USB enclosures. Only ReadOnlyTypes are accepted.
//
// smartctl's exit status is a bitmask. Bits 0 (bad command line) and 1
// (device open failed, or an unknown USB bridge) mean nothing was read and
// return an error. Bits 2 and up report disk problems or failed commands and
// still come with valid JSON, which is returned (see Warnings).
func Read(ctx context.Context, device, deviceType string) ([]byte, error) {
	if device == "" || strings.HasPrefix(device, "-") {
		return nil, fmt.Errorf("invalid device %q", device)
	}
	if err := CheckType(deviceType); err != nil {
		return nil, err
	}
	args := []string{"--json", "-a"}
	if deviceType != "" && deviceType != "auto" {
		args = append(args, "-d", deviceType)
	}
	args = append(args, device)
	raw, err := exec.CommandContext(ctx, "smartctl", args...).Output()
	if errors.Is(err, exec.ErrNotFound) {
		return nil, ErrNotInstalled
	}
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		return nil, fmt.Errorf("run smartctl: %w", err)
	}
	if err != nil && exit.ExitCode()&0b11 != 0 {
		var out output
		_ = json.Unmarshal(raw, &out)
		return nil, fmt.Errorf("smartctl could not read %s (exit status %d): %s", device, exit.ExitCode(), messages(out))
	}
	return raw, nil
}

func messages(out output) string {
	var lines []string
	for _, message := range out.Smartctl.Messages {
		lines = append(lines, strings.TrimSpace(message.String))
	}
	if len(lines) == 0 {
		return "no details in its output"
	}
	return strings.Join(lines, "; ")
}
