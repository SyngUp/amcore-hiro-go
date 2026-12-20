package spatial

import (
	"bytes"
	"errors"
	"math"
	"runtime"
	"sync"
	"testing"
)

func TestObjectMixSoloMuteAndLFEMute(t *testing.T) {
	t.Parallel()
	var m ObjectMix
	if !m.Audible(0) || !m.Audible(MaxObjects-1) {
		t.Fatal("zero ObjectMix should make all valid objects audible")
	}
	if m.Audible(-1) || m.Audible(MaxObjects) || m.Soloed(-1) || m.Muted(MaxObjects) {
		t.Fatal("out-of-range index must be false")
	}
	m = ObjectMix{SoloMask: 1 << 1, MuteMask: 1 << 2}
	if m.Audible(0) || !m.Audible(1) || m.Audible(2) || !m.Soloed(1) || !m.Muted(2) {
		t.Fatalf("unexpected ObjectMix flags: %+v", m)
	}
	m = ObjectMix{SoloMask: 1 << 1, MuteMask: 1 << 1}
	if m.Audible(1) {
		t.Fatal("mute must override solo")
	}

	// Verify renderer applies ObjectMix to regular objects, LFE, and ramps smoothly.
	r, err := NewRenderer(Surround714, 48000)
	if err != nil {
		t.Fatal(err)
	}
	f := new(Frame)
	f.Metadata = Metadata{LFE: 1, Objects: 2, Updates: 1, Dynamic: 1}
	f.Metadata.Update[0].Object[0] = Object{Active: true, Gain: 1, X: 0.5, Y: 0, Z: 0, Elevation: true}
	f.Metadata.Update[0].Object[1] = Object{Active: true, Gain: 1}
	for i := range Samples {
		f.PCM[0][i] = 0.5
		f.PCM[1][i] = 0.25
	}
	dst := make([]float32, Samples*Surround714.Channels())

	// Warm up both objects active.
	if err := r.Render(f, dst); err != nil {
		t.Fatal(err)
	}
	// Mute LFE (index 1) and verify ramp down to exact silence on channel 3 (LFE).
	r.SetObjectMix(ObjectMix{MuteMask: 1 << 1})
	if err := r.Render(f, dst); err != nil {
		t.Fatal(err)
	}
	ch := Surround714.Channels()
	if dst[0*ch+3] <= 0 || dst[poseRampSamples*ch+3] != 0 || dst[(Samples-1)*ch+3] != 0 {
		t.Fatalf("expected smooth LFE mute ramp: start=%g afterRamp=%g end=%g",
			dst[0*ch+3], dst[poseRampSamples*ch+3], dst[(Samples-1)*ch+3])
	}
	// Regular center object (index 0 -> channel 2) remains audible.
	if abs(dst[(Samples-1)*ch+2]-0.5) > 1e-5 {
		t.Fatalf("center channel altered by LFE mute: %g", dst[(Samples-1)*ch+2])
	}

	// Solo index 1 while muted => total silence after ramp.
	r.SetObjectMix(ObjectMix{SoloMask: 1 << 1, MuteMask: 1 << 1})
	if err := r.Render(f, dst); err != nil {
		t.Fatal(err)
	}
	for i := poseRampSamples; i < Samples; i++ {
		for c := range ch {
			if dst[i*ch+c] != 0 {
				t.Fatalf("expected silence after ramp at sample %d ch %d, got %g", i, c, dst[i*ch+c])
			}
		}
	}
}

func TestTuningValidationAndIdentity(t *testing.T) {
	t.Parallel()
	// Reject NaN/Inf across all fields.
	for _, bad := range []Tuning{
		{Offset: [3]float32{float32(math.NaN()), 0, 0}},
		{Offset: [3]float32{0, float32(math.Inf(1)), 0}},
		{Offset: [3]float32{0, 0, float32(math.Inf(-1))}},
		{HeightScale: float32(math.NaN())},
		{Focus: float32(math.Inf(1))},
	} {
		if _, err := bad.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("Validate(%+v) = %v, want ErrInvalid", bad, err)
		}
	}

	// Normalize zero HeightScale to 1 and clamp out-of-range values.
	got, err := (Tuning{
		Offset:      [3]float32{-9, 9, 4},
		HeightScale: 0,
		Focus:       2,
	}).Validate()
	if err != nil {
		t.Fatal(err)
	}
	if got.Offset != [3]float32{-2.5, 2.5, 1} || got.HeightScale != 1 || got.Focus != 1 {
		t.Fatalf("clamped Tuning = %+v", got)
	}
	got, err = (Tuning{HeightScale: 0.1, Focus: -0.5}).Validate()
	if err != nil || got.HeightScale != 0.5 || got.Focus != 0 {
		t.Fatalf("low clamped Tuning = %+v err=%v", got, err)
	}

	// Default tuning is bit-for-bit identical to untouched renderer.
	f := pointFrame(0.3, 0.2, 0.4)
	f.PCM[0][0] = 0.8
	rA, _ := NewRenderer(Surround714, 48000)
	rB, _ := NewRenderer(Surround714, 48000)
	if err := rB.SetTuning(Tuning{}); err != nil {
		t.Fatal(err)
	}
	a := make([]float32, Samples*Surround714.Channels())
	b := make([]float32, Samples*Surround714.Channels())
	_ = rA.Render(f, a)
	_ = rB.Render(f, b)
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("identity tuning diverged at %d: %g vs %g", i, a[i], b[i])
		}
	}
}

func TestTuningHeightScaleFocusAnd6DoFOffset(t *testing.T) {
	t.Parallel()
	r, _ := NewRenderer(Surround714, 48000)

	// HeightScale increases top speaker energy for an elevated object.
	elevated := Object{Active: true, Gain: 1, X: 0, Y: 0, Z: 0.35, Elevation: true}
	meta := Metadata{LFE: -1, Objects: 1, Updates: 1, Dynamic: 1}
	_ = r.SetTuning(Tuning{HeightScale: 1})
	r.tuningState = r.Tuning()
	g1 := r.pan(&meta, 0, elevated)
	_ = r.SetTuning(Tuning{HeightScale: 2.5})
	r.tuningState = r.Tuning()
	g2 := r.pan(&meta, 0, elevated)
	if g2[8] <= g1[8] {
		t.Fatalf("expected HeightScale 2.5 to boost Tfl gain: %g vs %g", g2[8], g1[8])
	}

	// Focus=1 yields ~+21 dB front-to-rear gain ratio.
	frontObj := Object{Active: true, Gain: 1, X: 0.5, Y: 0, Z: 0, Elevation: true}
	backObj := Object{Active: true, Gain: 1, X: 0.5, Y: 1, Z: 0, Elevation: true}
	_ = r.SetTuning(Tuning{Focus: 1})
	r.tuningState = r.Tuning()
	gf := r.pan(&meta, 0, frontObj)
	gb := r.pan(&meta, 0, backObj)
	power := func(g gains) float64 {
		var s float64
		for _, v := range g {
			s += float64(v) * float64(v)
		}
		return math.Sqrt(s)
	}
	ratioDB := 20 * math.Log10(power(gf)/power(gb))
	if ratioDB < 20.5 || ratioDB > 21.5 {
		t.Fatalf("Focus=1 front/rear ratio = %.2f dB, want ~21.0 dB", ratioDB)
	}

	// 6DoF Offset moving listener past a front object moves energy to rear speakers.
	_ = r.SetTuning(Tuning{Offset: [3]float32{0, 1.5, 0}})
	r.tuningState = r.Tuning()
	gMoved := r.pan(&meta, 0, frontObj)
	if gMoved[2] != 0 || gMoved[4]+gMoved[5] <= 0.5 {
		t.Fatalf("expected front object behind listener after Y offset +1.5, got %v", gMoved)
	}
	// Moving slightly closer boosts gain up to the 2.0x clamp.
	_ = r.SetTuning(Tuning{Offset: [3]float32{0, 0.8, 0}})
	r.tuningState = r.Tuning()
	gClose := r.pan(&meta, 0, frontObj)
	if math.Abs(power(gClose)-2.0) > 1e-4 {
		t.Fatalf("expected clamped inverse-distance gain 2.0, got %g", power(gClose))
	}
}

func TestLiveSetBinauralOptionsHotSwapAndZeroAlloc(t *testing.T) {
	r, err := NewRendererWithOptions(Binaural, 48000, BinauralOptions{Head: "D2", Room: RoomDry, Dynamics: false})
	if err != nil {
		t.Fatal(err)
	}
	if r.Latency() != earDelay {
		t.Fatalf("initial dry latency = %d, want %d", r.Latency(), earDelay)
	}
	f := pointFrame(0.3, 0.1, 0)
	for i := range Samples {
		f.PCM[0][i] = 0.25 * float32(math.Sin(2*math.Pi*440*float64(i)/48000))
	}
	dst := make([]float32, Samples*2)
	checkFinite := func(label string) {
		t.Helper()
		for i, v := range dst {
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				t.Fatalf("%s produced non-finite sample at %d", label, i)
			}
		}
	}

	if err := r.Render(f, dst); err != nil {
		t.Fatal(err)
	}
	// Hot-swap Room Dry -> Near -> Mid -> Far -> Dry.
	for _, mode := range []BinauralRoom{RoomNear, RoomMid, RoomFar, RoomDry} {
		if err := r.SetBinauralOptions(BinauralOptions{Head: "D1", Room: mode, Dynamics: false}); err != nil {
			t.Fatalf("SetBinauralOptions(room=%q): %v", mode, err)
		}
		if err := r.Render(f, dst); err != nil {
			t.Fatal(err)
		}
		checkFinite("room-" + string(mode))
	}
	got := r.BinauralOptions()
	if got.Head != "D1" || got.Room != RoomDry || got.Dynamics {
		t.Fatalf("BinauralOptions = %+v, want D1/dry/false", got)
	}

	// Enable Dynamics live: latency steps to earDelay+dynLookahead once Render
	// activates the lookahead limiter, and stays constant when toggled off.
	if err := r.SetBinauralOptions(BinauralOptions{Head: "H12", Room: RoomMid, Dynamics: true}); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if err := r.Render(f, dst); err != nil {
			t.Fatal(err)
		}
		checkFinite("dyn-on")
	}
	if r.Latency() != earDelay+dynLookahead {
		t.Fatalf("latency after enabling dynamics = %d, want %d", r.Latency(), earDelay+dynLookahead)
	}
	var rmsOn float64
	for _, v := range dst {
		rmsOn += float64(v) * float64(v)
	}
	rmsOn = math.Sqrt(rmsOn / float64(len(dst)))

	if err := r.SetBinauralOptions(BinauralOptions{Head: "H12", Room: RoomMid, Dynamics: false}); err != nil {
		t.Fatal(err)
	}
	if r.Latency() != earDelay+dynLookahead {
		t.Fatalf("latency must stay constant after disabling dynamics: got %d, want %d", r.Latency(), earDelay+dynLookahead)
	}
	for range 3 {
		if err := r.Render(f, dst); err != nil {
			t.Fatal(err)
		}
		checkFinite("dyn-off")
	}
	var rmsOff float64
	for _, v := range dst {
		rmsOff += float64(v) * float64(v)
	}
	rmsOff = math.Sqrt(rmsOff / float64(len(dst)))
	gainDB := 20 * math.Log10(rmsOn/rmsOff)
	if gainDB < 2.8 || gainDB > 4.2 {
		t.Fatalf("live dynamics toggle gain delta = %.2f dB, want ~+3.5 dB", gainDB)
	}

	// Zero steady-state allocations after hot-swap.
	if n := testing.AllocsPerRun(20, func() {
		if err := r.Render(f, dst); err != nil {
			t.Fatal(err)
		}
	}); n != 0 {
		t.Fatalf("Render allocated %g times/frame after hot-swap, want 0", n)
	}
}

func TestStreamSceneTelemetryAlignmentAndZeroAlloc(t *testing.T) {
	const prime, padding = 2160, 812
	data := ToneMP4(t, prime, padding)
	s, err := OpenMP4WithOptions(bytes.NewReader(data), Binaural, BinauralOptions{Head: "D2"})
	if err != nil {
		t.Fatal(err)
	}
	// Disabled telemetry yields no snapshots.
	buf := make([]float32, Samples*2)
	if _, err := s.Read(buf); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.SceneAt(0); ok {
		t.Fatal("expected no scene snapshot when telemetry is disabled")
	}
	// Telemetry capture + ring push itself must perform zero heap allocations.
	sampleFrame := pointFrame(0.3, 0.2, 0.1)
	sampleFrame.PCM[0][0] = 0.5
	if n := testing.AllocsPerRun(50, func() {
		snap := captureSceneSnapshot(sampleFrame, 0, 48000, Binaural, Orientation{}, Tuning{HeightScale: 1}, ObjectMix{}, BinauralOptions{Head: "D2"}, [maxSpeakers]float32{})
		s.pushScene(snap)
	}); n != 0 {
		t.Fatalf("captureSceneSnapshot + pushScene allocated %g times, want 0", n)
	}
	s.clearScenes()
	allocsOff := testing.AllocsPerRun(5, func() {
		if err := s.fill(); err != nil {
			t.Fatal(err)
		}
	})

	// Re-open with telemetry enabled and verify exact frame alignment + RMS/Peak.
	s2, err := OpenMP4WithOptions(bytes.NewReader(data), Binaural, BinauralOptions{Head: "D2"})
	if err != nil {
		t.Fatal(err)
	}
	s2.SetTelemetry(true)
	if err := s2.SetOrientation(Orientation{Yaw: 25, Pitch: -5, Roll: 2}); err != nil {
		t.Fatal(err)
	}
	if err := s2.SetTuning(Tuning{HeightScale: 1.5, Focus: 0.4}); err != nil {
		t.Fatal(err)
	}
	s2.SetObjectMix(ObjectMix{SoloMask: 1 << 0})
	if err := s2.SetPosition(0); err != nil {
		t.Fatal(err)
	}
	// Read several units so frame 0..4*Samples are rendered.
	for range 5 {
		if _, err := s2.Read(buf); err != nil {
			t.Fatal(err)
		}
	}
	// Unit sequence matching presentation frame 3*Samples: raw unit starts at (prime + 3*Samples)/Samples.
	snap0, ok := s2.SceneAt(0)
	if !ok {
		t.Fatal("missing scene snapshot at frame 0")
	}
	if !(snap0.Frame <= 0 && 0 < snap0.Frame+Samples) {
		t.Fatalf("snapshot at frame 0 does not cover 0: Frame=%d", snap0.Frame)
	}
	snap3, ok := s2.SceneAt(3 * Samples)
	if !ok {
		t.Fatal("missing scene snapshot at frame 3*Samples")
	}
	if !(snap3.Frame <= 3*Samples && 3*Samples < snap3.Frame+Samples) {
		t.Fatalf("snapshot at frame 3*Samples does not cover it: Frame=%d", snap3.Frame)
	}
	if snap3.Sequence <= snap0.Sequence {
		t.Fatalf("expected increasing sequence: seq0=%d seq3=%d", snap0.Sequence, snap3.Sequence)
	}
	if snap3.Orientation.Yaw != 25 || snap3.Tuning.HeightScale != 1.5 || !snap3.Object[0].Soloed || !snap3.Object[0].Audible {
		t.Fatalf("snapshot metadata mismatch: %+v obj0=%+v", snap3, snap3.Object[0])
	}
	if snap3.Object[0].RMS <= 0 || snap3.Object[0].Peak < snap3.Object[0].RMS {
		t.Fatalf("unexpected RMS/Peak on active object: rms=%g peak=%g", snap3.Object[0].RMS, snap3.Object[0].Peak)
	}
	var maxSpeakerRMS float32
	for _, rms := range snap3.SpeakerRMS {
		if rms > maxSpeakerRMS {
			maxSpeakerRMS = rms
		}
	}
	if maxSpeakerRMS <= 0 {
		t.Fatalf("expected non-zero SpeakerRMS on active rendered frame, got %v", snap3.SpeakerRMS)
	}
	allocsOn := testing.AllocsPerRun(5, func() {
		if err := s2.fill(); err != nil {
			t.Fatal(err)
		}
	})
	if allocsOn > allocsOff {
		t.Fatalf("telemetry added allocations in fill(): off=%g on=%g", allocsOff, allocsOn)
	}
}

func TestStreamConcurrentInteractiveRace(t *testing.T) {
	data := ToneMP4(t, 0, 0)
	s, err := OpenMP4(bytes.NewReader(data), Binaural)
	if err != nil {
		t.Fatal(err)
	}
	s.SetTelemetry(true)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		heads := []string{"D2", "D1", "H3", "H12"}
		rooms := []BinauralRoom{RoomDry, RoomNear, RoomMid, RoomFar}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			s.SetObjectMix(ObjectMix{SoloMask: uint16(i % 2)})
			_ = s.SetTuning(Tuning{HeightScale: 1 + float32(i%3)*0.5, Focus: float32(i%4) * 0.25})
			_ = s.SetBinauralOptions(BinauralOptions{Head: heads[i%len(heads)], Room: rooms[i%len(rooms)], Dynamics: i%2 == 0})
			_ = s.BinauralOptions()
			_ = s.SetOrientation(Orientation{Yaw: float64(i%90 - 45)})
			_, _ = s.SceneAt(int64(i%10) * Samples)
			runtime.Gosched()
		}
	}()
	buf := make([]float32, Samples*2)
	for range 20 {
		if _, err := s.Read(buf); err != nil {
			close(stop)
			wg.Wait()
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
}

func TestCaptureSceneSnapshotElevationAndUpdateTiming(t *testing.T) {
	f := &Frame{
		Metadata: Metadata{
			Objects: 2,
			Dynamic: 2,
			LFE:     -1,
			Updates: 2,
		},
	}
	// Update 0 is active inside this unit (Start=0), with Elevation=false and non-zero Z.
	f.Metadata.Update[0] = Update{
		Start: 0,
		Object: [MaxObjects]Object{
			{Active: true, Gain: 1, X: 0.25, Y: 0.25, Z: 0.8, Elevation: false},
			{Active: true, Gain: 1, X: 0.75, Y: 0.25, Z: 0.6, Elevation: true},
		},
	}
	// Update 1 is deferred past Samples (e.g. 2048 samples ahead) with a different X.
	f.Metadata.Update[1] = Update{
		Start: Samples + 512,
		Object: [MaxObjects]Object{
			{Active: true, Gain: 1, X: 1.0, Y: 0.5, Z: 0.8, Elevation: false},
			{Active: true, Gain: 1, X: 0.0, Y: 0.5, Z: 0.6, Elevation: true},
		},
	}
	snap := captureSceneSnapshot(f, 0, 48000, Binaural, Orientation{}, Tuning{HeightScale: 2}, ObjectMix{}, BinauralOptions{Head: "D2"}, [maxSpeakers]float32{})
	// Non-elevation object must project to Z=0 matching Renderer.pan.
	if snap.Object[0].Z != 0 {
		t.Fatalf("non-elevation object Z = %g, want 0", snap.Object[0].Z)
	}
	// Deferred update past Samples must not override the in-unit update position.
	if math.Abs(float64(snap.Object[0].X-(-0.5))) > 1e-4 {
		t.Fatalf("object 0 X = %g, want -0.5 from in-unit update 0", snap.Object[0].X)
	}
	// Elevation=true object keeps scaled Z clamped to [-1, 1].
	if snap.Object[1].Z != 1.0 {
		t.Fatalf("elevated object Z = %g, want 1.0", snap.Object[1].Z)
	}
}

func TestStreamWarmSceneRingImmediateOnTelemetryEnable(t *testing.T) {
	data := ToneMP4(t, 0, 0)
	s, err := OpenMP4WithOptions(bytes.NewReader(data), Binaural, BinauralOptions{Head: "D2"})
	if err != nil {
		t.Fatal(err)
	}
	// Telemetry starts disabled; SceneAt must report false while playback decodes ahead.
	buf := make([]float32, Samples*2)
	for range 4 {
		if _, err := s.Read(buf); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := s.SceneAt(2 * Samples); ok {
		t.Fatal("SceneAt succeeded while telemetry disabled")
	}
	// Enabling telemetry must immediately serve the already-buffered heard frame
	// without waiting for another Read/fill cycle.
	s.SetTelemetry(true)
	snap, ok := s.SceneAt(2 * Samples)
	if !ok {
		t.Fatal("expected immediate warm snapshot upon enabling telemetry")
	}
	if !(snap.Frame <= 2*Samples && 2*Samples < snap.Frame+Samples) {
		t.Fatalf("warm snapshot Frame=%d does not cover %d", snap.Frame, 2*Samples)
	}
	if snap.Object[0].RMS <= 0 {
		t.Fatalf("expected non-zero object RMS from warm snapshot, got %g", snap.Object[0].RMS)
	}
	// Toggling off and back on must retain the warm ring.
	s.SetTelemetry(false)
	if _, ok := s.SceneAt(2 * Samples); ok {
		t.Fatal("SceneAt succeeded after disabling telemetry")
	}
	s.SetTelemetry(true)
	if _, ok := s.SceneAt(2 * Samples); !ok {
		t.Fatal("warm ring was cleared by SetTelemetry(false)")
	}
	// Far out-of-range queries must never fabricate a stale snapshot.
	if _, ok := s.SceneAt(1_000_000_000); ok {
		t.Fatal("SceneAt succeeded for far out-of-range frame")
	}
}
