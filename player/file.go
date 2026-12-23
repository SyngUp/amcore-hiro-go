package player

import (
	"context"
	"errors"
	"os"

	"github.com/SyngUp/amcore-hiro-go/mp4"
)

// FileRequest names an existing, unencrypted M4A or FLAC audio file. Key and
// TrackID have the same meaning as for a streamed track. Path stays out of
// events.
type FileRequest struct {
	Path    string
	TrackID string
	Key     string
}

// OpenFile prepares local MP4 or FLAC audio, including files saved
// by the download package. It shares the streaming decoder, trim, seek, DSP
// and transition path, without an HTTP server or a duplicate cache entry. Use
// only trusted paths chosen by the application. OpenTrack never treats URLs as
// files.
func (e *Engine) OpenFile(ctx context.Context, file FileRequest) (*TrackHandle, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	e.mu.Lock()
	measure, closed := e.spectrum, e.closed
	e.mu.Unlock()
	if closed {
		return nil, context.Canceled
	}
	info, err := os.Stat(file.Path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return nil, errors.New("player: expected a non-empty audio file")
	}
	f, err := os.Open(file.Path)
	if err != nil {
		return nil, err
	}
	openedInfo, err := f.Stat()
	if err != nil || !os.SameFile(info, openedInfo) || info.Size() != openedInfo.Size() {
		f.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrStreamChanged
	}
	var magic [10]byte
	var st *StreamInfo
	if n, _ := f.ReadAt(magic[:], 0); n >= 4 && string(magic[:4]) == "fLaC" {
		st, err = probeFLAC(f, info.Size())
		if err != nil {
			f.Close()
			return nil, err
		}
	} else if n >= 4 && isMP3Header(magic[:n]) {
		st, err = probeMP3(f, info.Size())
		if err != nil {
			f.Close()
			return nil, err
		}
	} else {
		loudness, _ := mp4.ReadLoudnessAt(f, info.Size())
		st = LoudnessInfo(&loudness)
		st.Type, st.Size = "m4a", info.Size()
	}
	req := TrackRequest{TrackID: file.TrackID, Key: file.Key}
	h, err := e.decodeTrack(ctx, req, opened(f, info.Size()), st, measure)
	if err != nil {
		return nil, err
	}
	st.Codec, st.SampleRate, st.BitDepth = h.source.Codec, h.source.SampleRate, h.source.BitDepth
	return h, nil
}
