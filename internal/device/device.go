// Package device reads the physical identity of a mounted volume: disk WWN
// and serial, filesystem and partition UUIDs, the Windows volume serial and
// the volume label. It is best effort and read-only: an empty result means
// "identity unknown", never "a different drive".
package device

// Identity is one identifier of a mounted volume.
type Identity struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// Identity kinds, strongest first. Only FSLabel is weak.
const (
	WWN          = "wwn"
	DiskSerial   = "disk_serial"
	FSUUID       = "fs_uuid"
	PartUUID     = "part_uuid"
	VolumeSerial = "volume_serial"
	FSLabel      = "fs_label"
)

// Strong reports whether an identity of this kind can decide which drive is
// mounted. A label is only a hint: many drives share names like "BACKUP".
func Strong(kind string) bool {
	switch kind {
	case WWN, DiskSerial, FSUUID, PartUUID, VolumeSerial:
		return true
	}
	return false
}
