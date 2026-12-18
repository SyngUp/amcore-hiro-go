package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"

	"github.com/SyngUp/amcore-hiro-go/eac3"
	"github.com/SyngUp/amcore-hiro-go/player"
	"github.com/SyngUp/amcore-hiro-go/player/spatial"
)

// These commands operate only on local, already playable MP4s. They never
// open an SDK session, a playback cache or an audio device.
func localSpatial(ctx context.Context, command string, args []string, out io.Writer) error {
	fs := flag.NewFlagSet(command, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var dst, layout, head, room string
	var positions, dynamics bool
	if command == "render" {
		fs.StringVar(&layout, "layout", string(spatial.Binaural), "output layout")
		fs.StringVar(&dst, "out", "", "new WAV file")
		fs.StringVar(&head, "head", "", "SADIE II binaural head model")
		fs.StringVar(&room, "room", "", "binaural room externalization")
		fs.BoolVar(&dynamics, "dynamics", false, "binaural loudness makeup and true-peak limiter")
	} else {
		fs.BoolVar(&positions, "positions", false, "one JSON record per OAMD update")
	}
	var path string
	err := fs.Parse(args)
	if err == nil && fs.NArg() > 0 {
		path = fs.Arg(0)
		err = fs.Parse(fs.Args()[1:])
	}
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	l := spatial.Layout(layout)
	if err != nil || path == "" || fs.NArg() != 0 || command == "render" && (dst == "" || l.Channels() == 0) {
		return errUsage
	}
	var binauralOpts spatial.BinauralOptions
	if command == "render" {
		var hasBinauralFlag bool
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "head" || f.Name == "room" || f.Name == "dynamics" {
				hasBinauralFlag = true
			}
		})
		if hasBinauralFlag && l != spatial.Binaural {
			return errUsage
		}
		if l == spatial.Binaural {
			var verr error
			binauralOpts, verr = spatial.BinauralOptions{
				Head:     head,
				Room:     spatial.BinauralRoom(room),
				Dynamics: dynamics,
			}.Validate()
			if verr != nil {
				return errUsage
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	enc := json.NewEncoder(out)
	if command == "inspect" {
		return inspect(ctx, f, enc, positions)
	}
	s, err := spatial.OpenMP4WithOptions(f, l, binauralOpts)
	if err != nil {
		return err
	}
	w, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, err := s.WriteWAV(ctx, w)
	if err = errors.Join(err, w.Close()); err != nil {
		return errors.Join(err, os.Remove(dst))
	}
	type renderSummary struct {
		Layout      spatial.Layout
		Speakers    []string
		SampleRate  int
		Frames      int64
		ChannelMask uint32
		Head        string               `json:",omitempty"`
		Room        spatial.BinauralRoom `json:",omitempty"`
		Dynamics    bool                 `json:",omitempty"`
	}
	summary := renderSummary{
		Layout:      l,
		Speakers:    l.Speakers(),
		SampleRate:  s.SampleRate(),
		Frames:      n,
		ChannelMask: s.ChannelMask(),
	}
	if l == spatial.Binaural {
		summary.Head = binauralOpts.Head
		summary.Room = binauralOpts.Room
		summary.Dynamics = binauralOpts.Dynamics
	}
	return enc.Encode(summary)
}

type spatialSummary struct {
	SampleRate, CoreChannels                      int
	Priming, Frames                               int64
	ComplexityIndex                               uint8
	AccessUnits, Updates, SequenceBreaks          int
	Downmix, Objects, Dynamic, Bands              map[int]int
	FineRows, SparseRows, SteepRows, TwoPointRows int
	MinClipGain, MaxClipGain                      float32
	MissingCodecData, ReservedWarp                int
}

type position struct {
	Bed           string `json:",omitempty"`
	Active        bool
	X, Y, Z, Gain float32
}

type movement struct {
	Sample         int64 // untrimmed access-unit time less edit-list priming
	Ramp, Sequence int
	Objects        []position
}

func inspect(ctx context.Context, f io.ReadSeeker, enc *json.Encoder, positions bool) error {
	d, err := eac3.OpenMP4(f, eac3.MP4Options{})
	if err != nil {
		return err
	}
	d.Decoder().SetDecodeDependent(true)
	summary := spatialSummary{
		SampleRate: d.SampleRate(), CoreChannels: d.Channels(), Priming: d.Priming(),
		ComplexityIndex: d.Config().JOCComplexityIndex,
		Downmix:         make(map[int]int), Objects: make(map[int]int), Dynamic: make(map[int]int), Bands: make(map[int]int),
	}
	at := -d.Priming()
	var sequence int
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, n, err := d.NextAccessUnit()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		m, err := spatial.ParseMetadata(d.Decoder().AuxData())
		if err != nil {
			return err
		}
		if summary.AccessUnits == 0 {
			summary.MinClipGain = m.ClipGain
			summary.CoreChannels = m.Inputs
			if m.LFE >= 0 {
				summary.CoreChannels++
			}
		} else if m.Sequence != sequence%1023+1 {
			// A zero restarts the sequence. The normal wrap is 1023 to 1.
			summary.SequenceBreaks++
		}
		sequence = m.Sequence
		summary.MinClipGain = min(summary.MinClipGain, m.ClipGain)
		summary.MaxClipGain = max(summary.MaxClipGain, m.ClipGain)
		summary.AccessUnits++
		summary.Updates += m.Updates
		summary.Downmix[m.Downmix]++
		summary.Objects[m.Objects]++
		summary.Dynamic[m.Dynamic]++
		if m.MissingCodecData {
			summary.MissingCodecData++
		}
		if m.Trim.Warp > 1 {
			summary.ReservedWarp++
		}
		for _, row := range m.Row[:m.Rows] {
			if row.Points != 0 {
				summary.Bands[row.Bands]++
			}
			if row.Fine {
				summary.FineRows++
			}
			if row.Steep {
				summary.SteepRows++
			}
			if row.Points == 2 {
				summary.TwoPointRows++
			}
			if row.Sparse {
				summary.SparseRows++
			}
		}
		if positions {
			for _, u := range m.Update[:m.Updates] {
				var slots [spatial.MaxObjects]position
				for j, o := range u.Object[:m.Objects] {
					slots[j] = position{m.Bed[j], o.Active, o.X, o.Y, o.Z, o.Gain}
				}
				if err := enc.Encode(movement{at + int64(u.Start), u.Ramp, m.Sequence, slots[:m.Objects]}); err != nil {
					return err
				}
			}
		}
		at += int64(n)
	}
	if positions {
		return nil
	}
	summary.Frames = d.Len()
	return enc.Encode(summary)
}

func writeSpatialPath(out io.Writer, path player.SignalPath) error {
	d, device := path.Decoded, path.Output
	if d.Spatial == "" {
		_, err := fmt.Fprintf(out, "No local JOC render. Playing %d-channel audio.\n", d.Channels)
		return err
	}
	suffix := ""
	if device.Channels == 2 && d.Channels > 2 {
		suffix = " (stereo fallback)"
	}
	_, err := fmt.Fprintf(out, "Local JOC %s, %d Hz, %d channels. Output %d channels, mask %#x%s.\n", d.Spatial, d.SampleRate, d.Channels, device.Channels, device.ChannelMask, suffix)
	return err
}
