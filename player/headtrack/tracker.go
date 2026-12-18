package headtrack

import (
	"errors"
	"sync"
	"time"

	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

var (
	// ErrUnsupported indicates head-tracking hardware access is not available
	// on this OS or OS version (e.g. non-macOS or macOS < 14).
	ErrUnsupported = errors.New("headtrack: headphone motion unsupported on this platform")
	// ErrUnavailable indicates no compatible head-tracking headphones are
	// available to CoreMotion.
	ErrUnavailable = errors.New("headtrack: headphone motion unavailable")
	// ErrMissingUsageDescription indicates the host macOS process does not
	// expose NSMotionUsageDescription in its main bundle Info.plist. Starting
	// CoreMotion without it causes macOS TCC to terminate the process with
	// SIGABRT, so Start refuses safely instead.
	ErrMissingUsageDescription = errors.New("headtrack: Info.plist missing NSMotionUsageDescription")
)

// AuthStatus describes the OS privacy authorization state for headphone motion.
type AuthStatus int

const (
	AuthUnsupported AuthStatus = iota
	AuthNotDetermined
	AuthRestricted
	AuthDenied
	AuthAuthorized
)

func (a AuthStatus) String() string {
	switch a {
	case AuthNotDetermined:
		return "not_determined"
	case AuthRestricted:
		return "restricted"
	case AuthDenied:
		return "denied"
	case AuthAuthorized:
		return "authorized"
	default:
		return "unsupported"
	}
}

// SensorLocation identifies which earbud or earcup is supplying IMU updates.
type SensorLocation int

const (
	SensorUnknown SensorLocation = iota
	SensorLeft
	SensorRight
)

func (l SensorLocation) String() string {
	switch l {
	case SensorLeft:
		return "left"
	case SensorRight:
		return "right"
	default:
		return "unknown"
	}
}

// Status is a point-in-time snapshot of a Tracker's state.
type Status struct {
	Supported      bool
	Available      bool
	Active         bool
	Authorized     AuthStatus
	SensorLocation SensorLocation
	SampleRateHz   float64
	Samples        uint64
	Quaternion     Quaternion
	Orientation    spatial.Orientation
	Err            error
}

// Option configures a Tracker.
type Option func(*config)

type config struct {
	autoRecenter time.Duration
	onPose       func(spatial.Orientation)
}

// WithAutoRecenter enables slow yaw auto-recentering with time constant tau.
// Zero or negative disables auto-recentering (the default).
func WithAutoRecenter(tau time.Duration) Option {
	return func(c *config) { c.autoRecenter = max(0, tau) }
}

// WithOnPose registers an optional callback invoked whenever a new filtered
// orientation arrives from the headphone IMU.
func WithOnPose(fn func(spatial.Orientation)) Option {
	return func(c *config) { c.onPose = fn }
}

// Tracker streams live headphone head-orientation updates and exposes a
// lock-free Orientation() method suitable for player.Engine.SetHeadTracker.
type Tracker struct {
	filter *Filter
	onPose func(spatial.Orientation)

	mu     sync.Mutex
	active bool
	loc    SensorLocation
	lastEr error
	native *nativeTracker
	closed bool
}

// New creates a stopped Tracker. Call Start to begin streaming headphone motion.
func New(opts ...Option) *Tracker {
	var cfg config
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	return &Tracker{
		filter: NewFilter(cfg.autoRecenter),
		onPose: cfg.onPose,
	}
}

// Supported reports whether the current OS build includes a native headphone
// motion backend (true on macOS 14+ with CoreMotion, false elsewhere).
func Supported() bool { return platformSupported() }

// Available reports whether CoreMotion currently sees a head-tracking capable
// headphone device.
func Available() bool { return platformAvailable() }

// AuthorizationStatus returns the current OS motion-permission state.
func AuthorizationStatus() AuthStatus { return platformAuthStatus() }

// Start begins streaming headphone motion updates. Calling Start on an already
// active Tracker is a no-op.
func (t *Tracker) Start() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return errors.New("headtrack: tracker closed")
	}
	if t.active {
		return nil
	}
	nt, err := startNativeTracker(t.handleSample, t.handleError)
	if err != nil {
		t.lastEr = err
		return err
	}
	t.native = nt
	t.active = true
	t.lastEr = nil
	return nil
}

// Stop halts headphone motion updates without destroying the Tracker.
func (t *Tracker) Stop() {
	t.mu.Lock()
	nt := t.native
	t.native = nil
	t.active = false
	t.mu.Unlock()
	if nt != nil {
		nt.stop()
	}
}

// Close stops tracking and releases native resources.
func (t *Tracker) Close() error {
	t.mu.Lock()
	nt := t.native
	t.native = nil
	t.active = false
	t.closed = true
	t.mu.Unlock()
	if nt != nil {
		nt.stop()
	}
	return nil
}

// Orientation returns the latest calibrated head orientation in degrees.
func (t *Tracker) Orientation() spatial.Orientation {
	return t.filter.Orientation()
}

// Recenter sets forward yaw (0 deg) to the current head heading while keeping
// pitch and roll anchored to gravity.
func (t *Tracker) Recenter() {
	t.filter.Recenter()
	if t.onPose != nil {
		t.onPose(t.filter.Orientation())
	}
}

// RecenterFull zeros yaw, pitch, and roll at the current head pose.
func (t *Tracker) RecenterFull() {
	t.filter.RecenterFull()
	if t.onPose != nil {
		t.onPose(t.filter.Orientation())
	}
}

// SetAutoRecenter updates the slow horizontal auto-recentering time constant.
func (t *Tracker) SetAutoRecenter(tau time.Duration) {
	t.filter.SetAutoRecenter(tau)
}

// Status returns a snapshot of sensor availability, authorization, sample rate,
// and latest orientation.
func (t *Tracker) Status() Status {
	t.mu.Lock()
	active := t.active
	loc := t.loc
	err := t.lastEr
	t.mu.Unlock()
	raw, pose, samples, hz := t.filter.Snapshot()
	return Status{
		Supported:      Supported(),
		Available:      Available(),
		Active:         active,
		Authorized:     AuthorizationStatus(),
		SensorLocation: loc,
		SampleRateHz:   hz,
		Samples:        samples,
		Quaternion:     raw,
		Orientation:    pose,
		Err:            err,
	}
}

func (t *Tracker) handleSample(q Quaternion, loc SensorLocation, at time.Time) {
	pose := t.filter.Update(q, at)
	t.mu.Lock()
	t.loc = loc
	t.lastEr = nil
	cb := t.onPose
	t.mu.Unlock()
	if cb != nil {
		cb(pose)
	}
}

func (t *Tracker) handleError(err error) {
	if err == nil {
		return
	}
	t.mu.Lock()
	t.lastEr = err
	t.mu.Unlock()
}
