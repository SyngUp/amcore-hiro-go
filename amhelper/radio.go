package amhelper

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	mp4ff "github.com/Eyevinn/mp4ff/mp4"
	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
	ammp4 "github.com/SyngUp/amcore-hiro-go/mp4"
)

// RadioEngine is the optional live-radio protocol interface satisfied directly
// by [*amcore.Manager].
type RadioEngine interface {
	RadioStation(ctx context.Context, selector, stationID, storefront string) (*amcore.RadioStationInfo, error)
	RadioPlayAsset(ctx context.Context, selector string, playParams map[string]any) (*amcore.RadioAsset, error)
	RadioKey(ctx context.Context, selector, keyURI, certURL, keyServerURL, event string) (*fairplay.Key, error)
}

// RadioKeyOptionsEngine is an optional extension of [RadioEngine] that accepts
// full [amcore.RadioKeyOptions] (including StationID and KeyServerQueryParameters).
type RadioKeyOptionsEngine interface {
	RadioKeyWithOptions(ctx context.Context, selector, keyURI, certURL string, opts amcore.RadioKeyOptions) (*fairplay.Key, error)
}

var (
	_ RadioEngine           = (*amcore.Manager)(nil)
	_ RadioKeyOptionsEngine = (*amcore.Manager)(nil)
)

// RadioStreamOptions configures [StreamRadio].
type RadioStreamOptions struct {
	// Selector chooses which account on RadioEngine to use (empty uses the primary account).
	Selector string
	// Storefront overrides the catalog storefront (empty uses the URL/account storefront).
	Storefront string
	// Event overrides the streaming-key-delivery event name (empty uses amcore.RadioDefaultEvent).
	Event string
	// Duration bounds the captured media duration when > 0.
	// When <= 0, StreamRadio streams continuously until ctx is canceled or the playlist ends.
	Duration time.Duration
	// PollInterval overrides the live playlist refresh delay when > 0 (useful in tests).
	PollInterval time.Duration
	// HTTPClient fetches HLS playlists and CMAF init/media segments.
	// When nil, a default HTTP/1.1 client is created.
	HTTPClient *http.Client
	// OnStation is called once station metadata and play asset are resolved, before media streaming starts.
	OnStation func(info *amcore.RadioStationInfo, asset *amcore.RadioAsset)
	// OnFlush is called after writing the init segment and after each decrypted fragment.
	OnFlush func()
}

// RadioStreamResult summarizes a completed [StreamRadio] session.
type RadioStreamResult struct {
	Station  *amcore.RadioStationInfo
	Asset    *amcore.RadioAsset
	Segments int
	Duration time.Duration
}

const (
	maxRadioSegmentBytes = 16 << 20
	maxRadioInitCache    = 8
	maxRadioSeenURIs     = 256
	maxRadioStallPolls   = 20
)

// StreamRadio resolves an Apple Music live radio station, follows its CMAF HLS
// playlist, decrypts each segment with its rotating FairPlay linear key, rebases
// fragment decode timestamps monotonically from 0, and writes a continuous
// plaintext fragmented MP4 stream to w.
func StreamRadio(
	ctx context.Context,
	eng RadioEngine,
	stationID string,
	w io.Writer,
	opts RadioStreamOptions,
) (*RadioStreamResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if eng == nil {
		return nil, errors.New("amhelper: nil RadioEngine")
	}
	if w == nil {
		return nil, errors.New("amhelper: nil writer")
	}

	normID, urlSF, err := amcore.NormalizeStationID(stationID)
	if err != nil {
		return nil, err
	}
	sf := strings.TrimSpace(opts.Storefront)
	if sf == "" {
		sf = urlSF
	}

	client := opts.HTTPClient
	if client == nil {
		client, err = cdnClient("")
		if err != nil {
			return nil, err
		}
	}

	info, err := eng.RadioStation(ctx, opts.Selector, normID, sf)
	if err != nil {
		return nil, err
	}
	asset, err := eng.RadioPlayAsset(ctx, opts.Selector, info.PlayParams)
	if err != nil {
		return nil, err
	}
	if opts.OnStation != nil {
		opts.OnStation(info, asset)
	}

	mediaURL, initialBody, err := resolveRadioMediaPlaylist(ctx, client, asset.HLSURL)
	if err != nil {
		return nil, err
	}

	var (
		initCache       = make(map[string][]byte, 4)
		seenSet         = make(map[string]struct{}, 64)
		seenOrder       = make([]string, 0, 64)
		wroteInit       bool
		trackID         uint32 = 1
		timescale       uint32 = 44100
		seq             uint32
		decodeTime      uint64
		capturedSeconds float64
		segmentsWritten int
		stallPolls      int
		pollBody        = initialBody
	)

	markSeen := func(uri string) {
		if _, ok := seenSet[uri]; ok {
			return
		}
		seenSet[uri] = struct{}{}
		seenOrder = append(seenOrder, uri)
		for len(seenOrder) > maxRadioSeenURIs {
			old := seenOrder[0]
			seenOrder = seenOrder[1:]
			delete(seenSet, old)
		}
	}

	actualDuration := func() time.Duration {
		if timescale > 0 && decodeTime > 0 {
			return time.Duration(float64(decodeTime) / float64(timescale) * float64(time.Second))
		}
		return time.Duration(capturedSeconds * float64(time.Second))
	}

	for {
		if err := ctx.Err(); err != nil {
			return &RadioStreamResult{
				Station:  info,
				Asset:    asset,
				Segments: segmentsWritten,
				Duration: actualDuration(),
			}, err
		}

		if pollBody == "" {
			var finalMediaURL string
			pollBody, finalMediaURL, err = getTextWithURL(ctx, client, mediaURL)
			if err != nil {
				return &RadioStreamResult{
					Station:  info,
					Asset:    asset,
					Segments: segmentsWritten,
					Duration: actualDuration(),
				}, err
			}
			mediaURL = finalMediaURL
		}

		pl, err := hls.ParseMediaPlaylist(pollBody, mediaURL)
		pollBody = ""
		if err != nil {
			return &RadioStreamResult{
				Station:  info,
				Asset:    asset,
				Segments: segmentsWritten,
				Duration: actualDuration(),
			}, err
		}

		segs := pl.Segments
		if segmentsWritten == 0 && !pl.EndList && len(segs) > 2 {
			// Start near the live edge (last 2 segments) for low startup latency.
			for _, skipped := range segs[:len(segs)-2] {
				markSeen(radioSegmentKey(skipped))
			}
			segs = segs[len(segs)-2:]
		}

		progressed := false
		for _, seg := range segs {
			segKey := radioSegmentKey(seg)
			if _, ok := seenSet[segKey]; ok {
				continue
			}
			if err := ctx.Err(); err != nil {
				return &RadioStreamResult{
					Station:  info,
					Asset:    asset,
					Segments: segmentsWritten,
					Duration: actualDuration(),
				}, err
			}

			var initBytes []byte
			if seg.MapURI != "" {
				cacheKey := seg.MapURI
				if seg.MapRange != nil {
					cacheKey += fmt.Sprintf("|%d@%d", seg.MapRange.Length, seg.MapRange.Offset)
				}
				var ok bool
				initBytes, ok = initCache[cacheKey]
				if !ok {
					initBytes, err = fetchRadioBytes(ctx, client, seg.MapURI, seg.MapRange)
					if err != nil {
						return &RadioStreamResult{
							Station:  info,
							Asset:    asset,
							Segments: segmentsWritten,
							Duration: actualDuration(),
						}, fmt.Errorf("amhelper: radio init segment: %w", err)
					}
					if len(initCache) >= maxRadioInitCache {
						clear(initCache)
					}
					initCache[cacheKey] = initBytes
				}
			}

			segBytes, err := fetchRadioBytes(ctx, client, seg.URI, seg.ByteRange)
			if err != nil {
				return &RadioStreamResult{
					Station:  info,
					Asset:    asset,
					Segments: segmentsWritten,
					Duration: actualDuration(),
				}, fmt.Errorf("amhelper: radio segment: %w", err)
			}

			var segReader io.Reader
			if len(initBytes) > 0 {
				segReader = io.MultiReader(bytes.NewReader(initBytes), bytes.NewReader(segBytes))
			} else {
				segReader = bytes.NewReader(segBytes)
			}

			keyURI := seg.KeyURI
			segEncrypted := false
			var resolvedDec ammp4.SampleDecrypter
			keySource := func(_ int, _ bool) (ammp4.SampleDecrypter, error) {
				if resolvedDec != nil {
					return resolvedDec, nil
				}
				if keyURI == "" {
					if !segEncrypted {
						resolvedDec = ammp4.SampleDecrypterFunc(func([]byte, ammp4.SampleEncryption) error { return nil })
						return resolvedDec, nil
					}
					return nil, errors.New("amhelper: encrypted radio segment has no key URI")
				}
				var (
					fpKey *fairplay.Key
					kerr  error
				)
				if amcore.IsRadioKeyURI(keyURI) || (asset.KeyServerURL != "" && asset.KeyServerURL != amcore.RadioFPSURL && strings.HasPrefix(keyURI, "skd://")) {
					if ext, ok := eng.(RadioKeyOptionsEngine); ok {
						fpKey, kerr = ext.RadioKeyWithOptions(ctx, opts.Selector, keyURI, asset.CertURL, amcore.RadioKeyOptions{
							KeyServerURL:             asset.KeyServerURL,
							Event:                    opts.Event,
							StationID:                info.StationID,
							KeyServerQueryParameters: asset.KeyServerQueryParameters,
						})
					} else {
						fpKey, kerr = eng.RadioKey(ctx, opts.Selector, keyURI, asset.CertURL, asset.KeyServerURL, opts.Event)
					}
				} else if fp, ok := eng.(FairPlayEngine); ok {
					fpKey, kerr = fp.Key(ctx, info.StationID, keyURI)
				} else {
					kerr = fmt.Errorf("amhelper: unsupported radio key URI %q", keyURI)
				}
				if kerr != nil {
					return nil, kerr
				}
				resolvedDec, kerr = ammp4.NewFairPlayDecrypter(fpKey)
				return resolvedDec, kerr
			}

			err = ammp4.DecryptFragments(ctx, segReader, keySource, ammp4.FragmentOptions{
				OnInit: func(initSeg *mp4ff.InitSegment, enc ammp4.InitEncryption) (ammp4.InitDecision, error) {
					segEncrypted = enc.Scheme != ""
					if enc.TrackID != 0 {
						trackID = enc.TrackID
					}
					if enc.Timescale != 0 {
						timescale = enc.Timescale
					}
					if !wroteInit {
						if err := initSeg.Encode(w); err != nil {
							return ammp4.InitDecision{}, err
						}
						wroteInit = true
						if opts.OnFlush != nil {
							opts.OnFlush()
						}
					}
					return ammp4.InitDecision{}, nil
				},
				OnFragment: func(_ context.Context, frag *ammp4.FragmentInput) error {
					if frag.Encrypted && frag.DecryptFrom < len(frag.Samples) {
						var encSlice []ammp4.SampleEncryption
						if len(frag.Encs) > 0 {
							encSlice = frag.Encs[frag.DecryptFrom:]
						}
						if err := ammp4.DecryptSamples(frag.Decrypter, frag.Samples[frag.DecryptFrom:], encSlice, 1); err != nil {
							return err
						}
					}
					seq++
					outFrag, err := mp4ff.CreateFragment(seq, trackID)
					if err != nil {
						return err
					}
					for i, sampleBytes := range frag.Samples {
						meta := frag.Metas[i]
						outFrag.AddFullSample(mp4ff.FullSample{
							Sample: mp4ff.NewSample(
								mp4ff.SyncSampleFlags,
								meta.Duration,
								uint32(len(sampleBytes)),
								meta.CompositionTimeOffset,
							),
							DecodeTime: decodeTime,
							Data:       sampleBytes,
						})
						decodeTime += uint64(meta.Duration)
					}
					if err := outFrag.Encode(w); err != nil {
						return err
					}
					if opts.OnFlush != nil {
						opts.OnFlush()
					}
					return nil
				},
			})
			if err != nil {
				return &RadioStreamResult{
					Station:  info,
					Asset:    asset,
					Segments: segmentsWritten,
					Duration: actualDuration(),
				}, err
			}

			markSeen(segKey)
			segmentsWritten++
			capturedSeconds += seg.Duration
			progressed = true

			if opts.Duration > 0 && actualDuration() >= opts.Duration {
				return &RadioStreamResult{
					Station:  info,
					Asset:    asset,
					Segments: segmentsWritten,
					Duration: actualDuration(),
				}, nil
			}
		}

		if pl.EndList {
			return &RadioStreamResult{
				Station:  info,
				Asset:    asset,
				Segments: segmentsWritten,
				Duration: actualDuration(),
			}, nil
		}

		if progressed {
			stallPolls = 0
		} else {
			stallPolls++
			if stallPolls >= maxRadioStallPolls {
				return &RadioStreamResult{
					Station:  info,
					Asset:    asset,
					Segments: segmentsWritten,
					Duration: actualDuration(),
				}, errors.New("amhelper: live radio playlist stalled with no new segments")
			}
		}

		wait := radioPollDelay(pl.TargetDuration, progressed, opts.PollInterval)
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return &RadioStreamResult{
				Station:  info,
				Asset:    asset,
				Segments: segmentsWritten,
				Duration: actualDuration(),
			}, ctx.Err()
		}
	}
}

func radioSegmentKey(seg hls.Segment) string {
	if seg.ByteRange == nil {
		return seg.URI
	}
	return fmt.Sprintf("%s|%d@%d", seg.URI, seg.ByteRange.Length, seg.ByteRange.Offset)
}

func resolveRadioMediaPlaylist(ctx context.Context, client *http.Client, hlsURL string) (mediaURL, mediaBody string, err error) {
	body, baseURL, err := getTextWithURL(ctx, client, hlsURL)
	if err != nil {
		return "", "", fmt.Errorf("amhelper: fetch radio playlist: %w", err)
	}
	if !hls.IsMasterPlaylist(body) {
		return baseURL, body, nil
	}
	videoURIs := make(map[string]struct{})
	if master, merr := hls.ParseMasterPlaylist(body, baseURL); merr == nil {
		for _, v := range master.Variants {
			if v.IsVideo() {
				videoURIs[v.URI] = struct{}{}
			}
		}
	}
	rawVariants := hls.ParseAudioMaster(body, baseURL)
	variants := make([]hls.AudioVariant, 0, len(rawVariants))
	for _, v := range rawVariants {
		if _, isVid := videoURIs[v.URI]; isVid {
			continue
		}
		variants = append(variants, v)
	}
	if len(variants) == 0 {
		return "", "", errors.New("amhelper: radio master playlist contains no audio variants")
	}
	var chosen *hls.AudioVariant
	for _, codec := range []string{hls.CodecAAC, hls.CodecHE, hls.CodecXHE} {
		v, serr := hls.SelectAudioVariant(variants, codec, hls.SelectOptions{})
		if serr == nil {
			vc := v
			chosen = &vc
			break
		}
	}
	if chosen == nil {
		best := variants[0]
		for _, v := range variants[1:] {
			if v.Bandwidth > best.Bandwidth {
				best = v
			}
		}
		chosen = &best
	}
	mediaBody, finalMediaURL, err := getTextWithURL(ctx, client, chosen.URI)
	if err != nil {
		return "", "", fmt.Errorf("amhelper: fetch radio media playlist: %w", err)
	}
	return finalMediaURL, mediaBody, nil
}

func radioPollDelay(targetDuration float64, progressed bool, override time.Duration) time.Duration {
	if override > 0 {
		return override
	}
	if targetDuration <= 0 {
		targetDuration = 6
	}
	frac := 0.5
	if !progressed {
		frac = 0.25
	}
	d := time.Duration(targetDuration * frac * float64(time.Second))
	if d < 500*time.Millisecond {
		d = 500 * time.Millisecond
	}
	if d > 3*time.Second {
		d = 3 * time.Second
	}
	return d
}

func fetchRadioBytes(ctx context.Context, client *http.Client, rawURL string, byteRange *hls.ByteRange) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if byteRange != nil && byteRange.Length > 0 && byteRange.Offset >= 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", byteRange.Offset, byteRange.Offset+byteRange.Length-1))
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusPartialContent {
		return nil, mediahttp.Failure(res)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxRadioSegmentBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxRadioSegmentBytes {
		return nil, fmt.Errorf("segment exceeded %d bytes", maxRadioSegmentBytes)
	}
	return data, nil
}

type deferredStreamWriter struct {
	w       http.ResponseWriter
	flusher http.Flusher
	started bool
}

func (d *deferredStreamWriter) Write(p []byte) (int, error) {
	if !d.started {
		d.started = true
		d.w.Header().Set("Content-Type", "audio/mp4")
		d.w.WriteHeader(http.StatusOK)
	}
	return d.w.Write(p)
}

func (d *deferredStreamWriter) Flush() {
	if d.started && d.flusher != nil {
		d.flusher.Flush()
	}
}

func (s *server) radio(eng FairPlayEngine, w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rawID, ok := strings.CutSuffix(r.PathValue("file"), ".m4a")
	if !ok {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", "not a radio stream"})
		return
	}
	stationID, urlSF, err := amcore.NormalizeStationID(rawID)
	if err != nil {
		reply(w, http.StatusBadRequest, errorBody{"badRequest", err.Error()})
		return
	}
	radioEng, ok := eng.(RadioEngine)
	if !ok {
		reply(w, http.StatusNotImplemented, errorBody{"unsupported", "engine does not support live radio"})
		return
	}

	q := r.URL.Query()
	sf := strings.TrimSpace(q.Get("storefront"))
	if sf == "" {
		sf = urlSF
	}
	var maxDur time.Duration
	if rawDur := strings.TrimSpace(q.Get("duration")); rawDur != "" {
		secs, perr := strconv.ParseFloat(rawDur, 64)
		if perr != nil || secs < 0 {
			reply(w, http.StatusBadRequest, errorBody{"badRequest", "invalid duration"})
			return
		}
		maxDur = time.Duration(secs * float64(time.Second))
	}

	flusher, _ := w.(http.Flusher)
	dw := &deferredStreamWriter{w: w, flusher: flusher}
	ctx := r.Context()

	res, err := StreamRadio(ctx, radioEng, stationID, dw, RadioStreamOptions{
		Selector:   strings.TrimSpace(q.Get("account")),
		Storefront: sf,
		Event:      strings.TrimSpace(q.Get("event")),
		Duration:   maxDur,
		HTTPClient: &http.Client{Transport: s.cdn.Transport},
		OnFlush:    dw.Flush,
	})
	if err != nil {
		if !dw.started {
			if ctx.Err() != nil {
				return
			}
			fail(w, err)
			return
		}
		if ctx.Err() == nil {
			log.Printf("amhelper: radio %s: %v", stationID, errtext.Media(err))
		}
		abortStream(w, err)
	}
	log.Printf("amhelper: radio %s: %d segments (%.1fs) in %dms",
		stationID, res.Segments, res.Duration.Seconds(), time.Since(start).Milliseconds())
}
