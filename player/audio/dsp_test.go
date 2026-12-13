package audio

import (
	"math"
	"testing"
)

func TestPeakingEQResponseAndChannelIsolation(t *testing.T) {
	eq := Equalizer{PreampDB: -3, Bands: []EQBand{{Frequency: 1000, Q: 1, GainDB: 9}}}
	p, err := eq.NewProcessor()
	if err != nil {
		t.Fatal(err)
	}
	eq.Bands[0].GainDB = -9 // an existing processor must keep its own settings
	for _, rate := range []int{48000, 96000, 44100} {
		buf := make([]float32, rate*2)
		for i := range rate {
			buf[2*i] = float32(.1 * math.Sin(2*math.Pi*1000*float64(i)/float64(rate)))
		}
		p.Process(buf, rate)
		var power float64
		for i := rate / 2; i < rate; i++ {
			if buf[2*i+1] != 0 {
				t.Fatal("filter leaked into right channel")
			}
			v := float64(buf[2*i])
			power += v * v
		}
		db := 10 * math.Log10(power*4/float64(rate)/.01)
		if math.Abs(db-6) > .01 {
			t.Fatalf("%d Hz: %.4f dB, want +6", rate, db)
		}
		p.Reset()
		clear(buf)
		p.Process(buf, rate)
		for _, v := range buf {
			if v != 0 {
				t.Fatal("filter retained samples after reset")
			}
		}
	}
}

func TestDSPRunsBeforeMixAndCanBeBypassed(t *testing.T) {
	setup(t)
	p, q := constantTrack(defaultRate, 4096, .25), constantTrack(defaultRate, 4096, .125)
	eq, err := (Equalizer{PreampDB: 20 * math.Log10(.5)}).NewProcessor()
	if err != nil {
		t.Fatal(err)
	}
	p.SetProcessor(eq)
	p.Play()
	q.Play()
	for _, v := range render(1024) {
		if !near(v, .25) {
			t.Fatalf("mixed %v", v)
		}
	}
	p.SetProcessor(nil)
	for _, v := range render(1024) {
		if v != .375 {
			t.Fatalf("bypassed %v", v)
		}
	}
}

func TestEQRejectsInvalidSettings(t *testing.T) {
	for _, eq := range []Equalizer{
		{PreampDB: math.NaN()},
		{Bands: []EQBand{{Frequency: 1000, Q: 0, GainDB: 3}}},
		{Bands: []EQBand{{Frequency: 500, Q: 1, GainDB: math.Inf(1)}}},
		{Bands: make([]EQBand, 33)},
	} {
		if _, err := eq.NewProcessor(); err == nil {
			t.Fatal("invalid equalizer accepted")
		}
	}
}
