//go:build linux && (amd64 || arm64)

package audio

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var (
	pcmLine   = regexp.MustCompile(`(?m)^([0-9]+)-([0-9]+): ([^:]+):.*playback [1-9]`)
	hwAddress = regexp.MustCompile(`^hw:[A-Za-z0-9_]+,[0-9]+$`)
)

func listDevices(ctx context.Context) ([]Device, error) {
	out, perr := pulseDevices(ctx)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b, aerr := os.ReadFile("/proc/asound/pcm")
	for _, parts := range pcmLine.FindAllStringSubmatch(string(b), -1) {
		card, _ := strconv.Atoi(parts[1])
		dev, _ := strconv.Atoi(parts[2])
		id := strconv.Itoa(card)
		if value, err := os.ReadFile("/proc/asound/card" + id + "/id"); err == nil {
			id = strings.TrimSpace(string(value))
		}
		address := fmt.Sprintf("hw:%s,%d", id, dev)
		if !hwAddress.MatchString(address) {
			continue
		}
		out = append(out, Device{ID: "alsa:" + address, Name: strings.TrimSpace(parts[3]) + " (" + address + ")", Backend: "alsa", Exclusive: true})
	}
	if len(out) == 0 && aerr != nil && perr != nil {
		return out, errors.Join(perr, aerr)
	}
	return out, nil
}

func openNamedDevice(r route, ahead time.Duration, rate int) (device, int, error) {
	return openNamedDeviceChannels(r, ahead, rate, stereoLayout)
}

func openNamedDeviceChannels(r route, ahead time.Duration, rate int, layout speakerLayout) (device, int, error) {
	n := rate / 100
	if ahead >= 160*time.Millisecond {
		n = rate / 25
	}
	if id, ok := strings.CutPrefix(r.id, "pulse:"); ok && id != "" && r.owner == nil {
		d, err := openPulseSink(id, ahead, rate, n, layout)
		return d, n, err
	}
	if id, ok := strings.CutPrefix(r.id, "alsa:"); ok && hwAddress.MatchString(id) {
		d, err := openHardware(id, ahead, rate, r.bits, layout)
		return d, n, err
	}
	if r.owner != nil {
		return nil, 0, ErrExclusive
	}
	return nil, 0, ErrDevice
}

func (d *pulseDevice) outputStatus() OutputStatus {
	return OutputStatus{Backend: "pulse", Format: "float32"}
}
func (d *alsaDevice) outputStatus() OutputStatus {
	return OutputStatus{Backend: "alsa", Format: d.format.String(), HardwareRate: d.rate, BitDepth: d.bits, Exclusive: d.rate != 0, BitPerfect: d.bits != 0}
}
