package download

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"
	"time"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/httprange"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
	"github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

// Native downloads a catalog song using a single authenticated client and
// a concrete HLS codec (including ALAC, AC-3 or EC-3). Audio-only tracks
// without Enhanced HLS fall back to Classic AAC on that same account when AAC
// is requested. Use amsdk.Session.DownloadSong for automatic tier selection,
// library uploads and account routing.
func Native(ctx context.Context, c *amcore.Client, adamID, quality string, dst File) (_ *Result, err error) {
	if c == nil {
		return nil, errors.New("download: native client required")
	}
	defer func() { err = errtext.Media(err) }()
	return native(ctx, c, adamID, quality, dst)
}

// Keep dispatch and key acquisition on the same client.
type nativeClient interface {
	Dispatch(context.Context, string) (*amcore.DispatchResult, error)
	FetchKey(context.Context, string, string) (*amcore.KeyMaterial, error)
	CDNHeaders() map[string]string
	HTTPClient() *http.Client
}

type classicTrackClient interface {
	DispatchTrack(context.Context, string, amcore.DispatchOptions) (*amcore.DispatchResult, error)
	ClassicSeedContext() *classic.ClassicSeedContext
}

func isClassicQuality(quality string) bool {
	q := strings.ToLower(strings.TrimSpace(quality))
	return q == "aac-classic" || q == "classic"
}

func native(ctx context.Context, c nativeClient, adamID, quality string, dst File) (*Result, error) {
	if quality == "" {
		quality = "alac"
	}
	wantClassic := isClassicQuality(quality)
	codec, limits := resolveQuality(quality)
	hc := c.HTTPClient()
	if hc == nil {
		hc = http.DefaultClient
	}
	// A playlist can switch origins at every level. Preserve the host's
	// transport and timeouts for playlist fetches, but never reuse its Store
	// jar or credentials.
	if hc.Jar != nil {
		mediaClient := *hc
		mediaClient.Jar = nil
		hc = &mediaClient
	}
	headers := map[string]string{"User-Agent": c.CDNHeaders()["User-Agent"]}
	var title string
	var prefetched *amcore.DispatchResult
	var prefetchedErr error
	var classicFallbackErr error
	var hlsVideoErr error
	var classicClient classicTrackClient
	if cc, ok := c.(classicTrackClient); ok {
		classicClient = cc
		seedCtx := cc.ClassicSeedContext()
		bootOnFirst := wantClassic && seedCtx != nil && !seedCtx.HasAccountMaterial() && seedCtx.FallbackSeed() == nil
		disp, err := cc.DispatchTrack(ctx, adamID, amcore.DispatchOptions{Bootstrap: bootOnFirst})
		if err != nil {
			if wantClassic {
				return nil, fmt.Errorf("download: select %s stream: %w", quality, err)
			}
			prefetchedErr = err
		} else {
			prefetched = disp
			title = disp.Title
			if !wantClassic && hasClassicVideo(disp) {
				if mvClient, ok := c.(MusicVideoClient); ok {
					mvRes, fatal, mvErr := nativeMusicVideoHLS(ctx, mvClient, adamID, MusicVideoOptions{
						VideoQuality: nativeMusicVideoQuality(quality),
					}, dst)
					if mvErr == nil {
						resTitle := mvRes.Title
						if resTitle == "" {
							resTitle = title
						}
						return &Result{
							Path:  mvRes.Path,
							Bytes: mvRes.Bytes,
							Title: resTitle,
							Selection: playback.SelectionResult{
								RequestedQuality: quality,
								ActualQuality:    "enhanced-hls",
								Codec:            videoVariantCodecName(mvRes.Video),
								BitRate:          mvRes.Video.Bandwidth,
							},
						}, nil
					}
					if fatal {
						return nil, mvErr
					}
					hlsVideoErr = mvErr
				}
			}
			if shouldUseClassicDispatch(disp, quality, codec) {
				res, latest, handled, classicErr := nativeClassic(ctx, c, cc, adamID, quality, dst, disp, hc, headers)
				if latest != nil {
					prefetched = latest
					prefetchedErr = nil
					title = latest.Title
				}
				if handled {
					return res, classicErr
				}
				if hlsVideoErr != nil && classicErr != nil {
					classicFallbackErr = fmt.Errorf("enhanced HLS failed (%w); classic fallback failed: %w", hlsVideoErr, classicErr)
				} else {
					classicFallbackErr = classicErr
				}
				if wantClassic {
					return nil, fmt.Errorf("download: select %s stream: %w", quality, classicErr)
				}
				if prefetched == nil || prefetched.MasterURL == "" {
					prefetched = nil
					prefetchedErr = fairplay.ErrNoHLSPlaylist
				} else {
					prefetchedErr = nil
				}
			} else if wantClassic {
				return nil, fmt.Errorf("download: select %s stream: %w", quality, amcore.ErrNoClassicAssets)
			}
		}
	} else if wantClassic {
		return nil, fmt.Errorf("download: select %s stream: %w", quality, amcore.ErrNoClassicAssets)
	}
	sel, err := playback.SelectEnhancedStream(ctx, playback.EnhancedSelectOptions{
		SongID: adamID, Codec: codec, MaxSampleRate: limits.MaxSampleRate, MaxBitDepth: limits.MaxBitDepth,
		DeviceManifest: func(ctx context.Context) (string, error) {
			if classicClient != nil {
				if prefetchedErr != nil {
					return "", prefetchedErr
				}
				if prefetched != nil {
					title = prefetched.Title
					if prefetched.MasterURL == "" {
						return "", fairplay.ErrNoHLSPlaylist
					}
					return prefetched.MasterURL, nil
				}
			}
			disp, err := c.Dispatch(ctx, adamID)
			if err != nil {
				return "", err
			}
			title = disp.Title
			return disp.MasterURL, nil
		},
		FetchText: func(ctx context.Context, uri string) (string, error) {
			return mediahttp.Playlist(ctx, hc, uri, headers, 8<<20)
		},
	})
	if err != nil {
		if classicFallbackErr != nil {
			return nil, fmt.Errorf("download: classic path failed (%w); fallback select %s stream: %w", classicFallbackErr, quality, err)
		}
		return nil, fmt.Errorf("download: select %s stream: %w", quality, err)
	}
	keySource, err := nativeKeySource(ctx, c, adamID, sel)
	if err != nil {
		if classicFallbackErr != nil {
			return nil, fmt.Errorf("download: classic path failed (%w); fallback %w", classicFallbackErr, err)
		}
		return nil, err
	}
	mediaHC, closeMediaHC := classicHTTPClient(hc)
	defer closeMediaHC()
	n, err := dst.save(ctx, func(out *os.File) error {
		transfer, cancel := context.WithCancel(ctx)
		defer cancel()
		r := openHLSByteStream(transfer, mediaHC, sel.Media, headers)
		defer r.Close()
		w := &progressWriter{w: out, progress: dst.Progress}
		return mp4.DecryptStream(transfer, r, w, keySource, mp4.StreamOptions{
			Mode: mp4.OutputPassthrough, DurationSeconds: sel.Media.Duration, Check: mp4.PlausibilityChecker(codec),
		})
	})
	if err != nil {
		if classicFallbackErr != nil {
			return nil, fmt.Errorf("download: classic path failed (%w); fallback transfer: %w", classicFallbackErr, err)
		}
		return nil, err
	}
	variant := sel.Variant
	actual := codec
	if codec == hls.CodecALAC {
		actual = "lossless"
		if variant.SampleRate > 48000 {
			actual = "hires"
		}
	}
	return &Result{Path: dst.Path, Bytes: n, Title: title, Selection: playback.SelectionResult{
		RequestedQuality: quality, ActualQuality: actual, Codec: codec, SampleRate: variant.SampleRate, BitDepth: variant.BitDepth, BitRate: variant.BitRate(),
	}}, nil
}

func nativeKeySource(ctx context.Context, c nativeClient, adamID string, sel *playback.EnhancedSelection) (mp4.KeySource, error) {
	// The selector already removed unrelated codec keys. Don't fetch unused
	// keys for segmented media.
	active := make(map[string]bool)
	for _, seg := range sel.Media.Segments {
		if seg.KeyURI != "" {
			active[seg.KeyURI] = true
		}
	}
	var uniqueURIs []string
	for _, uri := range sel.Keys {
		if active[uri] {
			uniqueURIs = append(uniqueURIs, uri)
		}
	}
	if len(uniqueURIs) == 0 {
		uniqueURIs = sel.Keys
	}
	if len(uniqueURIs) == 0 {
		return nil, errors.New("amcore: media playlist has no FairPlay key URI")
	}

	decrypters := make(map[string]mp4.SampleDecrypter, len(uniqueURIs))
	for _, uri := range uniqueURIs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		reqAdam := adamID
		if uri == hls.PrefetchKey {
			reqAdam = amcore.PrefetchAdamID
		}
		km, err := c.FetchKey(ctx, reqAdam, uri)
		if _, cooldown := mediahttp.Cooldown(err); err != nil && reqAdam != adamID && !cooldown && ctx.Err() == nil {
			km, err = c.FetchKey(ctx, adamID, uri)
		}
		if err != nil {
			return nil, fmt.Errorf("download: acquire key: %w", err)
		}
		dec, err := mp4.NewFairPlayDecrypter(km.Key)
		if err != nil {
			return nil, err
		}
		decrypters[uri] = dec
	}

	return func(sdi int, _ bool) (mp4.SampleDecrypter, error) {
		if sdi >= 1 && sdi <= len(sel.Keys) {
			if d, ok := decrypters[sel.Keys[sdi-1]]; ok {
				return d, nil
			}
		}
		if sdi >= 1 && sdi <= len(uniqueURIs) {
			return decrypters[uniqueURIs[sdi-1]], nil
		}
		return decrypters[uniqueURIs[len(uniqueURIs)-1]], nil
	}, nil
}

func hasClassicVideo(disp *amcore.DispatchResult) bool {
	if disp == nil {
		return false
	}
	for _, a := range disp.ClassicAssets {
		if a.IsVideo() {
			return true
		}
	}
	return false
}

func nativeMusicVideoQuality(quality string) string {
	switch strings.ToLower(strings.TrimSpace(quality)) {
	case "best", "4k", "2160p", "1080p", "720p", "480p", "sd":
		return strings.ToLower(strings.TrimSpace(quality))
	default:
		return "best"
	}
}

func videoVariantCodecName(v hls.VideoVariant) string {
	if v.IsHEVC() {
		return "hevc"
	}
	if v.IsAVC() {
		return "h264"
	}
	return "video"
}

func shouldUseClassicDispatch(disp *amcore.DispatchResult, quality, codec string) bool {
	if disp == nil || len(disp.ClassicAssets) == 0 {
		return false
	}
	if isClassicQuality(quality) {
		for _, a := range disp.ClassicAssets {
			if a.IsAudio() {
				return true
			}
		}
		return false
	}
	for _, a := range disp.ClassicAssets {
		if a.IsVideo() {
			return true
		}
	}
	// For audio-only tracks without an HLS master playlist, only fall back to
	// Classic .m4p when the caller asked for AAC; strict lossless/Atmos requests
	// must report missing codec rather than silently downloading lossy AAC.
	return disp.MasterURL == "" && codec == hls.CodecAAC
}

func nativeClassic(ctx context.Context, c nativeClient, cc classicTrackClient, adamID, quality string, dst File, disp *amcore.DispatchResult, hc *http.Client, headers map[string]string) (*Result, *amcore.DispatchResult, bool, error) {
	seedCtx := cc.ClassicSeedContext()
	needBootstrap := seedCtx != nil && !seedCtx.HasAccountMaterial() && seedCtx.FallbackSeed() == nil
	var bootstrapErr error
	if needBootstrap {
		next, err := cc.DispatchTrack(ctx, adamID, amcore.DispatchOptions{Bootstrap: true})
		if err != nil {
			if ctx.Err() != nil {
				return nil, disp, true, err
			}
			if _, cooldown := mediahttp.Cooldown(err); cooldown {
				return nil, disp, true, err
			}
			if errors.Is(err, amcore.ErrSessionExpired) || errors.Is(err, amcore.ErrDeviceLimitReached) {
				return nil, disp, true, err
			}
			bootstrapErr = err
		} else if next != nil {
			merged := *next
			if merged.MasterURL == "" {
				merged.MasterURL = disp.MasterURL
			}
			if len(merged.ClassicAssets) == 0 {
				merged.ClassicAssets = disp.ClassicAssets
			}
			disp = &merged
			seedCtx = cc.ClassicSeedContext()
		}
	}
	if len(disp.ClassicAssets) == 0 {
		return nil, disp, false, nil
	}
	preferVideo := false
	if !isClassicQuality(quality) {
		for _, a := range disp.ClassicAssets {
			if a.IsVideo() {
				preferVideo = true
				break
			}
		}
	}
	var ordered []classic.ClassicAsset
	var err error
	if preferVideo {
		videoTier := nativeMusicVideoQuality(quality)
		maxHeight := classicMusicVideoQualityCap(videoTier)
		var videos []classic.ClassicAsset
		for _, a := range disp.ClassicAssets {
			if a.IsVideo() && classicMusicVideoAssetHeight(a) <= maxHeight {
				videos = append(videos, a)
			}
		}
		if len(videos) == 0 {
			return nil, disp, false, amcore.ErrNoClassicAssets
		}
		ordered, err = classic.OrderClassicAssets(videos, classicMusicVideoQualityArg(videoTier), true)
	} else {
		ordered, err = classic.OrderClassicAudioAssets(disp.ClassicAssets, 0)
	}
	if err != nil {
		return nil, disp, false, err
	}
	assetHC, closeAssetHC := classicHTTPClient(hc)
	defer closeAssetHC()
	var lastErr error
	for _, asset := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, disp, true, err
		}
		var trackKeys map[string]classic.TrackKey
		if len(asset.TrackKeys) > 0 {
			trackKeys = asset.TrackKeys
		} else {
			keys, err := classic.DeriveAssetKeysWithContext(asset.Sinfs, asset.IsVideo(), true, seedCtx)
			if err != nil {
				if bootstrapErr != nil {
					lastErr = fmt.Errorf("download: classic seed bootstrap (%w): %w", bootstrapErr, err)
				} else {
					lastErr = err
				}
				continue
			}
			trackKeys = make(map[string]classic.TrackKey, len(keys))
			for name, km := range keys {
				trackKeys[name] = classic.TrackKey{Key: km.Key, IV: km.IV}
			}
		}
		data, err := fetchClassicAsset(ctx, assetHC, asset.URL, headers, asset.FileSize, dst.Progress)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return nil, disp, true, err
			}
			if _, cooldown := mediahttp.Cooldown(err); cooldown {
				return nil, disp, true, err
			}
			continue
		}
		verify := classic.VerifyClassicChunks(data, asset.Chunks, asset.MD5, asset.FileSize)
		if !verify.OK {
			lastErr = fmt.Errorf("download: classic asset verification failed: %s", strings.Join(verify.Errors, "; "))
			continue
		}
		var detectedCodec string
		n, err := dst.save(ctx, func(out *os.File) error {
			stats, err := classic.DecryptMP4Stream(ctx, bytes.NewReader(data), out, trackKeys, classic.DecryptStreamOptions{})
			if err != nil {
				return err
			}
			detectedCodec = classicSelectionCodecFromMap(stats.TrackCodecs)
			if dst.Progress != nil {
				dst.Progress(int64(len(data)), int64(len(data)))
			}
			return nil
		})
		if err != nil {
			// If decryption failed, try the next fallback flavor; file I/O errors abort.
			if errors.Is(err, classic.ErrDecrypt) {
				lastErr = err
				continue
			}
			return nil, disp, true, err
		}
		title := disp.Title
		if title == "" {
			title = asset.Title()
		}
		actualQuality := "classic"
		if asset.IsAudio() {
			actualQuality = "aac-classic"
		}
		return &Result{
			Path: dst.Path, Bytes: n, Title: title,
			Selection: playback.SelectionResult{
				RequestedQuality: quality,
				ActualQuality:    actualQuality,
				Codec:            detectedCodec,
				SampleRate:       asset.SampleRate(),
				BitRate:          asset.BitRate(),
			},
		}, disp, true, nil
	}
	if lastErr == nil {
		if bootstrapErr != nil {
			lastErr = bootstrapErr
		} else {
			lastErr = errors.New("download: classic assets failed")
		}
	}
	return nil, disp, false, lastErr
}

func classicSelectionCodecFromMap(codecs map[string][]string) string {
	for _, tag := range codecs["soun"] {
		switch strings.ToLower(tag) {
		case "alac":
			return "alac"
		case "ec-3":
			return "ec3"
		case "ac-3":
			return "ac3"
		}
	}
	if len(codecs["soun"]) > 0 {
		return "aac"
	}
	for _, tag := range codecs["vide"] {
		switch strings.ToLower(tag) {
		case "avc1":
			return "h264"
		case "hvc1", "hev1":
			return "hevc"
		}
	}
	if len(codecs["vide"]) > 0 {
		return strings.ToLower(codecs["vide"][0])
	}
	return "classic"
}

const (
	maxClassicAssetBytes  int64 = 2 << 30
	classicDownloadTrials       = 3
)

func classicHTTPClient(hc *http.Client) (*http.Client, func()) {
	noop := func() {}
	if hc == nil {
		var tr *http.Transport
		if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil {
			tr = base.Clone()
			if tr.ResponseHeaderTimeout == 0 {
				tr.ResponseHeaderTimeout = 30 * time.Second
			}
		} else {
			tr = &http.Transport{ResponseHeaderTimeout: 30 * time.Second}
		}
		cl := &http.Client{Transport: tr}
		return cl, cl.CloseIdleConnections
	}
	clone := *hc
	clone.Jar = nil
	// Clear the whole-request API timeout so large media bodies are not
	// cut off mid-transfer, while preserving header timeout on cloned transports.
	clone.Timeout = 0
	clonedTransport := false
	if tr, ok := hc.Transport.(*http.Transport); ok && tr != nil {
		if tr.ResponseHeaderTimeout == 0 {
			trClone := tr.Clone()
			trClone.ResponseHeaderTimeout = 30 * time.Second
			clone.Transport = trClone
			clonedTransport = true
		}
	} else if hc.Transport == nil {
		if base, ok := http.DefaultTransport.(*http.Transport); ok && base != nil && base.ResponseHeaderTimeout == 0 {
			trClone := base.Clone()
			trClone.ResponseHeaderTimeout = 30 * time.Second
			clone.Transport = trClone
			clonedTransport = true
		}
	}
	if clonedTransport {
		return &clone, clone.CloseIdleConnections
	}
	return &clone, noop
}

func fetchClassicAsset(ctx context.Context, hc *http.Client, rawURL string, headers map[string]string, expectedSize int64, progress func(written, total int64)) ([]byte, error) {
	if expectedSize > maxClassicAssetBytes {
		return nil, fmt.Errorf("download: classic asset size %d exceeds limit %d", expectedSize, maxClassicAssetBytes)
	}
	limit := expectedSize
	if limit <= 0 {
		limit = maxClassicAssetBytes
	}
	var lastErr error
	for attempt := 0; attempt < classicDownloadTrials; attempt++ {
		if attempt > 0 {
			timer := time.NewTimer(time.Duration(attempt) * 200 * time.Millisecond)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			}
		}
		data, retryable, err := fetchClassicAssetOnce(ctx, hc, rawURL, headers, expectedSize, limit, progress)
		if err == nil {
			return data, nil
		}
		lastErr = err
		if !retryable || ctx.Err() != nil {
			return nil, err
		}
		if _, cooldown := mediahttp.Cooldown(err); cooldown {
			return nil, err
		}
	}
	return nil, lastErr
}

func fetchClassicAssetOnce(ctx context.Context, hc *http.Client, rawURL string, headers map[string]string, expectedSize, limit int64, progress func(written, total int64)) ([]byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, false, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept-Encoding", "identity")
	res, err := hc.Do(req)
	if err != nil {
		return nil, ctx.Err() == nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		retryable := res.StatusCode >= 500 || res.StatusCode == http.StatusRequestTimeout
		return nil, retryable, mediahttp.Failure(res)
	}
	if res.ContentLength > limit {
		return nil, false, fmt.Errorf("download: classic asset Content-Length %d exceeds limit %d", res.ContentLength, limit)
	}
	total := expectedSize
	if total <= 0 && res.ContentLength > 0 {
		total = res.ContentLength
	}
	var buf bytes.Buffer
	if total > 0 && total <= 64<<20 {
		buf.Grow(int(total))
	}
	var dstWriter io.Writer = &buf
	if progress != nil {
		var written int64
		dstWriter = &classicProgressWriter{w: &buf, total: total, written: &written, progress: progress}
	}
	n, err := io.Copy(dstWriter, io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, ctx.Err() == nil, err
	}
	if n > limit {
		return nil, false, fmt.Errorf("download: classic asset body exceeded limit %d bytes", limit)
	}
	if expectedSize > 0 && n != expectedSize {
		return nil, true, fmt.Errorf("download: classic asset truncated (%d of %d bytes): %w", n, expectedSize, io.ErrUnexpectedEOF)
	}
	return buf.Bytes(), false, nil
}

type classicProgressWriter struct {
	w        io.Writer
	total    int64
	written  *int64
	progress func(written, total int64)
}

func (p *classicProgressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	if n > 0 {
		*p.written += int64(n)
		p.progress(*p.written, p.total)
	}
	return n, err
}

func resolveQuality(quality string) (string, hls.SelectOptions) {
	q := strings.ToLower(strings.TrimSpace(quality))
	switch q {
	case "hires", "hi-res":
		return hls.CodecALAC, hls.SelectOptions{MaxSampleRate: 192000, MaxBitDepth: 24}
	case "lossless":
		return hls.CodecALAC, hls.SelectOptions{MaxSampleRate: 48000, MaxBitDepth: 24}
	case "alac":
		return hls.CodecALAC, hls.SelectOptions{}
	default:
		return hls.NormalizeAudioCodec(q), hls.SelectOptions{}
	}
}

func openHLSByteStream(ctx context.Context, hc *http.Client, media hls.MediaPlaylist, headers map[string]string) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		err := streamHLS(ctx, hc, media, headers, pw)
		_ = pw.CloseWithError(err)
	}()
	return pr
}

func streamHLS(ctx context.Context, hc *http.Client, media hls.MediaPlaylist, headers map[string]string, w io.Writer) error {
	if total := contiguousSize(media); total > 0 {
		return fetchInto(ctx, hc, media.MediaURI, headers, nil, total, w)
	}
	if media.MediaURI != "" {
		if err := fetchInto(ctx, hc, media.MediaURI, headers, media.MapRange, 0, w); err != nil {
			return fmt.Errorf("init segment: %w", err)
		}
	}
	for i, seg := range media.Segments {
		if err := fetchInto(ctx, hc, seg.URI, headers, seg.ByteRange, 0, w); err != nil {
			return fmt.Errorf("segment %d: %w", i, err)
		}
	}
	return nil
}

// contiguousSize preserves the promised byte count even when replacing
// many adjacent ranges with a single GET. A complete fragment can end at
// any earlier boundary, so the MP4 parser alone cannot detect a short body.
func contiguousSize(media hls.MediaPlaylist) int64 {
	if media.MediaURI == "" || media.MapRange == nil || media.MapRange.Offset != 0 || media.MapRange.Length <= 0 || len(media.Segments) == 0 {
		return 0
	}
	total := media.MapRange.Length
	for _, seg := range media.Segments {
		br := seg.ByteRange
		if seg.URI != media.MediaURI || br == nil || br.Offset != total || br.Length <= 0 || br.Length > math.MaxInt64-total {
			return 0
		}
		total += br.Length
	}
	return total
}

func fetchInto(ctx context.Context, hc *http.Client, rawURL string, headers map[string]string, br *hls.ByteRange, expected int64, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Del("Range")
	if br != nil {
		if br.Offset < 0 || br.Length <= 0 || br.Offset > math.MaxInt64-br.Length {
			return errors.New("download: invalid byte range")
		}
		expected = br.Length
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", br.Offset, br.Offset+br.Length-1))
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return mediahttp.Failure(resp)
	}
	if br != nil {
		if resp.StatusCode != http.StatusPartialContent {
			return errors.New("download: server ignored byte range")
		}
		if err := httprange.Validate(resp.Header.Get("Content-Range"), br.Offset, br.Length); err != nil {
			return err
		}
	} else if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Range") != "" {
		return errors.New("download: unexpected partial response")
	}
	if expected <= 0 {
		expected = resp.ContentLength
	}
	if expected == 0 || expected > 0 && resp.ContentLength >= 0 && resp.ContentLength != expected {
		return io.ErrUnexpectedEOF
	}
	var body io.Reader = resp.Body
	if expected > 0 && expected < math.MaxInt64 {
		body = io.LimitReader(body, expected+1)
	}
	n, err := io.Copy(w, body)
	if err != nil {
		return err
	}
	if n == 0 || expected > 0 && n != expected {
		return io.ErrUnexpectedEOF
	}
	return nil
}
