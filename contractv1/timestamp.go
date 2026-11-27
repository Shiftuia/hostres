package contractv1

import (
	"fmt"
	"time"
)

const canonicalTimestampLayout = "2006-01-02T15:04:05.000Z"

// FormatTimestamp formats a daemon-created timestamp in canonical RFC 3339 UTC milliseconds.
func FormatTimestamp(t time.Time) Timestamp {
	return Timestamp(t.UTC().Format(canonicalTimestampLayout))
}

// String returns the exact RFC 3339 wire text of the timestamp.
func (t Timestamp) String() string { return string(t) }

// Time parses the timestamp wire text into a time.Time value.
func (t Timestamp) Time() (time.Time, error) {
	s := string(t)
	if !isDateTime(s) {
		return time.Time{}, boundError(fmt.Errorf("invalid date-time %q", truncateValue(s)))
	}
	if len(s) > 20 && s[19] == '.' {
		end := len(s) - 1
		if s[end] != 'Z' {
			end = len(s) - 6
		}
		if end-20 > 9 {
			s = s[:29] + s[end:]
		}
	}
	return time.Parse(time.RFC3339Nano, s)
}
