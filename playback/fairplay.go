package playback

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/hls"
)

const (
	losslessMaxRate = 48000
	hiResMaxRate    = 192000
	hiResMaxBits    = 24
)

type streamPlanKind int

const (
	planFairPlay streamPlanKind = iota
	planUpload
	planRadio
)

type streamPlan struct {
	requested  string
	reason     FallbackReason
	id         string
	kind       streamPlanKind
	fairplay   *fairplayPrepared
	uploadURL  string
	storefront string

	quality    string
	codec      string
	atmos      bool
	bitRate    int
	sampleRate int
	bitDepth   int
	seconds    float64
	loudness   *amhelper.Loudness
	noAtmos    bool
}

type fairplayPrepared struct {
	prepareQuery url.Values
	songURL      string
}

type qualityAsk struct {
	level  string
	atmos  string // "", "headphones", "speakers"
	direct bool   // the quality itself was atmos-headphones/speakers
}

func splitQuality(raw string) qualityAsk {
	raw = strings.ToLower(strings.TrimSpace(raw))
	switch raw {
	case "atmos-headphones", "atmos-binaural":
		return qualityAsk{level: "high", atmos: "headphones", direct: true}
	case "atmos-speakers", "atmos-downmix":
		return qualityAsk{level: "high", atmos: "speakers", direct: true}
	}
	level, atmos, _ := strings.Cut(raw, "+")
	if atmos != "headphones" && atmos != "speakers" {
		atmos = ""
	}
	switch level {
	case "efficient", "high", "lossless", "hires":
	default:
		level = "high"
	}
	return qualityAsk{level: level, atmos: atmos}
}

type candidate struct {
	quality string
	hlsKind string
	codec   string
	atmos   bool
	maxRate int
	maxBits int
}

func candidatesFor(ask qualityAsk, audio audioInfo, known bool) []candidate {
	var out []candidate
	if ask.atmos != "" && (!known || audio.atmos) {
		q := candidate{atmos: true}
		if ask.atmos == "headphones" {
			q.quality = "atmos-binaural"
			q.hlsKind = "binaural"
			q.codec = "aac-binaural"
		} else {
			q.quality = "atmos-downmix"
			q.hlsKind = "downmix"
			q.codec = "aac-downmix"
		}
		out = append(out, q)
	}
	switch ask.level {
	case "hires", "lossless":
		if !known || audio.lossless {
			q := candidate{quality: ask.level, codec: "alac", maxBits: hiResMaxBits}
			if ask.level == "hires" {
				q.maxRate = hiResMaxRate
			} else {
				q.maxRate = losslessMaxRate
			}
			out = append(out, q)
		}
		out = append(out,
			candidate{quality: "high", hlsKind: "aac", codec: "aac"},
			candidate{quality: "efficient", hlsKind: "he", codec: "he"},
		)
	case "efficient":
		out = append(out,
			candidate{quality: "efficient", hlsKind: "he", codec: "he"},
			candidate{quality: "high", hlsKind: "aac", codec: "aac"},
		)
	default: // "high"
		out = append(out,
			candidate{quality: "high", hlsKind: "aac", codec: "aac"},
			candidate{quality: "efficient", hlsKind: "he", codec: "he"},
		)
	}
	return out
}

func (r *Resolver) audioOf(ctx context.Context, id, token string) (audioInfo, bool) {
	if a, ok := r.cachedAudio(id); ok {
		return a, true
	}
	sf := ""
	if r.storefront != nil {
		var err error
		sf, err = r.storefront(ctx)
		if err != nil {
			return audioInfo{}, false
		}
	}
	sf = strings.ToLower(strings.TrimSpace(sf))
	if sf == "" {
		var err error
		sf, err = r.api.AccountStorefront(ctx, token)
		if err != nil {
			return audioInfo{}, false
		}
	}
	song, err := r.api.SongMetadata(ctx, sf, id)
	if err != nil {
		// Catalog metadata is an optimization and a negative hint, never a reason
		// to keep a playable song from being tried.
		return audioInfo{}, false
	}
	a := audioInfo{}
	for _, trait := range song.AudioTraits {
		switch trait {
		case "lossless":
			a.lossless = true
		case "hi-res-lossless":
			a.hiRes = true
			a.lossless = true
		case "atmos":
			a.atmos = true
		}
	}
	r.rememberAudio(id, a)
	return a, true
}

func (r *Resolver) prepareFairPlay(ctx context.Context, req Request, c candidate, ahead, noAtmos bool) (*streamPlan, error) {
	missKey := c.quality + req.Policy.key()
	if req.Policy.Mode != Strict && r.noAudioKnown(req.ID, missKey) {
		return nil, errCandidateMissing
	}
	base, err := r.helperBaseURL(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	if c.hlsKind != "" {
		q.Set("kind", c.hlsKind)
	}
	if c.maxRate > 0 {
		q.Set("maxRate", strconv.Itoa(c.maxRate))
	}
	if c.maxBits > 0 {
		q.Set("maxBits", strconv.Itoa(c.maxBits))
	}
	if req.Policy.MaxBitRate > 0 {
		q.Set("maxBitRate", strconv.Itoa(req.Policy.MaxBitRate))
	}
	if ahead {
		q.Set("ahead", "1")
	}
	prepareURL := base + "/prepare/" + url.PathEscape(req.ID)
	if enc := q.Encode(); enc != "" {
		prepareURL += "?" + enc
	}
	var out struct {
		Codec      string             `json:"codec"`
		SampleRate int                `json:"sampleRate"`
		BitDepth   int                `json:"bitDepth"`
		Bandwidth  int                `json:"bandwidth"`
		BitRate    int                `json:"bitRate"`
		Seconds    float64            `json:"seconds"`
		Loudness   *amhelper.Loudness `json:"loudness"`
	}
	err = r.helperJSON(ctx, http.MethodGet, prepareURL, nil, &out)
	if err != nil {
		if helperErrorCode(err) == "audioLimit" {
			return nil, unavailableQuality()
		}
		if helperErrorCode(err) == "noAudio" || helperErrorCode(err) == "noALAC" {
			if req.Policy.Mode != Strict {
				r.rememberNoAudio(req.ID, missKey)
			}
			return nil, errCandidateMissing
		}
		return nil, err
	}
	songURL := base + "/song/" + url.PathEscape(req.ID) + ".m4a"
	if enc := q.Encode(); enc != "" {
		songURL += "?" + enc
	}
	bitRate := out.BitRate
	if bitRate == 0 {
		bitRate = out.Bandwidth
	}
	if req.Policy.MaxBitRate > 0 && (bitRate <= 0 || bitRate > req.Policy.MaxBitRate) {
		return nil, unavailableQuality()
	}
	if c.codec == "alac" {
		if out.SampleRate > c.maxRate || out.BitDepth > c.maxBits ||
			req.Policy.MaxSampleRate > 0 && out.SampleRate == 0 ||
			req.Policy.MaxBitDepth > 0 && out.BitDepth == 0 {
			return nil, unavailableQuality()
		}
		if c.quality == "hires" && out.SampleRate <= losslessMaxRate {
			c.quality = "lossless"
		}
	}
	if c.codec == "aac" && bitRate > 0 && bitRate <= 64000 {
		c.quality, c.codec = "efficient", "he"
	}
	return &streamPlan{
		id:         req.ID,
		kind:       planFairPlay,
		fairplay:   &fairplayPrepared{prepareQuery: q, songURL: songURL},
		quality:    c.quality,
		codec:      c.codec,
		atmos:      c.atmos,
		bitRate:    bitRate,
		sampleRate: out.SampleRate,
		bitDepth:   out.BitDepth,
		seconds:    out.Seconds,
		loudness:   out.Loudness,
		noAtmos:    noAtmos && !c.atmos,
	}, nil
}

var errCandidateMissing = errors.New("candidate missing")

func (r *Resolver) executePrepare(ctx context.Context, req Request) (*streamPlan, error) {
	if req.Kind == KindRadio || strings.HasPrefix(req.ID, "ra.") {
		if req.Policy.Mode == Strict && req.Quality != "live" || req.Policy.limited() {
			return nil, unavailableQuality()
		}
		sf := ""
		if r.storefront != nil {
			var err error
			sf, err = r.storefront(ctx)
			if err != nil {
				return nil, wrapError("storefront", err)
			}
		}
		return &streamPlan{id: req.ID, kind: planRadio, storefront: strings.ToLower(strings.TrimSpace(sf)),
			requested: req.Quality, quality: "live", codec: "aac"}, nil
	}
	if req.Kind == KindUpload || (req.Kind == KindLibrary && strings.HasPrefix(req.ID, "i.")) {
		fixed, err := req.Policy.FixedAAC(req.Quality, aacBitRate)
		if err != nil {
			return nil, err
		}
		link, err := r.resolveUpload(ctx, req.ID)
		if err != nil {
			return nil, err
		}
		return &streamPlan{id: req.ID, kind: planUpload, uploadURL: link, requested: fixed.RequestedQuality, quality: fixed.ActualQuality, codec: fixed.Codec, bitRate: fixed.BitRate, reason: fixed.FallbackReason}, nil
	}
	if req.Policy.Mode == Strict && req.Quality == "live" {
		return nil, unavailableQuality()
	}
	ask := splitQuality(req.Quality)
	var audio audioInfo
	known := false
	// Catalog data is only a hint. Strict requests go directly to the manifest.
	if req.Policy.Mode != Strict && (ask.atmos != "" || IsLossless(ask.level)) {
		tok, tokErr := r.userToken(ctx, false)
		if tokErr == nil {
			audio, known = r.audioOf(ctx, req.ID, tok)
		}
	}
	noAtmos := ask.atmos != "" && known && !audio.atmos
	cs, wanted := req.Policy.candidates(ask, audio, known)
	var lastErr error
	limited := false
	for _, c := range cs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		plan, err := r.prepareFairPlay(ctx, req, c, req.Ahead, noAtmos)
		if err == nil {
			plan.requested = req.Quality
			if plan.quality != wanted {
				switch {
				case req.Policy.Mode == Strict:
					return nil, unavailableQuality()
				case lastErr != nil:
					plan.reason = FallbackTemporary
				case req.Policy.Mode == PreferStability && cs[0].quality != wanted:
					plan.reason = FallbackStability
				case limited || c.quality == "hires" && req.Policy.MaxSampleRate > 0 && req.Policy.MaxSampleRate <= losslessMaxRate:
					plan.reason = FallbackLimit
				default:
					plan.reason = FallbackUnavailable
				}
			}
			return plan, nil
		}
		if errors.Is(err, ErrQualityUnavailable) {
			limited = true
			continue
		}
		if errors.Is(err, errCandidateMissing) {
			continue
		}
		if d := Diagnose(err); d.Code == "rateLimited" || d.RetryAfter > 0 {
			return nil, errorf("fairplay", d.Code, err, "")
		}
		if helperErrorCode(err) == "engine" || helperErrorCode(err) == "account" {
			return nil, errorf("fairplay", "signIn", err, "")
		}
		if CodeOf(err) == "setup" || CodeOf(err) == "signIn" || CodeOf(err) == "unsupported" || InRegionError(err) {
			return nil, wrapError("fairplay", err)
		}
		lastErr = err
	}
	if lastErr != nil {
		return nil, wrapError("fairplay", lastErr)
	}
	return nil, unavailableQuality()
}

func (r *Resolver) materialize(ctx context.Context, plan *streamPlan) (*Stream, error) {
	switch plan.kind {
	case planRadio:
		base, err := r.helperBaseURL(ctx)
		if err != nil {
			return nil, err
		}
		radioURL := base + "/radio/" + url.PathEscape(plan.id) + ".m4a"
		if plan.storefront != "" {
			radioURL += "?storefront=" + url.QueryEscape(plan.storefront)
		}
		return &Stream{
			URL:     radioURL,
			Type:    "m4a",
			Codec:   "aac",
			Quality: "live",
		}, nil
	case planUpload:
		return r.materializeUpload(ctx, plan)
	case planFairPlay:
		return &Stream{
			URL:        plan.fairplay.songURL,
			Type:       "m4a",
			Duration:   durationSeconds(plan.seconds),
			Codec:      plan.codec,
			SampleRate: plan.sampleRate,
			BitDepth:   plan.bitDepth,
			BitRate:    plan.bitRate,
			Atmos:      plan.atmos,
			Quality:    plan.quality,
			NoAtmos:    plan.noAtmos,
			Loudness:   plan.loudness,
		}, nil
	default:
		return nil, errorf("resolve", "internal", nil, "unknown stream plan")
	}
}

// NoteAudio records catalog audio traits learned while pages were listed, so
// resolving a song needn't ask the catalog again. Apps may call it; resolution
// works without it.
func (r *Resolver) NoteAudio(id string, traits []string) {
	a := audioInfo{}
	for _, trait := range traits {
		switch trait {
		case "lossless":
			a.lossless = true
		case "hi-res-lossless":
			a.hiRes = true
			a.lossless = true
		case "atmos":
			a.atmos = true
		}
	}
	r.rememberAudio(id, a)
}

// CanonicalHLSCodec exposes the codec spelling amhelper expects for callers
// constructing tests and diagnostics.
func CanonicalHLSCodec(codec string) string { return hls.NormalizeAudioCodec(codec) }
