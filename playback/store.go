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
			if a = a.active(now); a.TraitsKnown || a.MasterKnown {
				if a.At > now {
					a.At = now
				}
				if a.MasterAt > now {
					a.MasterAt = now
				}
				observeAudioStamp(max(a.At, a.MasterAt))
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
	traitsKnown bool
	lossless    bool
	hiRes       bool
	atmos       bool
	masterKnown bool
	master      string
}

func (a *audioInfo) apply(h AudioHints) {
	if h.TraitsKnown {
		a.traitsKnown = true
		a.lossless, a.hiRes, a.atmos = false, false, false
		for _, trait := range h.Traits {
			switch trait {
			case "lossless":
				a.lossless = true
			case "hi-res-lossless":
				a.hiRes, a.lossless = true, true
			case "atmos":
				a.atmos = true
			}
		}
	}
	if h.MasterKnown {
		a.masterKnown, a.master = true, sanitizeMasterURL(h.MasterURL)
	}
}

// Old files have one timestamp and no presence flags. Only positive traits
// prove that the old writer saw a list. A URL proves nothing about traits.
func (a audioEntry) active(now int64) audioEntry {
	a.TraitsKnown = a.TraitsKnown || a.Lossless || a.HiRes || a.Atmos
	if a.MasterAt == 0 {
		a.MasterAt = a.At
	}
	a.MasterKnown = a.MasterKnown || a.Master != ""
	if now-a.At >= audioCacheFor.Milliseconds() {
		a.TraitsKnown, a.Lossless, a.HiRes, a.Atmos = false, false, false, false
	}
	if now-a.MasterAt >= audioCacheFor.Milliseconds() {
		a.MasterKnown, a.Master = false, ""
	}
	return a
}

// The bool reports traits presence only. A master may exist independently.
func (r *Resolver) cachedAudio(id string) (audioInfo, bool) {
	info, _, _ := r.cachedAudioTimed(id)
	return info, info.traitsKnown
}

func (r *Resolver) cachedAudioTimed(id string) (audioInfo, int64, int64) {
	r.mu.Lock()
	defer r.mu.Unlock()
	a := r.state.Audio[id].active(time.Now().UnixMilli())
	return audioInfo{
		traitsKnown: a.TraitsKnown, lossless: a.Lossless || a.HiRes, hiRes: a.HiRes, atmos: a.Atmos,
		masterKnown: a.MasterKnown, master: sanitizeMasterURL(a.Master),
	}, a.At, a.MasterAt
}

func (r *Resolver) rememberAudio(id string, hints AudioHints) {
	var a audioInfo
	a.apply(hints)
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UnixMilli()
	stamp := nextAudioStamp()
	prev := r.state.Audio[id].active(now)
	next := prev
	// A partial refresh must not extend the other field's lifetime.
	const refreshAfter = int64(24 * time.Hour / time.Millisecond)
	if a.traitsKnown && (!prev.TraitsKnown || stamp > prev.At || prev.Lossless != a.lossless || prev.HiRes != a.hiRes || prev.Atmos != a.atmos || now-prev.At >= refreshAfter) {
		next.TraitsKnown, next.At = true, stamp
		next.Lossless, next.HiRes, next.Atmos = a.lossless, a.hiRes, a.atmos
	}
	if a.masterKnown && (!prev.MasterKnown || stamp > prev.MasterAt || prev.Master != a.master || now-prev.MasterAt >= refreshAfter) {
		next.MasterKnown, next.Master, next.MasterAt = true, a.master, stamp
		if !next.TraitsKnown {
			next.At = stamp
		}
	}
	if next != prev {
		r.state.Audio[id] = next
		r.saveStateLocked()
	}
}

func (r *Resolver) syncSharedAudio(id string, hints AudioHints, traitsAt, masterAt int64) {
	if !hints.TraitsKnown && !hints.MasterKnown {
		return
	}
	var a audioInfo
	a.apply(hints)
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now().UnixMilli()
	prev := r.state.Audio[id].active(now)
	next := prev
	if a.traitsKnown && (!prev.TraitsKnown || traitsAt > prev.At || (traitsAt == prev.At && (prev.Lossless != a.lossless || prev.HiRes != a.hiRes || prev.Atmos != a.atmos))) {
		next.TraitsKnown, next.At = true, traitsAt
		next.Lossless, next.HiRes, next.Atmos = a.lossless, a.hiRes, a.atmos
	}
	if a.masterKnown && (!prev.MasterKnown || masterAt > prev.MasterAt || (masterAt == prev.MasterAt && prev.Master != a.master)) {
		next.MasterKnown, next.Master, next.MasterAt = true, a.master, masterAt
		if !next.TraitsKnown && next.At == 0 {
			next.At = masterAt
		}
	}
	if next != prev {
		r.state.Audio[id] = next
		r.saveStateLocked()
	}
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
