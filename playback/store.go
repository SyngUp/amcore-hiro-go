package playback

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

const (
	audioCacheFor   = 7 * 24 * time.Hour
	noAudioCacheFor = 7 * 24 * time.Hour
	stateFileName   = "playback.json"
)

func (r *Resolver) loadState() {
	if r.cacheDir == "" {
		return
	}
	path := filepath.Join(r.cacheDir, stateFileName)
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			r.cacheErr = err
		}
		return
	}
	var st state
	if err := json.Unmarshal(raw, &st); err != nil {
		r.cacheErr = err
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UnixMilli()
	if st.Audio != nil {
		for id, a := range st.Audio {
			if now-a.At < audioCacheFor.Milliseconds() {
				r.state.Audio[id] = a
			}
		}
	}
	if st.NoAudio != nil {
		for key, at := range st.NoAudio {
			if now-at < noAudioCacheFor.Milliseconds() {
				r.state.NoAudio[key] = at
			}
		}
	}
}

// CacheError reports the most recent disk cache failure. A successful save
// clears it. A cache failure never prevents playback.
func (r *Resolver) CacheError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.cacheErr
}

func (r *Resolver) saveStateLocked() {
	if !r.closed {
		r.cacheErr = r.persistLocked()
	}
}

func (r *Resolver) persistLocked() error {
	if r.cacheDir == "" {
		return nil
	}
	raw, err := json.Marshal(r.state)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(r.cacheDir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(r.cacheDir, ".playback-*.part")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(raw)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(r.cacheDir, stateFileName))
}

type audioInfo struct {
	lossless bool
	hiRes    bool
	atmos    bool
	master   string
}

func (r *Resolver) cachedAudio(id string) (audioInfo, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a, ok := r.state.Audio[id]
	if !ok || time.Now().UnixMilli()-a.At >= audioCacheFor.Milliseconds() {
		return audioInfo{}, false
	}
	return audioInfo{lossless: a.Lossless, hiRes: a.HiRes, atmos: a.Atmos, master: a.Master}, true
}

func (r *Resolver) rememberAudio(id string, a audioInfo) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UnixMilli()
	if prev, ok := r.state.Audio[id]; ok && now-prev.At < audioCacheFor.Milliseconds() {
		if a.master == "" && prev.Master != "" {
			a.master = prev.Master
		}
		if prev.Lossless == a.lossless && prev.HiRes == a.hiRes && prev.Atmos == a.atmos && prev.Master == a.master && now-prev.At < int64(24*time.Hour/time.Millisecond) {
			return
		}
	}
	r.state.Audio[id] = audioEntry{
		Lossless: a.lossless,
		HiRes:    a.hiRes,
		Atmos:    a.atmos,
		Master:   a.master,
		At:       now,
	}
	r.saveStateLocked()
}

func negativeKey(id, quality string) string { return id + "/" + quality }

func (r *Resolver) noAudioKnown(id, quality string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	at, ok := r.state.NoAudio[negativeKey(id, quality)]
	return ok && time.Now().UnixMilli()-at < noAudioCacheFor.Milliseconds()
}

func (r *Resolver) rememberNoAudio(id, quality string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.state.NoAudio[negativeKey(id, quality)] = time.Now().UnixMilli()
	r.saveStateLocked()
}
