//go:build !linux

package clock

import "time"

var bootOrigin = time.Now()

func bootNow() time.Duration {
	return time.Since(bootOrigin)
}
