package audio

import (
	"context"
	"errors"
	"strings"
	"time"
)

// Device identifies a process-local route. An empty ID follows the system
// default. SampleRate and the WAVE speaker mask are zero where unknown.
type Device struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Backend     string `json:"backend"`
	Default     bool   `json:"default,omitempty"`
	SampleRate  int    `json:"sampleRate,omitempty"`
	Exclusive   bool   `json:"exclusive,omitempty"`
	ChannelMask uint32 `json:"channelMask,omitempty"`
}

// Devices returns available outputs without changing any system settings.
// The first entry always follows the OS default output.
func Devices(ctx context.Context) ([]Device, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	extra, err := listDevices(ctx)
	return append([]Device{{Name: "System default", Backend: "default", Default: true}}, extra...), err
}

// OutputStatus distinguishes the mixer clock from a verified device rate.
// BitPerfect describes an exclusive PCM route. The source codec is checked
// separately by the high-level engine. Channels and ChannelMask describe
// the negotiated mixer output, before external system processing.
type OutputStatus struct {
	DeviceID     string `json:"deviceId"`
	Backend      string `json:"backend"`
	Format       string `json:"format"`
	SampleRate   int    `json:"sampleRate"`
	Channels     int    `json:"channels,omitempty"`
	ChannelMask  uint32 `json:"channelMask,omitempty"`
	HardwareRate int    `json:"hardwareRate,omitempty"`
	BitDepth     int    `json:"bitDepth,omitempty"`
	Exclusive    bool   `json:"exclusive"`
	BitPerfect   bool   `json:"bitPerfect"`
	Active       bool   `json:"active"`
	// Fallback reports that playback fell back to the silent timing stand-in
	// because the audio output could not be opened or failed.
	Fallback bool `json:"fallback,omitempty"`
	// Error describes the active audio output failure, if any.
	Error string `json:"error,omitempty"`
}

type deviceReporter interface{ outputStatus() OutputStatus }

// Output gives one engine ownership of a direct route. The system output is
// shared by all other players in this process. Its zero value is usable.
type Output struct{ lease bool }
type route struct {
	id         string
	owner      *Output
	bits, rate int
}

type routeChange struct {
	ctx     context.Context
	route   route
	initial speakerLayout
	done    chan error
}

var (
	// Protected by mu. Only the output goroutine calls a native open or close.
	selected          route
	pending           *routeChange
	status            OutputStatus
	previous          route
	openNamed         = openNamedDevice
	openNamedChannels = openNamedDeviceChannels
	switchGate        = make(chan struct{}, 1)
	ErrExclusive      = errors.New("audio: exclusive output requires one unprocessed stereo player at the exact device format")
	ErrDevice         = errors.New("audio: output device unavailable")
)

// Status describes the last known state of the process output.
func Status() OutputStatus {
	mu.Lock()
	defer mu.Unlock()
	return status
}

// WaitForOutput waits for the playback clock to reach the last frame mixed
// at the time of the call. The clock uses the device's estimated buffering,
// just like Player.Position. Call it before exiting after natural playback
// completion. End callbacks run on the mix timeline so gapless handoffs can
// still be scheduled ahead. This does not stop or flush any other voice.
func WaitForOutput(ctx context.Context) error {
	mu.Lock()
	target := mixed
	mu.Unlock()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		mu.Lock()
		left, rate, active := target-heard(), sampleRate, status.Active
		mu.Unlock()
		if err := Err(); err != nil {
			return errors.Join(ErrDevice, err)
		}
		if !active || left <= 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(max(time.Millisecond, frames(left, rate))):
		}
	}
}

// Select changes the shared output. A failed or canceled change restores
// the previous route and resumes at the last heard frame.
func (o *Output) Select(ctx context.Context, id string) error {
	return o.SelectLayout(ctx, id, 0)
}

// SelectLayout is Select with a WAVE speaker mask for the first open while
// idle. Some multichannel endpoints reject an initial stereo probe. Active
// voices still choose the mixer format, and a zero mask keeps the last one.
func (o *Output) SelectLayout(ctx context.Context, id string, mask uint32) error {
	switch initial := speakerLayout(mask); initial {
	case 0, stereoLayout, layout51, layout71, layout512, layout714:
		return o.change(ctx, route{id: id}, initial)
	default:
		return errSpeakerLayout
	}
}

// Reserve requests an exact integer hardware route, never an emulated
// shared-mode fallback. Only players bound to o may play until Release.
func (o *Output) Reserve(ctx context.Context, id string, rate, bits int) error {
	if o == nil || id == "" || rate < lowestRate || rate > highestRate || bits != 16 && bits != 24 {
		return ErrExclusive
	}
	return o.change(ctx, route{id: id, rate: rate, bits: bits, owner: o}, 0)
}

func (o *Output) change(ctx context.Context, next route, initial speakerLayout) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if strings.ContainsRune(next.id, 0) {
		return ErrDevice
	}
	select {
	case switchGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-switchGate }()
	mu.Lock()
	if selected.owner != nil && selected.owner != o {
		mu.Unlock()
		return ErrExclusive
	}
	if testMode {
		mu.Unlock()
		return ErrDevice
	}
	if next.owner != nil {
		if volume != 1 {
			mu.Unlock()
			return ErrExclusive
		}
		for _, v := range voices {
			if v.closed || !v.playing {
				continue
			}
			if v.owner != o || !v.exact(next) || (v.link != nil && (v.link.overlap != 0 || !v.link.next.v.exact(next))) {
				mu.Unlock()
				return ErrExclusive
			}
		}
	}
	if len(voices) != 0 {
		initial = 0
	}
	if selected == next && ((next.id == "" && Err() == nil && !status.Fallback) || (status.Active && (initial == 0 || initial == wantedLayout))) {
		mu.Unlock()
		return nil
	}
	job := &routeChange{ctx: ctx, route: next, initial: initial, done: make(chan error, 1)}
	pending = job
	reopens++
	wakeOutput()
	mu.Unlock()
	// Native opens cannot be canceled mid-call. Canceling the request prevents
	// commit and lets another caller take the gate as soon as it returns.
	select {
	case err := <-job.done:
		return err
	case <-ctx.Done():
		mu.Lock()
		if pending == job {
			pending = nil
			mu.Unlock()
			return ctx.Err()
		}
		mu.Unlock()
		return <-job.done
	}
}

// Release relinquishes an exclusive route, restoring the prior selection.
func (o *Output) Release() {
	mu.Lock()
	defer mu.Unlock()
	if o != nil && pending != nil && pending.route.owner == o {
		pending.done <- context.Canceled
		pending = nil
	}
	if o == nil || selected.owner != o {
		return
	}
	o.lease = false
	selected, previous = previous, route{}
	status = OutputStatus{DeviceID: selected.id}
	reopens++
	wakeOutput()
}

// Bind associates a stopped player with its engine and source PCM precision.
func (o *Output) Bind(p *Player, bits int) {
	mu.Lock()
	defer mu.Unlock()
	if !p.v.active && p.v.queued == nil {
		p.v.owner, p.v.bits = o, bits
	}
}

func (v *voice) exact(r route) bool {
	return v.owner == r.owner && v.ch == channels && v.bits == r.bits && int(v.rate) == r.rate && v.pan == 0 && v.speed == 1 && v.volume == 1 && v.fx == nil && v.st == nil
}

func outputPlan() (route, *routeChange) {
	mu.Lock()
	defer mu.Unlock()
	if pending != nil {
		return pending.route, pending
	}
	return selected, nil
}

func openRoute(r route, lat time.Duration, rate int, layout speakerLayout) (device, int, error) {
	if r.id == "" {
		if layout == stereoLayout {
			return openOutput(lat, rate)
		}
		return openOutputChannels(lat, rate, layout)
	}
	mu.Lock()
	opener := openNamed
	openerCh := openNamedChannels
	mu.Unlock()
	var (
		d   device
		n   int
		err error
	)
	if layout == stereoLayout {
		d, n, err = opener(r, lat, rate)
	} else {
		d, n, err = openerCh(r, lat, rate, layout)
	}
	if err == nil && r.owner != nil {
		rep, ok := d.(deviceReporter)
		if !ok {
			d.close()
			return nil, 0, ErrExclusive
		}
		info := rep.outputStatus()
		if !info.Exclusive || !info.BitPerfect || info.HardwareRate != r.rate || info.BitDepth != r.bits {
			d.close()
			return nil, 0, ErrExclusive
		}
	}
	return d, n, err
}

// commitRoute runs on the native output thread. Rejection leaves selected
// unchanged so the next iteration opens the previous device.
func commitRoute(r route, job *routeChange, d device, rate int, layout speakerLayout, err error) bool {
	info := OutputStatus{DeviceID: r.id}
	if err == nil {
		if rep, ok := d.(deviceReporter); ok {
			info = rep.outputStatus()
		} else {
			info.Format = "float32"
		}
		info.DeviceID, info.SampleRate, info.Active = r.id, rate, true
		info.Channels, info.ChannelMask = layout.channels(), uint32(layout)
	}
	mu.Lock()
	startDispatch := false
	if job != nil {
		if pending != job {
			mu.Unlock()
			return false
		}
		if job.ctx.Err() != nil {
			err = job.ctx.Err()
		}
		pending = nil
		if err != nil {
			mu.Unlock()
			job.done <- err
			return false
		}
		if selected.owner != nil {
			selected.owner.lease = false
		}
		if r.owner != nil {
			if selected.owner == nil {
				previous = selected
			}
			r.owner.lease = true
		} else {
			previous = route{}
		}
		selected = r
		if job.initial != 0 {
			// Remember the request even on stereo fallback. Do so only on
			// commit so failed or canceled probes cannot change a route.
			wanted, wantedLayout = defaultRate, job.initial
		}
		status = info
		startDispatch = recordErrLocked(nil, status)
		job.done <- nil
	} else {
		if selected != r {
			mu.Unlock()
			return false
		}
		status = info
		if err == nil {
			startDispatch = recordErrLocked(nil, status)
		}
	}
	mu.Unlock()
	if startDispatch {
		go dispatchErrNotifications()
	}
	return true
}

func setFallbackOutputErr(deviceID string, rate int, layout speakerLayout, err error) {
	mu.Lock()
	status = OutputStatus{
		DeviceID:    deviceID,
		Backend:     "null",
		SampleRate:  rate,
		Channels:    layout.channels(),
		ChannelMask: uint32(layout),
		Fallback:    true,
		Error:       errString(err),
	}
	start := recordErrLocked(err, status)
	mu.Unlock()
	if start {
		go dispatchErrNotifications()
	}
}

func setDeviceOutputErr(deviceID string, err error) {
	mu.Lock()
	status = OutputStatus{
		DeviceID: deviceID,
		Error:    errString(err),
	}
	start := recordErrLocked(err, status)
	mu.Unlock()
	if start {
		go dispatchErrNotifications()
	}
}

func routeClosed() {
	errStr := errString(Err())
	mu.Lock()
	status = OutputStatus{DeviceID: selected.id, Error: errStr}
	mu.Unlock()
}

// The reservation also guards against a second player starting while a new
// native device is opening. Callers hold mu.
func exclusiveRoute() route {
	if pending != nil && pending.route.owner != nil {
		return pending.route
	}
	return selected
}
func (v *voice) direct() bool {
	return v.owner != nil && exclusiveRoute().owner == v.owner
}

// Available checks whether another engine owns the device.
func (o *Output) Available() bool {
	mu.Lock()
	defer mu.Unlock()
	r := exclusiveRoute()
	return r.owner == nil || r.owner == o
}

// OwnsExclusive reports whether this engine owns the selected direct route.
func (o *Output) OwnsExclusive() bool {
	mu.Lock()
	defer mu.Unlock()
	return o != nil && o.lease && selected.owner == o
}
