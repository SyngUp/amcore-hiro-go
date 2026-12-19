//go:build !js && !darwin && !(linux && (amd64 || arm64)) && !(windows && (amd64 || arm64))

package audio

import (
	"context"
	"time"
)

func listDevices(context.Context) ([]Device, error)                  { return nil, errUnsupported }
func openNamedDevice(route, time.Duration, int) (device, int, error) { return nil, 0, errUnsupported }
func openNamedDeviceChannels(route, time.Duration, int, speakerLayout) (device, int, error) {
	return nil, 0, errUnsupported
}
