package device

// Space is the size of the volume holding a path, as the filesystem reports
// it: Total bytes, and Free bytes available to this user.
type Space struct {
	Total uint64 `json:"total_bytes"`
	Free  uint64 `json:"free_bytes"`
}
