//go:build !darwin

package headtrack

import "time"

type nativeTracker struct{}

func platformSupported() bool        { return false }
func platformAvailable() bool        { return false }
func platformAuthStatus() AuthStatus { return AuthUnsupported }

func startNativeTracker(
	_ func(Quaternion, SensorLocation, time.Time),
	_ func(error),
) (*nativeTracker, error) {
	return nil, ErrUnsupported
}

func (n *nativeTracker) stop() {}
