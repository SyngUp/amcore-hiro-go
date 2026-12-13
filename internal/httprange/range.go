// Package httprange validates partial media responses.
package httprange

import (
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Validate verifies an HTTP 206 Content-Range header matches
// the requested [offset, offset+length-1] byte range (RFC 9110 §14.4).
func Validate(header string, offset, length int64) error {
	if offset < 0 || length <= 0 || offset > math.MaxInt64-length {
		return fmt.Errorf("invalid requested byte range")
	}
	raw := strings.TrimSpace(header)
	if len(raw) < len("bytes ") || !strings.EqualFold(raw[:len("bytes ")], "bytes ") {
		return fmt.Errorf("invalid Content-Range %q", header)
	}
	spec := strings.TrimSpace(raw[len("bytes "):])
	rangePart, totalPart, ok := strings.Cut(spec, "/")
	if !ok {
		return fmt.Errorf("invalid Content-Range %q", header)
	}
	startStr, endStr, ok := strings.Cut(rangePart, "-")
	if !ok {
		return fmt.Errorf("invalid Content-Range %q", header)
	}
	start, err1 := strconv.ParseInt(startStr, 10, 64)
	end, err2 := strconv.ParseInt(endStr, 10, 64)
	wantEnd := offset + length - 1
	if err1 != nil || err2 != nil || start < 0 || end < 0 || start != offset || end != wantEnd {
		return fmt.Errorf("unexpected Content-Range %q, want bytes %d-%d/*", header, offset, wantEnd)
	}
	if totalPart != "*" {
		total, err := strconv.ParseInt(totalPart, 10, 64)
		if err != nil || total <= end {
			return fmt.Errorf("invalid Content-Range total %q", header)
		}
	}
	return nil
}
