//go:build darwin || (windows && (amd64 || arm64))

package audio

import (
	"context"
	"time"
)

func listDevices(context.Context) ([]Device, error)                  { return nil, nil }
func openNamedDevice(route, time.Duration, int) (device, int, error) { return nil, 0, ErrDevice }
