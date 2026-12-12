package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strings"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
	"github.com/SyngUp/amcore-hiro-go/internal/httprange"
	"github.com/SyngUp/amcore-hiro-go/mp4"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

// Native downloads a catalog song using a single authenticated client and
// a concrete HLS codec (including ALAC, AC-3 or EC-3). Use amsdk.Download
// for automatic tier selection, library uploads and account routing.
func Native(ctx context.Context, c *amcore.Client, adamID, quality string, dst File) (_ *Result, err error) {
	defer func() { err = errtext.Media(err) }()
	if quality == "" {
		quality = "alac"
	}
	codec, selOpts := resolveQuality(quality)

	disp, err := c.Dispatch(ctx, adamID)
	if err != nil {
		return nil, err
	}
	cdnHdrs := c.CDNHeaders()
	hc := c.HTTPClient()

	masterBody, err := fetchText(ctx, hc, disp.MasterURL, cdnHdrs)
	if err != nil {
		return nil, fmt.Errorf("amcore: fetch master playlist: %w", err)
	}
	variants := hls.ParseAudioMaster(masterBody, disp.MasterURL)
	variant, err := hls.SelectAudioVariant(variants, codec, selOpts)
	if err != nil {
		return nil, fmt.Errorf("amcore: select %s variant: %w", quality, err)
	}

	mediaBody, err := fetchText(ctx, hc, variant.URI, cdnHdrs)
	if err != nil {
		return nil, fmt.Errorf("amcore: fetch media playlist: %w", err)
	}
	media, err := hls.ParseMediaPlaylist(mediaBody, variant.URI)
	if err != nil {
		return nil, fmt.Errorf("amcore: parse media playlist: %w", err)
	}

	var uniqueURIs []string
	seen := map[string]bool{}
	for _, seg := range media.Segments {
		if seg.KeyURI != "" && !seen[seg.KeyURI] {
			seen[seg.KeyURI] = true
			uniqueURIs = append(uniqueURIs, seg.KeyURI)
		}
	}
	if len(uniqueURIs) == 0 {
		for _, k := range media.Keys {
			if k != "" && !seen[k] {
				seen[k] = true
				uniqueURIs = append(uniqueURIs, k)
			}
		}
	}
	if len(uniqueURIs) == 0 {
		return nil, errors.New("amcore: media playlist has no FairPlay key URI")
	}

	decrypters := make(map[string]mp4.SampleDecrypter, len(uniqueURIs))
	for _, uri := range uniqueURIs {
		reqAdam := adamID
		if uri == hls.PrefetchKey {
			reqAdam = amcore.PrefetchAdamID
		}
		km, err := c.FetchKey(ctx, reqAdam, uri)
		if err != nil && reqAdam == amcore.PrefetchAdamID {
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

	keySource := func(sdi int, _ bool) (mp4.SampleDecrypter, error) {
		if sdi >= 1 && sdi <= len(media.Keys) {
			if d, ok := decrypters[media.Keys[sdi-1]]; ok {
				return d, nil
			}
		}
		if sdi >= 1 && sdi <= len(uniqueURIs) {
			if d, ok := decrypters[uniqueURIs[sdi-1]]; ok {
				return d, nil
			}
		}
		return decrypters[uniqueURIs[len(uniqueURIs)-1]], nil
	}

	n, err := dst.save(ctx, func(out *os.File) error {
		transfer, cancel := context.WithCancel(ctx)
		defer cancel()
		r := openHLSByteStream(transfer, hc, media, cdnHdrs)
		defer r.Close()
		w := &progressWriter{w: out, progress: dst.Progress}
		return mp4.DecryptStream(transfer, r, w, keySource, mp4.StreamOptions{
			Mode: mp4.OutputPassthrough, DurationSeconds: media.Duration, Check: mp4.PlausibilityChecker(codec),
		})
	})
	if err != nil {
		return nil, err
	}
	actual := codec
	if codec == hls.CodecALAC {
		actual = "lossless"
		if variant.SampleRate > 48000 {
			actual = "hires"
		}
	}
	return &Result{Path: dst.Path, Bytes: n, Title: disp.Title, Selection: playback.SelectionResult{
		RequestedQuality: quality, ActualQuality: actual, Codec: codec, SampleRate: variant.SampleRate, BitDepth: variant.BitDepth, BitRate: variant.BitRate(),
	}}, nil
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

func fetchText(ctx context.Context, hc *http.Client, rawURL string, headers map[string]string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", ampapi.RequestError{StatusCode: resp.StatusCode}
	}
	const maxPlaylist = 8 << 20
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxPlaylist+1))
	if len(raw) > maxPlaylist {
		return "", errors.New("download: playlist too large")
	}
	if err != nil {
		return "", err
	}
	return string(raw), nil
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
		return ampapi.RequestError{StatusCode: resp.StatusCode}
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
