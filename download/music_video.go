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
	"path/filepath"
	"slices"
	"strings"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/httprange"
	"github.com/SyngUp/amcore-hiro-go/internal/mediahttp"
	"github.com/SyngUp/amcore-hiro-go/mp4"
)

const (
	musicVideoPlaylistLimit    int64 = 8 << 20
	musicVideoMaxResourceBytes int64 = 1 << 30
	// defaultMusicVideoLicenseURL matches Apple's acquireWebPlaybackLicense
	// endpoint used for FairPlay MV content keys when webPlayback omits it.
	defaultMusicVideoLicenseURL = "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense"
)

// MusicVideoClient is the account-scoped surface needed to fetch a music
// video's webPlayback manifest and FairPlay keys. *amcore.Client and
// *amcore.PlaybackAccount satisfy it.
type MusicVideoClient interface {
	WebPlaybackMusicVideo(context.Context, string) (ampapi.WebPlaybackVideo, error)
	FetchRadioKeyWithOptions(context.Context, string, []byte, amcore.RadioKeyOptions) (*amcore.KeyMaterial, error)
	FPSCertificate(context.Context) ([]byte, error)
	CDNHeaders() map[string]string
	HTTPClient() *http.Client
}

type musicVideoClassicClient interface {
	ClassicDispatch(context.Context, string) (*amcore.ClassicDispatch, error)
}

// MusicVideoOptions configures an enhanced-HLS music-video download.
type MusicVideoOptions struct {
	// VideoQuality is the maximum resolution tier: "best", "4k"/"2160p",
	// "1080p", "720p", "480p", or "sd". Empty defaults to "best". Quality is
	// an alias used when VideoQuality is empty.
	VideoQuality string
	Quality      string
	// Codec and DynamicRange select the preferred video codec and transfer
	// function (defaults: HEVC, HDR). Allow4K unlocks variants above 1080p.
	Codec        hls.VideoCodecPolicy
	DynamicRange hls.VideoDynamicRange
	Allow4K      bool
	// Hardware DRM capability gates mirror hls.MVSelectOptions. Built-in
	// FairPlay (up to 1080p HDCP=TYPE-0) is always enabled for HLS music videos.
	AllowPlayReadySL2000 bool
	AllowPlayReadySL3000 bool
	AllowWidevineL3      bool
	AllowWidevineL1      bool
	// AudioRenditionPolicy selects the independent audio rendition (default AAC stereo).
	// AudioPolicy is an alias used when AudioRenditionPolicy is empty.
	AudioRenditionPolicy hls.VideoAudioPolicy
	AudioPolicy          hls.VideoAudioPolicy
	// DisableClassicFallback prevents falling back to Classic MV assets when
	// enhanced HLS is unavailable or every HLS variant fails. By default
	// enhanced HLS is tried first and Classic acts as the final fallback.
	DisableClassicFallback bool
	// HLSURL, KeyServerURL, and CertDER optionally override the webPlayback
	// manifest fields (useful for resuming or custom transports).
	HLSURL       string
	KeyServerURL string
	CertDER      []byte
	// Headers are copied onto CDN playlist/segment requests in addition to CDNHeaders().
	Headers map[string]string
}

// MusicVideoResult describes a committed music-video download.
type MusicVideoResult struct {
	Path       string
	Bytes      int64
	Title      string
	Video      hls.VideoVariant
	Audio      hls.MediaRendition
	KeyURIs    []string
	VideoKey   string
	AudioKey   string
	Mux        *mp4.InterleavedMuxResult
	Fallback   bool
	Source     string
	PlaylistID string
}

// MusicVideo downloads a catalog music video preferring Apple's enhanced HLS
// master playlist (separate video and audio renditions, muxed into one
// faststart MP4) and falling back to Classic MV assets when HLS is unavailable
// or fails. It is an alias of [NativeMusicVideo].
func MusicVideo(ctx context.Context, c MusicVideoClient, adamID string, opts MusicVideoOptions, dst File) (*MusicVideoResult, error) {
	return NativeMusicVideo(ctx, c, adamID, opts, dst)
}

// NativeMusicVideo downloads a catalog music video preferring Apple's enhanced
// HLS master playlist using FairPlay CBCS keys (deriving ExtendedCK video keys
// when present and standard FairPlay CKC keys for audio, then muxing with
// [mp4.MuxInterleavedMP4]). When HLS is unavailable or every eligible HLS
// variant fails with a non-fatal error, NativeMusicVideo falls back to Classic
// MV assets unless [MusicVideoOptions.DisableClassicFallback] is set.
func NativeMusicVideo(ctx context.Context, c MusicVideoClient, adamID string, opts MusicVideoOptions, dst File) (_ *MusicVideoResult, err error) {
	if c == nil {
		return nil, errors.New("download: native client required")
	}
	adamID = strings.TrimSpace(adamID)
	if adamID == "" {
		return nil, errors.New("download: music video adamID required")
	}
	defer func() { err = errtext.Media(err) }()
	return nativeMusicVideo(ctx, c, adamID, opts, dst)
}

func nativeMusicVideo(ctx context.Context, c MusicVideoClient, adamID string, opts MusicVideoOptions, dst File) (*MusicVideoResult, error) {
	res, fatal, hlsErr := nativeMusicVideoHLS(ctx, c, adamID, opts, dst)
	if hlsErr == nil {
		return res, nil
	}
	if fatal || opts.DisableClassicFallback {
		return nil, hlsErr
	}
	classicClient, ok := c.(musicVideoClassicClient)
	if !ok {
		return nil, hlsErr
	}
	classicRes, classicFatal, classicErr := nativeMusicVideoClassicFallback(ctx, c, classicClient, adamID, opts, dst)
	if classicErr == nil {
		return classicRes, nil
	}
	if classicFatal {
		return nil, classicErr
	}
	return nil, fmt.Errorf("download: enhanced HLS failed (%w); classic fallback failed: %w", hlsErr, classicErr)
}

func isMusicVideoFatalError(ctx context.Context, err error) bool {
	if err == nil {
		return false
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	if errors.Is(err, amcore.ErrSessionExpired) || errors.Is(err, amcore.ErrDeviceLimitReached) {
		return true
	}
	if errors.Is(err, os.ErrExist) || errors.Is(err, os.ErrPermission) {
		return true
	}
	if _, cooldown := mediahttp.Cooldown(err); cooldown {
		return true
	}
	return false
}

type cachedAudioPlaylist struct {
	pl   hls.EncryptedMediaPlaylist
	base string
}

func nativeMusicVideoHLS(ctx context.Context, c MusicVideoClient, adamID string, opts MusicVideoOptions, dst File) (*MusicVideoResult, bool, error) {
	manifest := ampapi.WebPlaybackVideo{
		HLSPlaylistURL: strings.TrimSpace(opts.HLSURL),
		KeyServerURL:   strings.TrimSpace(opts.KeyServerURL),
	}
	if manifest.HLSPlaylistURL == "" {
		got, err := c.WebPlaybackMusicVideo(ctx, adamID)
		if err != nil {
			err = fmt.Errorf("download: webPlayback music video: %w", err)
			return nil, isMusicVideoFatalError(ctx, err), err
		}
		manifest = got
		if strings.TrimSpace(opts.KeyServerURL) != "" {
			manifest.KeyServerURL = strings.TrimSpace(opts.KeyServerURL)
		}
	}
	if strings.TrimSpace(manifest.HLSPlaylistURL) == "" {
		return nil, false, errors.New("download: webPlayback returned no music video HLS playlist")
	}
	keyServerURL := strings.TrimSpace(manifest.KeyServerURL)
	if keyServerURL == "" {
		keyServerURL = defaultMusicVideoLicenseURL
	}

	hc := c.HTTPClient()
	if hc == nil {
		hc = http.DefaultClient
	}
	if hc.Jar != nil {
		clone := *hc
		clone.Jar = nil
		hc = &clone
	}
	headers := map[string]string{"Accept": "*/*"}
	for k, v := range c.CDNHeaders() {
		headers[k] = v
	}
	for k, v := range opts.Headers {
		headers[k] = v
	}

	masterText, masterBase, err := fetchMusicVideoPlaylist(ctx, hc, manifest.HLSPlaylistURL, headers)
	if err != nil {
		err = fmt.Errorf("download: fetch music video master: %w", err)
		return nil, isMusicVideoFatalError(ctx, err), err
	}
	master, err := hls.ParseMasterPlaylist(masterText, masterBase)
	if err != nil {
		return nil, false, fmt.Errorf("download: parse music video master: %w", err)
	}

	videoQuality := strings.TrimSpace(opts.VideoQuality)
	if videoQuality == "" {
		videoQuality = strings.TrimSpace(opts.Quality)
	}
	audioPolicy := opts.AudioRenditionPolicy
	if audioPolicy == "" {
		audioPolicy = opts.AudioPolicy
	}

	variants, err := orderFairPlayMusicVideoVariants(master.Variants, videoQuality, opts)
	if err != nil {
		return nil, false, fmt.Errorf("download: select music video variant: %w", err)
	}

	type variantPair struct {
		video hls.VideoVariant
		audio hls.MediaRendition
	}
	pairs := make([]variantPair, 0, len(variants))
	seenPairs := make(map[string]struct{}, len(variants))
	for _, variant := range variants {
		rendition, ok := hls.SelectMVAudioRendition(master, variant, audioPolicy)
		if !ok || strings.TrimSpace(rendition.URI) == "" {
			rendition, ok = master.SelectAudioFor(variant)
		}
		if !ok || strings.TrimSpace(rendition.URI) == "" {
			continue
		}
		key := variant.URI + "\x00" + rendition.URI
		if _, dup := seenPairs[key]; dup {
			continue
		}
		seenPairs[key] = struct{}{}
		pairs = append(pairs, variantPair{video: variant, audio: rendition})
	}
	if len(pairs) == 0 {
		return nil, false, errors.New("download: music video HLS master has no separate audio rendition")
	}

	// Fetch the FPS certificate lazily once we know at least one HLS candidate exists.
	certDER := append([]byte(nil), opts.CertDER...)
	if len(certDER) == 0 {
		certDER, err = c.FPSCertificate(ctx)
		if err != nil {
			err = fmt.Errorf("download: music video FPS certificate: %w", err)
			return nil, isMusicVideoFatalError(ctx, err), err
		}
	}

	audioCache := make(map[string]cachedAudioPlaylist)
	materials := make(map[string]musicVideoKeyMaterial)
	var lastErr error

	for _, pair := range pairs {
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		res, fatal, attemptErr := downloadMusicVideoHLSVariant(
			ctx, c, hc, adamID, keyServerURL, certDER, headers,
			pair.video, pair.audio, audioCache, materials, dst,
		)
		if attemptErr == nil {
			return res, false, nil
		}
		if fatal {
			return nil, true, attemptErr
		}
		lastErr = attemptErr
	}

	if lastErr == nil {
		lastErr = errors.New("download: no enhanced HLS music video variant succeeded")
	}
	return nil, false, lastErr
}

func orderFairPlayMusicVideoVariants(variants []hls.VideoVariant, videoQuality string, opts MusicVideoOptions) ([]hls.VideoVariant, error) {
	if strings.EqualFold(videoQuality, "sd") {
		var cands []hls.VideoVariant
		for _, v := range variants {
			if !v.IsVideo() || strings.TrimSpace(v.URI) == "" || v.Height > 480 {
				continue
			}
			if !v.AllowsDRM(hls.FairPlayKeyFormat, false) {
				continue
			}
			cands = append(cands, v)
		}
		if len(cands) == 0 {
			return nil, fmt.Errorf("hls: no video variant matching quality %q", videoQuality)
		}
		rank := func(v hls.VideoVariant) (int, int, int, int) {
			avc := 1
			if strings.Contains(strings.ToLower(v.Codecs), "avc1") {
				avc = 0
			}
			return v.Height, v.Width, avc, v.Bandwidth
		}
		slices.SortStableFunc(cands, func(a, b hls.VideoVariant) int {
			ah, aw, aa, ab := rank(a)
			bh, bw, ba, bb := rank(b)
			if ah != bh {
				return ah - bh
			}
			if aw != bw {
				return aw - bw
			}
			if aa != ba {
				return aa - ba
			}
			return ab - bb
		})
		return cands, nil
	}
	return hls.OrderMVVideoVariants(variants, hls.MVSelectOptions{
		Quality:              videoQuality,
		Codec:                opts.Codec,
		DynamicRange:         opts.DynamicRange,
		Allow4K:              opts.Allow4K,
		AllowFairPlay:        true,
		AllowPlayReadySL2000: opts.AllowPlayReadySL2000,
		AllowPlayReadySL3000: opts.AllowPlayReadySL3000,
		AllowWidevineL3:      opts.AllowWidevineL3,
		AllowWidevineL1:      opts.AllowWidevineL1,
	})
}

func downloadMusicVideoHLSVariant(
	ctx context.Context,
	c MusicVideoClient,
	hc *http.Client,
	adamID string,
	keyServerURL string,
	certDER []byte,
	headers map[string]string,
	variant hls.VideoVariant,
	rendition hls.MediaRendition,
	audioCache map[string]cachedAudioPlaylist,
	materials map[string]musicVideoKeyMaterial,
	dst File,
) (*MusicVideoResult, bool, error) {
	videoText, videoBase, err := fetchMusicVideoPlaylist(ctx, hc, variant.URI, headers)
	if err != nil {
		err = fmt.Errorf("download: fetch video media playlist: %w", err)
		return nil, isMusicVideoFatalError(ctx, err), err
	}
	videoMedia, err := hls.ParseEncryptedMediaPlaylist(videoText, videoBase)
	if err != nil {
		return nil, false, fmt.Errorf("download: parse video media playlist: %w", err)
	}

	audioEntry, cached := audioCache[rendition.URI]
	if !cached {
		audioText, audioBase, err := fetchMusicVideoPlaylist(ctx, hc, rendition.URI, headers)
		if err != nil {
			err = fmt.Errorf("download: fetch audio media playlist: %w", err)
			return nil, isMusicVideoFatalError(ctx, err), err
		}
		audioMedia, err := hls.ParseEncryptedMediaPlaylist(audioText, audioBase)
		if err != nil {
			return nil, false, fmt.Errorf("download: parse audio media playlist: %w", err)
		}
		audioEntry = cachedAudioPlaylist{pl: audioMedia, base: audioBase}
		audioCache[rendition.URI] = audioEntry
	}
	audioMedia, audioBase := audioEntry.pl, audioEntry.base

	videoKeys := fairPlayKeyURIs(videoMedia)
	if len(videoKeys) == 0 {
		return nil, false, errors.New("download: video media playlist has no FairPlay key URI")
	}
	audioKeys := fairPlayKeyURIs(audioMedia)
	if len(audioKeys) == 0 {
		return nil, false, errors.New("download: audio media playlist has no FairPlay key URI")
	}

	// Acquire every unique key URI once across both tracks (and reuse across variants).
	allKeyURIs := make([]string, 0, len(videoKeys)+len(audioKeys))
	for _, uri := range append(append([]string(nil), videoKeys...), audioKeys...) {
		if !containsString(allKeyURIs, uri) {
			allKeyURIs = append(allKeyURIs, uri)
		}
	}
	for _, uri := range allKeyURIs {
		if _, ok := materials[uri]; ok {
			continue
		}
		km, err := c.FetchRadioKeyWithOptions(ctx, uri, certDER, amcore.RadioKeyOptions{
			KeyServerURL: keyServerURL,
			StationID:    adamID,
		})
		if err != nil {
			err = fmt.Errorf("download: acquire music video key: %w", err)
			return nil, isMusicVideoFatalError(ctx, err), err
		}
		if km == nil || km.Key == nil {
			return nil, false, fmt.Errorf("download: music video key %q returned no key material", uri)
		}
		materials[uri] = musicVideoKeyMaterial{key: km.Key.KeyBytes(), iv: km.Key.IVBytes()}
	}

	dir := filepath.Dir(dst.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, isMusicVideoFatalError(ctx, err), err
	}
	videoTmp, err := os.CreateTemp(dir, ".amcore-mv-video-*")
	if err != nil {
		return nil, isMusicVideoFatalError(ctx, err), err
	}
	videoTmpPath := videoTmp.Name()
	defer func() {
		_ = videoTmp.Close()
		_ = os.Remove(videoTmpPath)
	}()
	audioTmp, err := os.CreateTemp(dir, ".amcore-mv-audio-*")
	if err != nil {
		return nil, isMusicVideoFatalError(ctx, err), err
	}
	audioTmpPath := audioTmp.Name()
	defer func() {
		_ = audioTmp.Close()
		_ = os.Remove(audioTmpPath)
	}()

	if err := decryptMusicVideoTrack(ctx, hc, videoMedia, videoBase, headers, materials, videoKeys[0], videoTmp); err != nil {
		err = fmt.Errorf("download: video track: %w", err)
		return nil, isMusicVideoFatalError(ctx, err), err
	}
	if err := decryptMusicVideoTrack(ctx, hc, audioMedia, audioBase, headers, materials, audioKeys[0], audioTmp); err != nil {
		err = fmt.Errorf("download: audio track: %w", err)
		return nil, isMusicVideoFatalError(ctx, err), err
	}
	if err := videoTmp.Sync(); err != nil {
		return nil, isMusicVideoFatalError(ctx, err), err
	}
	if err := audioTmp.Sync(); err != nil {
		return nil, isMusicVideoFatalError(ctx, err), err
	}
	if err := videoTmp.Close(); err != nil {
		return nil, isMusicVideoFatalError(ctx, err), err
	}
	if err := audioTmp.Close(); err != nil {
		return nil, isMusicVideoFatalError(ctx, err), err
	}

	var muxRes *mp4.InterleavedMuxResult
	n, err := dst.save(ctx, func(out *os.File) error {
		vf, err := os.Open(videoTmpPath)
		if err != nil {
			return err
		}
		defer func() { _ = vf.Close() }()
		af, err := os.Open(audioTmpPath)
		if err != nil {
			return err
		}
		defer func() { _ = af.Close() }()
		var opts2 mp4.InterleavedMuxOptions
		if dst.Progress != nil {
			opts2.OnProgress = func(written, total uint64) {
				dst.Progress(int64(written), int64(total))
			}
		}
		muxRes, err = mp4.MuxInterleavedMP4(ctx, vf, af, out, opts2)
		return err
	})
	if err != nil {
		return nil, isMusicVideoFatalError(ctx, err), err
	}
	keyURIs := append(append([]string(nil), videoKeys...), audioKeys...)
	return &MusicVideoResult{
		Path:     dst.Path,
		Bytes:    n,
		Video:    variant,
		Audio:    rendition,
		KeyURIs:  keyURIs,
		VideoKey: videoKeys[0],
		AudioKey: audioKeys[0],
		Mux:      muxRes,
		Source:   "enhanced-hls",
	}, false, nil
}

func classicMusicVideoQualityCap(q string) int {
	switch strings.ToLower(strings.TrimSpace(q)) {
	case "", "best", "4k", "2160p":
		return 2160
	case "1080p":
		return 1080
	case "720p", "hdmv":
		return 720
	case "480p":
		return 480
	case "sd", "sdmv":
		return 360
	default:
		return 2160
	}
}

func classicMusicVideoAssetHeight(a classic.ClassicAsset) int {
	f := strings.ToLower(strings.TrimSpace(a.Flavor))
	switch f {
	case "1080p":
		return 1080
	case "hdmv", "720p":
		return 720
	case "480p":
		return 480
	case "sdmv", "sd":
		return 360
	default:
		switch {
		case strings.Contains(f, "2160") || strings.Contains(f, "4k"):
			return 2160
		case strings.Contains(f, "1080"):
			return 1080
		case strings.Contains(f, "720"):
			return 720
		case strings.Contains(f, "480"):
			return 480
		default:
			return 1080
		}
	}
}

func classicMusicVideoQualityArg(q string) string {
	switch strings.ToLower(strings.TrimSpace(q)) {
	case "", "best", "4k", "2160p":
		return "best"
	default:
		return strings.ToLower(strings.TrimSpace(q))
	}
}

func nativeMusicVideoClassicFallback(
	ctx context.Context,
	c MusicVideoClient,
	classicClient musicVideoClassicClient,
	adamID string,
	opts MusicVideoOptions,
	dst File,
) (*MusicVideoResult, bool, error) {
	disp, err := classicClient.ClassicDispatch(ctx, adamID)
	if err != nil {
		return nil, isMusicVideoFatalError(ctx, err), err
	}
	if disp == nil || len(disp.Assets) == 0 {
		return nil, false, amcore.ErrNoClassicAssets
	}
	videoQuality := strings.TrimSpace(opts.VideoQuality)
	if videoQuality == "" {
		videoQuality = strings.TrimSpace(opts.Quality)
	}
	maxHeight := classicMusicVideoQualityCap(videoQuality)
	var videos []classic.ClassicAsset
	for _, a := range disp.Assets {
		if a.IsVideo() && strings.TrimSpace(a.URL) != "" && len(a.Sinfs) > 0 && classicMusicVideoAssetHeight(a) <= maxHeight {
			videos = append(videos, a)
		}
	}
	if len(videos) == 0 {
		return nil, false, amcore.ErrNoClassicAssets
	}
	ordered, err := classic.OrderClassicAssets(videos, classicMusicVideoQualityArg(videoQuality), true)
	if err != nil {
		return nil, false, err
	}

	hc := c.HTTPClient()
	if hc != nil && hc.Jar != nil {
		clone := *hc
		clone.Jar = nil
		hc = &clone
	}
	assetHC := classicHTTPClient(hc)
	headers := map[string]string{"User-Agent": c.CDNHeaders()["User-Agent"]}
	for k, v := range opts.Headers {
		headers[k] = v
	}

	var lastErr error
	for _, asset := range ordered {
		if err := ctx.Err(); err != nil {
			return nil, true, err
		}
		keys, err := disp.DeriveKeys(asset, true)
		if err != nil {
			lastErr = err
			continue
		}
		if _, hasVideo := keys["video"]; !hasVideo {
			lastErr = fmt.Errorf("download: classic video asset %q missing video track key", asset.Flavor)
			continue
		}
		data, err := fetchClassicAsset(ctx, assetHC, asset.URL, headers, asset.FileSize, dst.Progress)
		if err != nil {
			if isMusicVideoFatalError(ctx, err) {
				return nil, true, err
			}
			lastErr = err
			continue
		}
		verify := classic.VerifyClassicChunks(data, asset.Chunks, asset.MD5, asset.FileSize)
		if !verify.OK {
			lastErr = fmt.Errorf("download: classic asset verification failed: %s", strings.Join(verify.Errors, "; "))
			continue
		}
		n, err := dst.save(ctx, func(out *os.File) error {
			if _, err := classic.DecryptMP4Stream(ctx, bytes.NewReader(data), out, keys, classic.DecryptStreamOptions{}); err != nil {
				return err
			}
			if dst.Progress != nil {
				dst.Progress(int64(len(data)), int64(len(data)))
			}
			return nil
		})
		if err != nil {
			if strings.Contains(err.Error(), "classic:") {
				lastErr = err
				continue
			}
			return nil, isMusicVideoFatalError(ctx, err), err
		}
		title := disp.Title
		if title == "" {
			title = asset.Title()
		}
		return &MusicVideoResult{
			Path:     dst.Path,
			Bytes:    n,
			Title:    title,
			Fallback: true,
			Source:   "classic",
		}, false, nil
	}
	if lastErr == nil {
		lastErr = errors.New("download: classic video assets failed")
	}
	return nil, false, lastErr
}

type musicVideoKeyMaterial struct {
	key []byte
	iv  []byte
}

// fetchMusicVideoPlaylist fetches a playlist and returns its body and the
// final (post-redirect) base URL used to resolve relative references.
func fetchMusicVideoPlaylist(ctx context.Context, hc *http.Client, rawURL string, headers map[string]string) (string, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return "", "", mediahttp.Failure(resp)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, musicVideoPlaylistLimit+1))
	if err != nil {
		return "", "", err
	}
	if int64(len(raw)) > musicVideoPlaylistLimit {
		return "", "", fmt.Errorf("playlist exceeds %d bytes", musicVideoPlaylistLimit)
	}
	base := rawURL
	if resp.Request != nil && resp.Request.URL != nil {
		base = resp.Request.URL.String()
	}
	return string(raw), base, nil
}

func fairPlayKeyURIs(pl hls.EncryptedMediaPlaylist) []string {
	var out []string
	for _, k := range pl.Keys {
		if strings.EqualFold(k.Format, hls.FairPlayKeyFormat) && strings.TrimSpace(k.URI) != "" && !containsString(out, k.URI) {
			out = append(out, k.URI)
		}
	}
	for _, seg := range pl.Segments {
		uri := segmentKeyURI(seg, hls.FairPlayKeyFormat)
		if uri != "" && !containsString(out, uri) {
			out = append(out, uri)
		}
	}
	return out
}

func segmentKeyURI(seg hls.Segment, format string) string {
	if k, ok := seg.KeyFor(format); ok && strings.TrimSpace(k.URI) != "" {
		return strings.TrimSpace(k.URI)
	}
	return strings.TrimSpace(seg.KeyURI)
}

func containsString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func decryptMusicVideoTrack(ctx context.Context, hc *http.Client, pl hls.EncryptedMediaPlaylist, baseURL string, headers map[string]string, materials map[string]musicVideoKeyMaterial, defaultKeyURI string, out *os.File) error {
	if strings.TrimSpace(pl.InitURI) == "" {
		return errors.New("media playlist has no EXT-X-MAP init segment")
	}
	initBytes, err := fetchMusicVideoResource(ctx, hc, pl.InitURI, headers, pl.InitRange)
	if err != nil {
		return fmt.Errorf("init segment: %w", err)
	}
	cleanInit, encInfo, err := mp4.PrepareInitBytes(initBytes)
	if err != nil {
		return err
	}
	if _, err := out.Write(cleanInit); err != nil {
		return err
	}
	decrypters := make(map[string]mp4.SampleDecrypter, len(materials))
	for keyURI, mat := range materials {
		dec, err := mp4.NewSampleDecrypterWithIV(encInfo, mat.key, mat.iv)
		if err != nil {
			return fmt.Errorf("key %q: %w", keyURI, err)
		}
		decrypters[keyURI] = dec
	}
	for i, seg := range pl.Segments {
		if err := ctx.Err(); err != nil {
			return err
		}
		keyURI := segmentKeyURI(seg, hls.FairPlayKeyFormat)
		if keyURI == "" {
			keyURI = defaultKeyURI
		}
		dec := decrypters[keyURI]
		if dec == nil {
			return fmt.Errorf("segment %d: no key material for %q", i, keyURI)
		}
		segBytes, err := fetchMusicVideoResource(ctx, hc, seg.URI, headers, seg.ByteRange)
		if err != nil {
			return fmt.Errorf("segment %d: %w", i, err)
		}
		input := make([]byte, 0, len(initBytes)+len(segBytes))
		input = append(input, initBytes...)
		input = append(input, segBytes...)
		var decrypted bytes.Buffer
		if err := mp4.DecryptStream(ctx, bytes.NewReader(input), &decrypted, func(int, bool) (mp4.SampleDecrypter, error) {
			return dec, nil
		}, mp4.StreamOptions{Mode: mp4.OutputPassthrough}); err != nil {
			return fmt.Errorf("segment %d decrypt: %w", i, err)
		}
		frag := decrypted.Bytes()
		offset, err := afterMoov(frag)
		if err != nil {
			return fmt.Errorf("segment %d: %w", i, err)
		}
		if _, err := out.Write(frag[offset:]); err != nil {
			return err
		}
	}
	return nil
}

// afterMoov returns the offset immediately after the first top-level moov box,
// skipping the plaintext init segment that DecryptStream emits per call.
func afterMoov(data []byte) (int, error) {
	off := 0
	for off+8 <= len(data) {
		size := uint64(beUint32(data[off : off+4]))
		hdr := 8
		if size == 1 {
			if off+16 > len(data) {
				break
			}
			size = beUint64(data[off+8 : off+16])
			hdr = 16
		} else if size == 0 {
			size = uint64(len(data) - off)
		}
		if size < uint64(hdr) || size > uint64(len(data)-off) {
			return 0, fmt.Errorf("invalid decrypted box header at %d", off)
		}
		typ := string(data[off+4 : off+8])
		off += int(size)
		if typ == "moov" {
			return off, nil
		}
	}
	return 0, errors.New("decrypted segment has no init moov box")
}

func beUint32(b []byte) uint32 {
	return uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
}

func beUint64(b []byte) uint64 {
	return uint64(beUint32(b[0:4]))<<32 | uint64(beUint32(b[4:8]))
}

func fetchMusicVideoResource(ctx context.Context, hc *http.Client, rawURL string, headers map[string]string, br *hls.ByteRange) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Del("Range")
	if br != nil {
		if br.Offset < 0 || br.Length <= 0 || br.Offset > math.MaxInt64-br.Length {
			return nil, errors.New("download: invalid music video byte range")
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", br.Offset, br.Offset+br.Length-1))
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusPartialContent:
		if br == nil {
			return nil, errors.New("download: unexpected partial response for full music video resource")
		}
		if err := httprange.Validate(resp.Header.Get("Content-Range"), br.Offset, br.Length); err != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, br.Length+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) != br.Length {
			return nil, io.ErrUnexpectedEOF
		}
		return data, nil
	case http.StatusOK:
		var body io.Reader = resp.Body
		if br != nil {
			if br.Offset > 0 {
				if _, err := io.CopyN(io.Discard, body, br.Offset); err != nil {
					if errors.Is(err, io.EOF) {
						return nil, io.ErrUnexpectedEOF
					}
					return nil, err
				}
			}
			data, err := io.ReadAll(io.LimitReader(body, br.Length+1))
			if err != nil {
				return nil, err
			}
			if int64(len(data)) != br.Length {
				return nil, io.ErrUnexpectedEOF
			}
			return data, nil
		}
		data, err := io.ReadAll(io.LimitReader(body, musicVideoMaxResourceBytes+1))
		if err != nil {
			return nil, err
		}
		if int64(len(data)) > musicVideoMaxResourceBytes {
			return nil, fmt.Errorf("music video resource exceeds %d bytes", musicVideoMaxResourceBytes)
		}
		return data, nil
	default:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		return nil, mediahttp.Failure(resp)
	}
}
