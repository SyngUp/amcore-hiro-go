package player

import (
	"context"
	"errors"
	"os"

	"github.com/SyngUp/amcore-hiro-go/mp4"
)

// FileRequest names an existing, unencrypted MP4 audio file. Key and TrackID
// have the same meaning as for a streamed track. Path stays out of events.
type FileRequest struct {
	Path    string
	TrackID string
	Key     string
}

// OpenFile prepares local M4A audio, including files saved by the download
// package. It shares the streaming decoder, trim, seek, DSP and transition
// path, without an HTTP server or a duplicate cache entry. Use only trusted
// paths chosen by the application. OpenTrack never treats URLs as files.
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
	loudness, _ := mp4.ReadLoudnessAt(f, info.Size())
	st := LoudnessInfo(&loudness)
	st.Type, st.Size = "m4a", info.Size()
	req := TrackRequest{TrackID: file.TrackID, Key: file.Key}
	h, err := e.decodeTrack(ctx, req, opened(f, info.Size()), st, measure)
	if err != nil {
		return nil, err
	}
	st.Codec, st.SampleRate, st.BitDepth = h.source.Codec, h.source.SampleRate, h.source.BitDepth
	return h, nil
}
