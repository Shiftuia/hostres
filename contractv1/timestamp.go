package contractv1

import (
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

const rfc3339Millis = "2006-01-02T15:04:05.000Z07:00"

// MarshalJSON formats Timestamp as RFC 3339 with millisecond precision (or nanosecond precision
// when sub-millisecond digits are non-zero), matching contracts/v1/common.schema.json.
func (t Timestamp) MarshalJSON() ([]byte, error) {
	tt := time.Time(t)
	layout := rfc3339Millis
	if tt.Nanosecond()%1_000_000 != 0 {
		layout = time.RFC3339Nano
	}
	return json.Marshal(tt.Format(layout))
}

// UnmarshalJSON decodes an RFC 3339 timestamp with an explicit offset, without regex (NFR-17).
func (t *Timestamp) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return errors.New("timestamp cannot be null")
	}
	var s string
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	if !isDateTime(s) {
		return fmt.Errorf("invalid date-time %q", s)
	}
	tt, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return fmt.Errorf("invalid date-time %q: %w", s, err)
	}
	*t = Timestamp(tt)
	return nil
}
