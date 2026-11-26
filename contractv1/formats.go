package contractv1

import (
	"net/url"
	"strings"
	"time"
)

func isLowerHex(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')
}

func isHostByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-'
}

func isASCIIAlpha(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

func isSchemeByte(c byte) bool {
	return isASCIIAlpha(c) || (c >= '0' && c <= '9') || c == '+' || c == '-' || c == '.'
}

// isUUID checks canonical lowercase 8-4-4-4-12 UUID format without regex (NFR-17).
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return false
	}
	for i := range len(s) {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		if !isLowerHex(s[i]) {
			return false
		}
	}
	return true
}

// isDateTime checks RFC 3339 with uppercase T separator and explicit offset (Z or +/-HH:MM),
// without regex (NFR-17).
func isDateTime(s string) bool {
	if len(s) < 20 {
		return false
	}
	if s[4] != '-' || s[7] != '-' || s[10] != 'T' || s[13] != ':' || s[16] != ':' {
		return false
	}
	for _, i := range []int{0, 1, 2, 3, 5, 6, 8, 9, 11, 12, 14, 15, 17, 18} {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	var fracEnd int
	switch {
	case s[len(s)-1] == 'Z':
		fracEnd = len(s) - 1
	case len(s) >= 25 && (s[len(s)-6] == '+' || s[len(s)-6] == '-') && s[len(s)-3] == ':':
		for _, i := range []int{len(s) - 5, len(s) - 4, len(s) - 2, len(s) - 1} {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
		fracEnd = len(s) - 6
	default:
		return false
	}
	if fracEnd > 19 {
		if s[19] != '.' || fracEnd == 20 {
			return false
		}
		for i := 20; i < fracEnd; i++ {
			if s[i] < '0' || s[i] > '9' {
				return false
			}
		}
	}
	_, err := time.Parse(time.RFC3339Nano, s)
	return err == nil
}

// isHostname checks a lowercase DNS hostname (RFC 1123 labels, 1..253 bytes) without regex (NFR-17).
func isHostname(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	for label := range strings.SplitSeq(s, ".") {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := range len(label) {
			if !isHostByte(label[i]) {
				return false
			}
		}
	}
	return true
}

// isURI checks that s is a valid URI with an explicit scheme and authority/path, without regex (NFR-17).
func isURI(s string) bool {
	u, err := url.Parse(s)
	if err != nil || len(u.Scheme) == 0 {
		return false
	}
	if !isASCIIAlpha(u.Scheme[0]) {
		return false
	}
	for i := 1; i < len(u.Scheme); i++ {
		if !isSchemeByte(u.Scheme[i]) {
			return false
		}
	}
	return u.Host != "" || u.Path != "" || u.Opaque != ""
}
