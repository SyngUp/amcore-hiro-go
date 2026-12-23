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
	level string
	atmos string // "", "headphones", "speakers"
}

func splitQuality(raw string) qualityAsk {
	level, atmos := SplitAsk(raw)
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
		switch ask.atmos {
		case AtmosHeadphones:
			q.quality = "atmos-binaural"
			q.hlsKind = "binaural"
			q.codec = "aac-binaural"
		case AtmosEC3:
			q.quality = "atmos-ec3"
			q.hlsKind = "ec3"
			q.codec = "ec3"
		default:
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

func (r *Resolver) prepareFairPlay(ctx context.Context, req Request, audio audioInfo, c candidate, ahead, noAtmos bool) (*streamPlan, error) {
	missKey := c.quality + req.Policy.key()
	if req.Policy.Mode != Strict && r.noAudioKnown(req.ID, missKey) {
		return nil, errCandidateMissing
	}
	base, err := r.helperBaseURL(ctx)
	if err != nil {
		return nil, err
	}
	q := url.Values{}
	if req.Policy.Mode != Strict && audio.master != "" {
		q.Set("master", audio.master)
		if c.quality == "hires" && (audio.hiRes || !audio.traitsKnown) {
			q.Set("device", "1")
		}
	}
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
	songQuery := q.Encode()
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
		// Only the helper's explicit 404 is evidence of a missing rendition.
		// A proxy or older helper may return the same body on a transient failure.
		var he *helperHTTPError
		if !errors.As(err, &he) || he.status != http.StatusNotFound || he.retryAfter > 0 || ctx.Err() != nil {
			return nil, err
		}
		switch he.code {
		case "audioLimit":
			return nil, unavailableQuality()
		case "noAudio", "noALAC":
			if req.Policy.Mode != Strict {
				r.rememberNoAudio(req.ID, missKey)
			}
			return nil, errCandidateMissing
		}
		return nil, err
	}
	songURL := base + "/song/" + url.PathEscape(req.ID) + ".m4a"
	if songQuery != "" {
		songURL += "?" + songQuery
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

func (r *Resolver) executePrepare(ctx context.Context, req Request, audio audioInfo) (*streamPlan, error) {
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
		// Fail fast on Strict/invalid policies before hitting Apple's webPlayback.
		if _, err := req.Policy.FixedAAC(req.Quality, aacBitRate); err != nil {
			// Only fail fast when MaxBitRate isn't the sole reason (actual asset may be lower).
			if req.Policy.MaxBitRate <= 0 {
				return nil, err
			}
		}
		info, err := r.resolveUpload(ctx, req.ID)
		if err != nil {
			return nil, err
		}
		bitRate := aacBitRate
		if info.BitRate > 0 {
			bitRate = info.BitRate
		}
		fixed, err := req.Policy.FixedAAC(req.Quality, bitRate)
		if err != nil {
			return nil, err
		}
		codec := fixed.Codec
		switch info.FileExtension {
		case "flac":
			codec = "flac"
		case "mp3":
			codec = "mp3"
		}
		return &streamPlan{
			id:         req.ID,
			kind:       planUpload,
			uploadURL:  info.URL,
			requested:  fixed.RequestedQuality,
			quality:    fixed.ActualQuality,
			codec:      codec,
			bitRate:    bitRate,
			sampleRate: info.SampleRate,
			seconds:    float64(info.DurationMS) / 1000.0,
			reason:     fixed.FallbackReason,
		}, nil
	}
	if req.Policy.Mode == Strict && req.Quality == "live" {
		return nil, unavailableQuality()
	}
	ask := splitQuality(req.Quality)
	noAtmos := ask.atmos != "" && audio.traitsKnown && !audio.atmos
	cs, wanted := req.Policy.candidates(ask, audio, audio.traitsKnown)
	var lastErr error
	limited := false
	for _, c := range cs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		plan, err := r.prepareFairPlay(ctx, req, audio, c, req.Ahead, noAtmos)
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
		if req.Ahead {
			// A second quality would repeat the failed Store operation.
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
	r.NoteAudioMaster(id, traits, "")
}

// NoteAudioMaster records catalog audio traits along with the optional catalog
// extendedAssetUrls.enhancedHls master playlist URL so /prepare can fetch
// directly from Apple's CDN without a subPlaybackDispatch round-trip when the
// catalog manifest already satisfies the requested quality.
func (r *Resolver) NoteAudioMaster(id string, traits []string, masterURL string) {
	r.NoteHints(id, AudioHints{
		TraitsKnown: len(traits) > 0, Traits: traits,
		MasterKnown: strings.TrimSpace(masterURL) != "", MasterURL: masterURL,
	})
}

// NoteHints merges explicit observations into this resolver's scoped cache.
// Use TraitsKnown with an empty list only for a confirmed empty response.
func (r *Resolver) NoteHints(id string, hints AudioHints) {
	if id = strings.TrimSpace(id); id == "" || !hints.TraitsKnown && !hints.MasterKnown {
		return
	}
	r.rememberAudio(id, hints)
}

func sanitizeMasterURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return ""
	}
	host := strings.ToLower(u.Hostname())
	if host != "apple.com" && !strings.HasSuffix(host, ".apple.com") {
		return ""
	}
	if strings.HasSuffix(strings.ToLower(u.Path), ".m4p") {
		return ""
	}
	return raw
}

// CanonicalHLSCodec exposes the codec spelling amhelper expects for callers
// constructing tests and diagnostics.
func CanonicalHLSCodec(codec string) string { return hls.NormalizeAudioCodec(codec) }
