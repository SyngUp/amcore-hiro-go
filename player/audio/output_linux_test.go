//go:build linux && (amd64 || arm64)

package audio

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestParseALSADefaultPCMType(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "arch 99-pipewire-default.conf",
			src: `
pcm.!default {
    type pipewire
    playback_node "-1"
    capture_node  "-1"
    hint {
        show on
        description "Default ALSA Output (currently PipeWire Media Server)"
    }
}

ctl.!default {
    type pipewire
}
`,
			want: "pipewire",
		},
		{
			name: "50-pipewire.conf defines pcm.pipewire not default",
			src: `
pcm.pipewire {
    type pipewire
}
ctl.pipewire {
    type pipewire
}
`,
			want: "",
		},
		{
			name: "pulseaudio default",
			src:  `pcm.!default { type pulse }`,
			want: "pulse",
		},
		{
			name: "alias form",
			src:  `pcm.!default "pipewire"`,
			want: "pipewire",
		},
		{
			name: "dotted form",
			src:  `pcm.!default.type = pipewire`,
			want: "pipewire",
		},
		{
			name: "nested slave type ignored in favor of top-level type",
			src: `
# user override
pcm.!default {
    type plug
    slave {
        pcm {
            type pipewire
        }
    }
}
`,
			want: "plug",
		},
		{
			name: "commented out pipewire ignored",
			src: `
# pcm.!default { type pipewire }
pcm.!default {
    type dmix
}
`,
			want: "dmix",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := parseALSADefaultPCMType(tc.src); got != tc.want {
				t.Fatalf("parseALSADefaultPCMType() = %q, want %q", got, tc.want)
			}
		})
	}
}

func makeFakeLinuxEnv(envVars map[string]string, files map[string]string, dirs map[string][]string, statFn func(string) (os.FileInfo, error), dialFn func(string, time.Duration) error) linuxAudioEnv {
	return linuxAudioEnv{
		getenv: func(k string) string { return envVars[k] },
		readFile: func(path string) ([]byte, error) {
			if data, ok := files[path]; ok {
				return []byte(data), nil
			}
			return nil, os.ErrNotExist
		},
		readDir: func(dir string) ([]os.DirEntry, error) {
			names, ok := dirs[dir]
			if !ok {
				return nil, os.ErrNotExist
			}
			entries := make([]os.DirEntry, len(names))
			for i, n := range names {
				entries[i] = fakeDirEntry(n)
			}
			return entries, nil
		},
		stat: func(path string) (os.FileInfo, error) {
			if statFn != nil {
				return statFn(path)
			}
			if _, ok := files[path]; ok {
				return fakeFileInfo{mode: 0o644}, nil
			}
			return nil, os.ErrNotExist
		},
		dialUnix: func(path string, timeout time.Duration) error {
			if dialFn != nil {
				return dialFn(path, timeout)
			}
			return errors.New("connection refused")
		},
		getuid: func() int { return 1000 },
	}
}

type fakeDirEntry string

func (f fakeDirEntry) Name() string               { return string(f) }
func (f fakeDirEntry) IsDir() bool                { return false }
func (f fakeDirEntry) Type() os.FileMode          { return 0 }
func (f fakeDirEntry) Info() (os.FileInfo, error) { return fakeFileInfo{}, nil }

type fakeFileInfo struct{ mode os.FileMode }

func (f fakeFileInfo) Name() string       { return "" }
func (f fakeFileInfo) Size() int64        { return 0 }
func (f fakeFileInfo) Mode() os.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeFileInfo) IsDir() bool        { return false }
func (f fakeFileInfo) Sys() any           { return nil }

func resetLinuxOpenHooks(t *testing.T) {
	t.Helper()
	origPulse := pulseOpener
	origALSA := alsaOpener
	origEnv := linuxEnv
	origTimeout := linuxOpenTimeout
	t.Cleanup(func() {
		pulseOpener = origPulse
		alsaOpener = origALSA
		linuxEnv = origEnv
		linuxOpenTimeout = origTimeout
	})
}

func TestLinuxSkipsALSADefaultWhenPipeWireSocketUnreachable(t *testing.T) {
	resetLinuxOpenHooks(t)

	var alsaCalls atomic.Int32
	pulseOpener = func(time.Duration, int, int, speakerLayout) (device, error) {
		return nil, errors.New("audio: PulseAudio: Connection refused")
	}
	alsaOpener = func(time.Duration, int, speakerLayout) (device, error) {
		alsaCalls.Add(1)
		return newLoggedDevice(), nil
	}
	linuxEnv = makeFakeLinuxEnv(
		map[string]string{"XDG_RUNTIME_DIR": "/tmp/sandbox-rt-empty"},
		map[string]string{
			"/usr/share/alsa/alsa.conf.d/99-pipewire-default.conf": `pcm.!default { type pipewire }`,
			"/proc/asound/pcm": "00-00: ALC897 Analog : ALC897 Analog : playback 1 : capture 1\n",
		},
		map[string][]string{
			"/usr/share/alsa/alsa.conf.d": {"99-pipewire-default.conf"},
		},
		nil,
		nil,
	)

	dev, _, err := openDeviceChannels(40*time.Millisecond, 48000, stereoLayout)
	if dev != nil || err == nil {
		t.Fatalf("openDeviceChannels = (%v, %v), want nil device and error", dev, err)
	}
	if !errors.Is(err, errBackendUnavailable) {
		t.Fatalf("err = %v, want errBackendUnavailable", err)
	}
	if got := alsaCalls.Load(); got != 0 {
		t.Fatalf("alsaOpener called %d times, want 0 (must skip PipeWire ALSA default when socket missing)", got)
	}

	// Unset XDG_RUNTIME_DIR/PIPEWIRE_RUNTIME_DIR must also skip PipeWire ALSA default
	// rather than probing /run/user/<uid>, matching PipeWire's local-socket behavior.
	linuxEnv = makeFakeLinuxEnv(
		map[string]string{},
		map[string]string{
			"/usr/share/alsa/alsa.conf.d/99-pipewire-default.conf": `pcm.!default { type pipewire }`,
		},
		map[string][]string{
			"/usr/share/alsa/alsa.conf.d": {"99-pipewire-default.conf"},
		},
		func(path string) (os.FileInfo, error) {
			if path == "/run/user/1000/pipewire-0" {
				return fakeFileInfo{mode: os.ModeSocket | 0o600}, nil
			}
			return nil, os.ErrNotExist
		},
		func(string, time.Duration) error { return nil },
	)
	dev, _, err = openDeviceChannels(40*time.Millisecond, 48000, stereoLayout)
	if dev != nil || !errors.Is(err, errBackendUnavailable) {
		t.Fatalf("unset runtime dir openDeviceChannels = (%v, %v), want nil + errBackendUnavailable", dev, err)
	}
	if got := alsaCalls.Load(); got != 0 {
		t.Fatalf("alsaOpener called %d times with unset runtime dir, want 0", got)
	}
}

func TestLinuxAllowsALSADefaultWhenPipeWireSocketReachable(t *testing.T) {
	resetLinuxOpenHooks(t)

	rtDir := t.TempDir()
	sockPath := filepath.Join(rtDir, "pipewire-0")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix socket: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()

	var alsaCalls atomic.Int32
	pulseOpener = func(time.Duration, int, int, speakerLayout) (device, error) {
		return nil, errors.New("audio: PulseAudio: Connection refused")
	}
	alsaOpener = func(time.Duration, int, speakerLayout) (device, error) {
		alsaCalls.Add(1)
		return newLoggedDevice(), nil
	}
	realEnv := defaultLinuxAudioEnv()
	linuxEnv = makeFakeLinuxEnv(
		map[string]string{"XDG_RUNTIME_DIR": rtDir},
		map[string]string{
			"/usr/share/alsa/alsa.conf.d/99-pipewire-default.conf": `pcm.!default { type pipewire }`,
		},
		map[string][]string{
			"/usr/share/alsa/alsa.conf.d": {"99-pipewire-default.conf"},
		},
		realEnv.stat,
		realEnv.dialUnix,
	)

	dev, n, err := openDeviceChannels(40*time.Millisecond, 48000, stereoLayout)
	if err != nil || dev == nil || n <= 0 {
		t.Fatalf("openDeviceChannels with live PipeWire socket = (%v, %d, %v), want success", dev, n, err)
	}
	dev.close()
	if got := alsaCalls.Load(); got != 1 {
		t.Fatalf("alsaOpener called %d times, want 1", got)
	}
}

func TestLinuxAllowsALSADefaultWhenUserOverridesPipeWire(t *testing.T) {
	resetLinuxOpenHooks(t)

	var alsaCalls atomic.Int32
	pulseOpener = func(time.Duration, int, int, speakerLayout) (device, error) {
		return nil, errors.New("audio: PulseAudio: Connection refused")
	}
	alsaOpener = func(time.Duration, int, speakerLayout) (device, error) {
		alsaCalls.Add(1)
		return newLoggedDevice(), nil
	}
	linuxEnv = makeFakeLinuxEnv(
		map[string]string{
			"XDG_RUNTIME_DIR": "/tmp/sandbox-rt-empty",
			"HOME":            "/home/testuser",
		},
		map[string]string{
			"/usr/share/alsa/alsa.conf.d/99-pipewire-default.conf": `pcm.!default { type pipewire }`,
			"/home/testuser/.asoundrc":                             `pcm.!default { type hw card 0 }`,
		},
		map[string][]string{
			"/usr/share/alsa/alsa.conf.d": {"99-pipewire-default.conf"},
		},
		nil,
		nil,
	)

	dev, _, err := openDeviceChannels(40*time.Millisecond, 48000, stereoLayout)
	if err != nil || dev == nil {
		t.Fatalf("openDeviceChannels with ~/.asoundrc hw override = (%v, %v), want success", dev, err)
	}
	dev.close()
	if got := alsaCalls.Load(); got != 1 {
		t.Fatalf("alsaOpener called %d times, want 1", got)
	}
}

func TestLinuxSkipsALSADefaultWhenNoPlaybackPCM(t *testing.T) {
	resetLinuxOpenHooks(t)

	var alsaCalls atomic.Int32
	pulseOpener = func(time.Duration, int, int, speakerLayout) (device, error) {
		return nil, errors.New("audio: PulseAudio: Connection refused")
	}
	alsaOpener = func(time.Duration, int, speakerLayout) (device, error) {
		alsaCalls.Add(1)
		return newLoggedDevice(), nil
	}
	linuxEnv = makeFakeLinuxEnv(
		map[string]string{"XDG_RUNTIME_DIR": "/tmp/empty"},
		map[string]string{"/proc/asound/pcm": ""},
		nil,
		nil,
		nil,
	)

	_, _, err := openDeviceChannels(40*time.Millisecond, 48000, stereoLayout)
	if !errors.Is(err, errBackendUnavailable) {
		t.Fatalf("err = %v, want errBackendUnavailable", err)
	}
	if alsaCalls.Load() != 0 {
		t.Fatalf("alsaOpener called %d times, want 0", alsaCalls.Load())
	}
}

type closableDummyDevice struct {
	closed atomic.Bool
}

func (d *closableDummyDevice) write([]float32) error { return nil }
func (d *closableDummyDevice) close()                { d.closed.Store(true) }

func TestLinuxOpenGuardTimeoutCircuitBreakerAndLateClose(t *testing.T) {
	t.Parallel()

	var (
		gate    openGuard
		calls   atomic.Int32
		unblock = make(chan struct{})
		lateDev = &closableDummyDevice{}
	)

	// 1. First call hangs beyond timeout -> returns timeout error promptly.
	start := time.Now()
	dev, err := gate.call(30*time.Millisecond, "ALSA", func() (device, error) {
		calls.Add(1)
		<-unblock
		return lateDev, nil
	})
	if dev != nil || !errors.Is(err, errOpenTimeout) || !errors.Is(err, errBackendUnavailable) || !errors.Is(err, ErrDevice) {
		t.Fatalf("first call = (%v, %v), want ErrDevice+errBackendUnavailable+errOpenTimeout", dev, err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("timeout took %v, expected ~30ms", elapsed)
	}

	// 2. Second call while first is still stuck must circuit-break immediately
	// without spawning another goroutine or invoking fn again.
	start2 := time.Now()
	dev2, err2 := gate.call(time.Second, "ALSA", func() (device, error) {
		calls.Add(1)
		return &closableDummyDevice{}, nil
	})
	if dev2 != nil || !errors.Is(err2, errBackendUnavailable) || !errors.Is(err2, ErrDevice) {
		t.Fatalf("second call = (%v, %v), want circuit-breaker error", dev2, err2)
	}
	if elapsed := time.Since(start2); elapsed > 200*time.Millisecond {
		t.Fatalf("circuit-breaker took %v, want immediate return", elapsed)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("fn called %d times while in-flight, want 1", got)
	}

	// 3. Unblock the late call: guard must close lateDev automatically and clear inFlight.
	gate.mu.Lock()
	done := gate.done
	gate.mu.Unlock()
	close(unblock)
	waitFor(t, "late open goroutine exit", done)

	if !lateDev.closed.Load() {
		t.Fatal("late-returned device after timeout was not closed")
	}

	// 4. Subsequent call succeeds cleanly once the stuck call has returned.
	good := &closableDummyDevice{}
	dev3, err3 := gate.call(time.Second, "ALSA", func() (device, error) {
		calls.Add(1)
		return good, nil
	})
	if err3 != nil || dev3 != good {
		t.Fatalf("third call = (%v, %v), want good device", dev3, err3)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("total calls = %d, want 2", got)
	}
}
