//go:build linux && (amd64 || arm64)

package audio

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Linux plays through PulseAudio's simple API, which PipeWire serves as
// well, or else ALSA's default device. Both block while the device holds
// enough, from the output's goroutine.

var (
	pulseLoad sync.Once
	pulseErr  error

	paSimpleNew     func(server, name *byte, dir int32, dev, stream *byte, spec *paSampleSpec, chmap, attr unsafe.Pointer, err *int32) uintptr
	paSimpleWrite   func(s uintptr, data unsafe.Pointer, bytes uintptr, err *int32) int32
	paSimpleLatency func(uintptr, *int32) uint64
	paSimpleFree    func(s uintptr)
	paStrerror      func(err int32) string

	alsaLoad sync.Once
	alsaErr  error

	sndPcmOpen      func(pcm *uintptr, name *byte, stream int32, mode int32) int32
	sndPcmSetChmap  func(uintptr, *alsaChannelMap) int32
	sndPcmSetParams func(pcm uintptr, format, access int32, channels, rate uint32, softResample int32, latency uint32) int32
	sndPcmWritei    func(pcm uintptr, buf unsafe.Pointer, frames uintptr) int
	sndPcmRecover   func(pcm uintptr, err int32, silent int32) int32
	sndPcmClose     func(pcm uintptr) int32
	sndStrerror     func(err int32) string
)

type paSampleSpec struct {
	format   int32
	rate     uint32
	channels uint8
}

// paChannelMap mirrors PulseAudio's pa_channel_map (pulse/channelmap.h).
type paChannelMap struct {
	channels  uint8
	positions [32]int32
}

const (
	paChanFrontLeft  = 1
	paChanFrontRight = 2
	paChanFrontCtr   = 3
	paChanRearLeft   = 5
	paChanRearRight  = 6
	paChanLFE        = 7
	paChanSideLeft   = 10
	paChanSideRight  = 11
)

// Indexed by WAVE mask bit. PulseAudio calls back speakers "rear" and
// exposes height positions after the 32 auxiliary channel slots.
var pulsePositions = [18]int32{
	0: paChanFrontLeft, 1: paChanFrontRight, 2: paChanFrontCtr, 3: paChanLFE,
	4: paChanRearLeft, 5: paChanRearRight, 9: paChanSideLeft, 10: paChanSideRight,
	12: 45, 14: 46, 15: 48, 17: 49,
}

func (m *paChannelMap) mask() uint32 {
	var mask uint32
	if int(m.channels) > len(m.positions) {
		return 0
	}
	for _, position := range m.positions[:m.channels] {
		for bit, pos := range pulsePositions {
			if pos != 0 && pos == position {
				mask |= 1 << bit
				break
			}
		}
	}
	return mask
}

func pulseChannelMap(layout speakerLayout) *paChannelMap {
	if layout == stereoLayout {
		return nil
	}
	m := new(paChannelMap)
	for i, pos := range pulsePositions {
		if layout&(1<<i) != 0 {
			m.positions[m.channels] = pos
			m.channels++
		}
	}
	return m
}

type paBufferAttr struct {
	maxLength, tLength, preBuf, minReq, fragSize uint32
}

const (
	paStreamPlayback  = 1
	paSampleFloat32LE = 5

	sndPcmStreamPlayback      = 0
	sndPcmFormatFloatLE       = 14
	sndPcmAccessRWInterleaved = 3
)

func cstr(s string) *byte {
	b := append([]byte(s), 0)
	return &b[0]
}

func appName() string {
	if exe, err := os.Executable(); err == nil {
		return filepath.Base(exe)
	}
	return "mygo"
}

var (
	errOpenTimeout     = errors.New("audio: backend open timed out")
	errPulseLoadFailed = errors.New("audio: PulseAudio library unavailable")

	// linuxOpenTimeout bounds any blocking PulseAudio or ALSA open call so a
	// hung sound daemon or ALSA plugin cannot permanently wedge audio.run().
	linuxOpenTimeout = 2 * time.Second

	pulseOpenGate openGuard
	alsaOpenGate  openGuard

	// Overridable in Linux unit tests.
	pulseOpener = openPulse
	alsaOpener  = openALSA
	linuxEnv    = defaultLinuxAudioEnv()
)

type linuxAudioEnv struct {
	getenv   func(string) string
	readFile func(string) ([]byte, error)
	readDir  func(string) ([]os.DirEntry, error)
	stat     func(string) (os.FileInfo, error)
	dialUnix func(string, time.Duration) error
	getuid   func() int
}

func defaultLinuxAudioEnv() linuxAudioEnv {
	return linuxAudioEnv{
		getenv:   os.Getenv,
		readFile: os.ReadFile,
		readDir:  os.ReadDir,
		stat:     os.Stat,
		dialUnix: func(path string, timeout time.Duration) error {
			c, err := net.DialTimeout("unix", path, timeout)
			if err != nil {
				return err
			}
			_ = c.Close()
			return nil
		},
		getuid: os.Getuid,
	}
}

type openResult struct {
	dev device
	err error
}

// openGuard runs a blocking native Linux audio open off audio.run()'s goroutine
// with a timeout. If a C call deadlocks (such as PipeWire's ALSA plugin during
// failure teardown), openGuard trips so subsequent retries fail immediately
// without spawning additional leaked threads, and closes any late handle if the
// call eventually unblocks.
type openGuard struct {
	mu       sync.Mutex
	inFlight bool
	done     chan struct{}
}

func (g *openGuard) call(timeout time.Duration, name string, fn func() (device, error)) (device, error) {
	g.mu.Lock()
	if g.inFlight {
		g.mu.Unlock()
		return nil, fmt.Errorf("%w: %w: %s open is still unresponsive", ErrDevice, errBackendUnavailable, name)
	}
	g.inFlight = true
	done := make(chan struct{})
	g.done = done
	g.mu.Unlock()

	resCh := make(chan openResult)
	abandoned := make(chan struct{})
	acked := make(chan struct{})

	go func() {
		panicked := true
		defer func() {
			if panicked {
				g.mu.Lock()
				g.inFlight = false
				g.mu.Unlock()
				close(done)
			}
		}()
		d, err := fn()
		panicked = false

		// Check if the caller already timed out before attempting handoff.
		select {
		case <-abandoned:
			if d != nil {
				d.close()
			}
			g.mu.Lock()
			g.inFlight = false
			g.mu.Unlock()
			close(done)
			return
		default:
		}

		// Unbuffered rendezvous guarantees exact single ownership:
		// - If the caller accepts (d, err), clear inFlight and signal acked
		//   before the caller returns so immediate serial retries never see a
		//   stale inFlight flag.
		// - If the caller timed out, close d strictly on this background
		//   goroutine so the audio output thread can never block in close().
		select {
		case resCh <- openResult{dev: d, err: err}:
			g.mu.Lock()
			g.inFlight = false
			g.mu.Unlock()
			close(done)
			close(acked)
		case <-abandoned:
			if d != nil {
				d.close()
			}
			g.mu.Lock()
			g.inFlight = false
			g.mu.Unlock()
			close(done)
		}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case r := <-resCh:
		<-acked
		return r.dev, r.err
	case <-timer.C:
		close(abandoned)
		return nil, fmt.Errorf("%w: %w: %w: %s open exceeded %v", ErrDevice, errBackendUnavailable, errOpenTimeout, name, timeout)
	}
}

func openDevice(ahead time.Duration, rate int) (device, int, error) {
	return openDeviceChannels(ahead, rate, stereoLayout)
}

func openDeviceChannels(ahead time.Duration, rate int, layout speakerLayout) (device, int, error) {
	perWrite := rate / 100 // 10 ms
	if ahead >= 160*time.Millisecond {
		perWrite = rate / 25 // 40 ms for playback latency
	}
	timeout := linuxOpenTimeout
	d, perr := pulseOpenGate.call(timeout, "PulseAudio", func() (device, error) {
		return pulseOpener(ahead, rate, perWrite, layout)
	})
	if perr == nil {
		return d, perWrite, nil
	}
	if errors.Is(perr, errSpeakerLayout) {
		return nil, 0, perr
	}
	if skip, reason := shouldSkipALSADefault(linuxEnv, perr); skip {
		return nil, 0, fmt.Errorf("%w: %w (%s)", errBackendUnavailable, perr, reason)
	}
	d, aerr := alsaOpenGate.call(timeout, "ALSA", func() (device, error) {
		return alsaOpener(ahead, rate, layout)
	})
	if aerr == nil {
		return d, perWrite, nil
	}
	return nil, 0, errors.Join(perr, aerr)
}

func shouldSkipALSADefault(env linuxAudioEnv, perr error) (bool, string) {
	alsaType := alsaDefaultPCMType(env)
	switch alsaType {
	case "pipewire":
		if errors.Is(perr, errOpenTimeout) {
			return true, "ALSA default routes to PipeWire after PulseAudio open timeout"
		}
		if !pipewireSocketReachable(env) {
			return true, "ALSA default routes to PipeWire but no PipeWire socket is reachable"
		}
		return false, ""
	case "pulse":
		// If libpulse-simple loaded and already failed to connect, falling back to
		// ALSA's pulse plugin only repeats the same failed server handshake.
		if !errors.Is(perr, errPulseLoadFailed) || errors.Is(perr, errOpenTimeout) {
			return true, "ALSA default routes to PulseAudio after PulseAudio failure"
		}
		if !pulseSocketReachable(env) {
			return true, "ALSA default routes to PulseAudio but no PulseAudio socket is reachable"
		}
		return false, ""
	case "":
		if !hasALSAPlaybackPCM(env) {
			return true, "no ALSA playback PCM devices available"
		}
		return false, ""
	default:
		return false, ""
	}
}

func pipewireSocketReachable(env linuxAudioEnv) bool {
	remote := strings.TrimSpace(env.getenv("PIPEWIRE_REMOTE"))
	if remote == "" {
		remote = "pipewire-0"
	}
	// Matches PipeWire's local-socket runtime directory resolution:
	// PIPEWIRE_RUNTIME_DIR -> XDG_RUNTIME_DIR -> USERPROFILE (no /run/user fallback).
	rtDir := env.getenv("PIPEWIRE_RUNTIME_DIR")
	if rtDir == "" {
		rtDir = env.getenv("XDG_RUNTIME_DIR")
	}
	if rtDir == "" {
		rtDir = env.getenv("USERPROFILE")
	}
	for _, entry := range strings.Split(remote, ",") {
		name := strings.TrimSpace(entry)
		if name == "" {
			continue
		}
		sockPath := name
		if !filepath.IsAbs(sockPath) {
			if rtDir == "" {
				continue
			}
			sockPath = filepath.Join(rtDir, sockPath)
		}
		if unixSocketReachable(env, sockPath) {
			return true
		}
	}
	return false
}

func pulseSocketReachable(env linuxAudioEnv) bool {
	if strings.TrimSpace(env.getenv("PULSE_SERVER")) != "" {
		return true
	}
	rtDir := env.getenv("XDG_RUNTIME_DIR")
	if rtDir == "" {
		rtDir = fmt.Sprintf("/run/user/%d", env.getuid())
	}
	if unixSocketReachable(env, filepath.Join(rtDir, "pulse", "native")) {
		return true
	}
	return unixSocketReachable(env, "/run/pulse/native")
}

func unixSocketReachable(env linuxAudioEnv, path string) bool {
	fi, err := env.stat(path)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return false
	}
	return env.dialUnix(path, 50*time.Millisecond) == nil
}

func hasALSAPlaybackPCM(env linuxAudioEnv) bool {
	b, err := env.readFile("/proc/asound/pcm")
	if err != nil {
		return false
	}
	return pcmLine.Match(b)
}

func alsaConfigFiles(env linuxAudioEnv) []string {
	if custom := strings.TrimSpace(env.getenv("ALSA_CONFIG_PATH")); custom != "" {
		var out []string
		for _, p := range filepath.SplitList(custom) {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out
	}
	// Mirrors /usr/share/alsa/alsa.conf pre-load order so later files override
	// earlier ones identically to libasound (notably XDG asoundrc overrides ~/.asoundrc).
	var files []string
	appendConfDir := func(dir string) int {
		entries, err := env.readDir(dir)
		if err != nil {
			return 0
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".conf") {
				names = append(names, e.Name())
			}
		}
		slices.Sort(names)
		for _, name := range names {
			files = append(files, filepath.Join(dir, name))
		}
		return len(names)
	}
	loadedConfD := 0
	for _, dir := range []string{
		"/var/lib/alsa/conf.d",
		"/usr/etc/alsa/conf.d",
		"/etc/alsa/conf.d",
	} {
		loadedConfD += appendConfDir(dir)
	}
	if loadedConfD == 0 {
		appendConfDir("/usr/share/alsa/alsa.conf.d")
	}
	if _, err := env.stat("/etc/asound.conf"); err == nil {
		files = append(files, "/etc/asound.conf")
	} else {
		files = append(files, "/usr/etc/asound.conf")
	}
	home := strings.TrimSpace(env.getenv("HOME"))
	if home != "" {
		files = append(files, filepath.Join(home, ".asoundrc"))
	}
	if xdg := strings.TrimSpace(env.getenv("XDG_CONFIG_HOME")); xdg != "" {
		files = append(files, filepath.Join(xdg, "alsa", "asoundrc"))
	} else if home != "" {
		files = append(files, filepath.Join(home, ".config", "alsa", "asoundrc"))
	}
	return files
}

func alsaDefaultPCMType(env linuxAudioEnv) string {
	resolved := ""
	for _, path := range alsaConfigFiles(env) {
		data, err := env.readFile(path)
		if err != nil {
			continue
		}
		if t := parseALSADefaultPCMType(string(data)); t != "" {
			resolved = t
		}
	}
	return resolved
}

type alsaToken struct {
	text    string
	quoted  bool
	include bool
}

// parseALSADefaultPCMType parses an ALSA configuration file in both flat
// (pcm.!default { type pipewire }, pcm.!default.type pipewire, pcm.!default "null")
// and nested compound forms (pcm { !default { type null } }) and returns the
// last resolved default PCM plugin type.
func parseALSADefaultPCMType(src string) string {
	tokens := tokenizeALSAConfig(src)
	resolved := ""
	parseALSABlock(tokens, 0, nil, &resolved)
	return resolved
}

func parseALSABlock(tokens []alsaToken, pos int, prefix []string, resolved *string) int {
	for pos < len(tokens) {
		tok := tokens[pos]
		if tok.include {
			// Standalone ALSA include directive (<foo.conf>, <confdir:...>, etc.)
			// does not take a value token; advance without consuming the next key.
			pos++
			continue
		}
		if !tok.quoted {
			switch tok.text {
			case "}":
				return pos + 1
			case "[":
				pos = skipALSABracket(tokens, pos+1, "[", "]")
				continue
			case "{":
				pos = skipALSABracket(tokens, pos+1, "{", "}")
				continue
			case "]", "=":
				pos++
				continue
			}
		}
		keyParts := splitALSAKey(tok)
		pos++
		if pos < len(tokens) && !tokens[pos].quoted && tokens[pos].text == "=" {
			pos++
		}
		if pos >= len(tokens) {
			break
		}
		val := tokens[pos]
		fullPath := make([]string, 0, len(prefix)+len(keyParts))
		fullPath = append(fullPath, prefix...)
		fullPath = append(fullPath, keyParts...)
		if !val.quoted {
			switch val.text {
			case "{":
				pos = parseALSABlock(tokens, pos+1, fullPath, resolved)
				continue
			case "[":
				pos = skipALSABracket(tokens, pos+1, "[", "]")
				continue
			case "}":
				return pos + 1
			}
		}
		if isALSADefaultPCMPath(fullPath) {
			*resolved = strings.ToLower(val.text)
		}
		pos++
	}
	return pos
}

func skipALSABracket(tokens []alsaToken, pos int, open, close string) int {
	depth := 1
	for pos < len(tokens) && depth > 0 {
		if !tokens[pos].quoted {
			if tokens[pos].text == open {
				depth++
			} else if tokens[pos].text == close {
				depth--
			}
		}
		pos++
	}
	return pos
}

func splitALSAKey(tok alsaToken) []string {
	if tok.quoted {
		return []string{tok.text}
	}
	raw := strings.Split(tok.text, ".")
	parts := make([]string, 0, len(raw))
	for _, s := range raw {
		if s != "" {
			parts = append(parts, s)
		}
	}
	return parts
}

func isALSADefaultPCMPath(path []string) bool {
	if len(path) != 2 && len(path) != 3 {
		return false
	}
	if strings.TrimPrefix(path[0], "!") != "pcm" {
		return false
	}
	if strings.TrimPrefix(path[1], "!") != "default" {
		return false
	}
	if len(path) == 3 {
		return strings.TrimPrefix(path[2], "!") == "type"
	}
	return true
}

func tokenizeALSAConfig(src string) []alsaToken {
	var tokens []alsaToken
	n := len(src)
	for i := 0; i < n; {
		c := src[i]
		switch {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' || c == ',':
			i++
		case c == '#':
			for i < n && src[i] != '\n' {
				i++
			}
		case c == '{' || c == '}' || c == '[' || c == ']' || c == '=':
			tokens = append(tokens, alsaToken{text: src[i : i+1]})
			i++
		case c == '<':
			// Matches alsa-lib conf.c: <...> include directives honor backslash
			// escapes (e.g. </tmp/A\>B.conf>) without treating quotes as string
			// delimiters (so apostrophes like </tmp/Bob's Audio.conf> stay inside).
			start := i
			i++
			for i < n && src[i] != '>' {
				if src[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				i++
			}
			if i < n && src[i] == '>' {
				i++
			}
			tokens = append(tokens, alsaToken{text: src[start:i], include: true})
		case c == '"' || c == '\'':
			quote := c
			i++
			var sb strings.Builder
			for i < n && src[i] != quote {
				if src[i] == '\\' && i+1 < n {
					sb.WriteByte(src[i+1])
					i += 2
					continue
				}
				sb.WriteByte(src[i])
				i++
			}
			tokens = append(tokens, alsaToken{text: sb.String(), quoted: true})
			if i < n {
				i++
			}
		default:
			start := i
			for i < n {
				ch := src[i]
				if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' || ch == ';' || ch == ',' || ch == '{' || ch == '}' || ch == '[' || ch == ']' || ch == '=' || ch == '#' || ch == '<' {
					break
				}
				i++
			}
			tokens = append(tokens, alsaToken{text: src[start:i]})
		}
	}
	return tokens
}

type pulseDevice struct{ s uintptr }

func (d *pulseDevice) smoothClock() bool { return true }

func openPulse(ahead time.Duration, rate, perWrite int, layout speakerLayout) (device, error) {
	if layout.height() {
		return openPulseSink("", ahead, rate, perWrite, layout)
	}
	ch := layout.channels()
	pulseLoad.Do(func() {
		lib, err := purego.Dlopen("libpulse-simple.so.0", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			pulseErr = err
			return
		}
		purego.RegisterLibFunc(&paSimpleNew, lib, "pa_simple_new")
		purego.RegisterLibFunc(&paSimpleWrite, lib, "pa_simple_write")
		purego.RegisterLibFunc(&paSimpleLatency, lib, "pa_simple_get_latency")
		purego.RegisterLibFunc(&paSimpleFree, lib, "pa_simple_free")
		purego.RegisterLibFunc(&paStrerror, lib, "pa_strerror")
	})
	if pulseErr != nil {
		return nil, fmt.Errorf("%w: %w", errPulseLoadFailed, pulseErr)
	}
	spec := paSampleSpec{format: paSampleFloat32LE, rate: uint32(rate), channels: uint8(ch)}
	// ahead, asking for more every 10 ms.
	frame := int64(ch * 4)
	attr := paBufferAttr{
		maxLength: ^uint32(0),
		tLength:   uint32(int64(ahead) * int64(rate) / int64(time.Second) * frame),
		preBuf:    ^uint32(0),
		minReq:    uint32(int64(perWrite) * frame),
		fragSize:  ^uint32(0),
	}
	var chmapPtr unsafe.Pointer
	if cm := pulseChannelMap(layout); cm != nil {
		chmapPtr = unsafe.Pointer(cm)
	}
	var code int32
	name := appName()
	s := paSimpleNew(nil, cstr(name), paStreamPlayback, nil, cstr(name), &spec, chmapPtr, unsafe.Pointer(&attr), &code)
	if s == 0 {
		return nil, fmt.Errorf("audio: PulseAudio: %s", paStrerror(code))
	}
	return &pulseDevice{s}, nil
}

func (d *pulseDevice) write(samples []float32) error {
	var code int32
	if paSimpleWrite(d.s, unsafe.Pointer(&samples[0]), uintptr(len(samples)*4), &code) < 0 {
		return fmt.Errorf("audio: PulseAudio: %s", paStrerror(code))
	}
	return nil
}

func (d *pulseDevice) nextWriteTime(_ []float32) (time.Time, error) {
	var code int32
	return pulsePresentation(paSimpleLatency(d.s, &code)), nil
}

func pulsePresentation(us uint64) time.Time {
	if us > uint64(latencyMost.Microseconds()) {
		return time.Now()
	}
	return time.Now().Add(time.Duration(us) * time.Microsecond)
}

func (d *pulseDevice) close() { paSimpleFree(d.s) }

type alsaDevice struct {
	pcm        uintptr
	clockRate  int
	format     pcmFormat
	rate, bits int
	ch         int
	buffer     []byte
}

func (d *alsaDevice) smoothClock() bool { return true }

func loadALSA() error {
	alsaLoad.Do(func() {
		lib, err := purego.Dlopen("libasound.so.2", purego.RTLD_NOW|purego.RTLD_GLOBAL)
		if err != nil {
			alsaErr = err
			return
		}
		purego.RegisterLibFunc(&sndPcmOpen, lib, "snd_pcm_open")
		purego.RegisterLibFunc(&sndPcmSetParams, lib, "snd_pcm_set_params")
		if sym, err := purego.Dlsym(lib, "snd_pcm_set_chmap"); err == nil {
			purego.RegisterFunc(&sndPcmSetChmap, sym)
		}
		purego.RegisterLibFunc(&sndPcmWritei, lib, "snd_pcm_writei")
		purego.RegisterLibFunc(&sndPcmRecover, lib, "snd_pcm_recover")
		purego.RegisterLibFunc(&sndPcmClose, lib, "snd_pcm_close")
		purego.RegisterLibFunc(&sndStrerror, lib, "snd_strerror")
		registerHardware(lib)
	})
	return alsaErr
}
func openALSA(ahead time.Duration, rate int, layout speakerLayout) (device, error) {
	ch := layout.channels()
	if err := loadALSA(); err != nil {
		return nil, err
	}
	var pcm uintptr
	if e := sndPcmOpen(&pcm, cstr("default"), sndPcmStreamPlayback, 0); e < 0 {
		return nil, fmt.Errorf("audio: ALSA: %s", sndStrerror(e))
	}
	if e := sndPcmSetParams(pcm, sndPcmFormatFloatLE, sndPcmAccessRWInterleaved, uint32(ch), uint32(rate), 1, uint32(ahead.Microseconds())); e < 0 {
		sndPcmClose(pcm)
		return nil, fmt.Errorf("audio: ALSA: %s", sndStrerror(e))
	}
	if err := setALSALayout(pcm, layout); err != nil {
		sndPcmClose(pcm)
		return nil, err
	}
	return &alsaDevice{pcm: pcm, ch: ch, clockRate: rate}, nil
}

func (d *alsaDevice) write(samples []float32) error {
	if len(samples) == 0 {
		return nil
	}
	var raw []byte
	if d.format == pcmFloat {
		raw = unsafe.Slice((*byte)(unsafe.Pointer(&samples[0])), len(samples)*4)
	} else {
		d.buffer = d.format.encode(d.buffer, samples)
		raw = d.buffer
	}
	ch := d.ch
	if ch == 0 {
		ch = channels
	}
	width := d.format.width() * ch
	for len(raw) > 0 {
		n := sndPcmWritei(d.pcm, unsafe.Pointer(&raw[0]), uintptr(len(raw)/width))
		if n < 0 {
			// An underrun or a suspend, recovered from by preparing the
			// device again.
			if e := sndPcmRecover(d.pcm, int32(n), 1); e < 0 {
				return fmt.Errorf("audio: ALSA: %s", sndStrerror(e))
			}
			continue
		}
		if n == 0 {
			return errors.New("audio: ALSA made no progress")
		}
		raw = raw[n*width:]
	}
	return nil
}

func (d *alsaDevice) nextWriteTime(_ []float32) (time.Time, error) {
	n, _ := d.holds()
	if d.clockRate <= 0 || n > int64(d.clockRate)*int64(latencyMost/time.Second) {
		return time.Now(), nil
	}
	return time.Now().Add(frames(n, d.clockRate)), nil
}

func (d *alsaDevice) close() { sndPcmClose(d.pcm) }

// restoreDeviceRate does nothing: only macOS sets the device's rate.
func restoreDeviceRate() {}

// outputDevice returns 0: only macOS sets the device's rate, so only there
// is a new device opened again.
func outputDevice() uint32 { return 0 }
