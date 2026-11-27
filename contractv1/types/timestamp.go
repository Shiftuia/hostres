package types

// String returns the exact RFC 3339 wire text of the timestamp.
func (t Timestamp) String() string { return string(t) }
