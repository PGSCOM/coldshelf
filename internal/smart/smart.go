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
	"regexp"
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
	Model                string `json:"model,omitempty"`
	Serial               string `json:"serial,omitempty"`
}

// Available reports whether smartctl returned any SMART health data.
func (r Report) Available() bool {
	return r.Passed != nil || r.Reallocated != nil || r.Pending != nil || r.OfflineUncorrectable != nil || r.UDMACRCErrors != nil
}

type output struct {
	Smartctl struct {
		Messages []struct {
			String string `json:"string"`
		} `json:"messages"`
	} `json:"smartctl"`
	Device struct {
		Name string `json:"name"`
	} `json:"device"`
	ModelName    string `json:"model_name"`
	SerialNumber string `json:"serial_number"`
	SmartStatus  *struct {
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
			ID  int `json:"id"`
			Raw struct {
				Value int64 `json:"value"`
			} `json:"raw"`
		} `json:"table"`
	} `json:"ata_smart_attributes"`
}

// Parse reads smartctl --json output. Only ATA attributes fill the sector
// and CRC counters; NVMe and SCSI disks report pass/fail, hours and
// temperature. ponytail: map nvme_smart_health_information_log
// (media_errors) and scsi_grown_defect_list when such disks are archived.
func Parse(raw []byte) (Report, error) {
	var out output
	if err := json.Unmarshal(raw, &out); err != nil {
		return Report{}, fmt.Errorf("parse smartctl JSON output: %w", err)
	}
	report := Report{
		PowerOnHours: out.PowerOnTime.Hours, TemperatureC: out.Temperature.Current,
		Device: out.Device.Name, Model: out.ModelName, Serial: out.SerialNumber,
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
	}
	return report, nil
}

// Warnings lists what deserves attention in cur. previous is the drive's
// prior report with a CRC counter, or nil; a rising CRC count usually points
// at the cable or the USB bridge rather than the platters.
func Warnings(cur Report, previous *Report) []string {
	var out []string
	if cur.Passed != nil && !*cur.Passed {
		out = append(out, "SMART overall self-assessment FAILED")
	}
	counter := func(value *int64, what string) {
		if value != nil && *value > 0 {
			out = append(out, fmt.Sprintf("%d %s", *value, what))
		}
	}
	counter(cur.Reallocated, "reallocated sectors")
	counter(cur.Pending, "pending sectors")
	counter(cur.OfflineUncorrectable, "offline uncorrectable sectors")
	if previous != nil && previous.UDMACRCErrors != nil && cur.UDMACRCErrors != nil && *cur.UDMACRCErrors > *previous.UDMACRCErrors {
		out = append(out, fmt.Sprintf("UDMA CRC errors rose from %d to %d (check the cable or USB bridge)", *previous.UDMACRCErrors, *cur.UDMACRCErrors))
	}
	return out
}

// ErrNotInstalled reports that smartctl is not on PATH.
var ErrNotInstalled = errors.New("smartctl not found on PATH; install smartmontools to read SMART data")

var validType = regexp.MustCompile(`^[a-z][a-z0-9,+]*$`)

// Read runs "smartctl --json -a [-d TYPE] DEVICE", which only reads
// identity, health, attributes and logs: it never starts a self-test or
// changes a setting. TYPE "" or "auto" lets smartctl choose; "sat" is the
// usual fix for USB enclosures.
//
// smartctl's exit status is a bitmask. Bits 0 (bad command line) and 1
// (device open failed, or an unknown USB bridge) mean nothing was read and
// return an error. Bits 2 and up report disk problems or failed commands and
// still come with valid JSON, which is returned.
func Read(ctx context.Context, device, deviceType string) ([]byte, error) {
	if device == "" || strings.HasPrefix(device, "-") {
		return nil, fmt.Errorf("invalid device %q", device)
	}
	args := []string{"--json", "-a"}
	switch {
	case deviceType == "" || deviceType == "auto":
	case validType.MatchString(deviceType):
		args = append(args, "-d", deviceType)
	default:
		return nil, fmt.Errorf("invalid device type %q", deviceType)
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
		return nil, fmt.Errorf("smartctl could not read %s (exit status %d): %s", device, exit.ExitCode(), messages(raw))
	}
	return raw, nil
}

func messages(raw []byte) string {
	var out output
	if json.Unmarshal(raw, &out) != nil || len(out.Smartctl.Messages) == 0 {
		return "no details in its output"
	}
	var lines []string
	for _, message := range out.Smartctl.Messages {
		lines = append(lines, strings.TrimSpace(message.String))
	}
	return strings.Join(lines, "; ")
}
