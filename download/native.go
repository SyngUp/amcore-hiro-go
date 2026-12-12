package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	amcore "github.com/SyngUp/amcore-hiro-go"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/hls"
	"github.com/SyngUp/amcore-hiro-go/internal/errtext"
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
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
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
	if isContiguousSingleFile(media) {
		return fetchInto(ctx, hc, media.MediaURI, headers, nil, w)
	}
	if media.MediaURI != "" {
		if err := fetchInto(ctx, hc, media.MediaURI, headers, media.MapRange, w); err != nil {
			return fmt.Errorf("init segment: %w", err)
		}
	}
	for i, seg := range media.Segments {
		if err := fetchInto(ctx, hc, seg.URI, headers, seg.ByteRange, w); err != nil {
			return fmt.Errorf("segment %d: %w", i, err)
		}
	}
	return nil
}

func isContiguousSingleFile(media hls.MediaPlaylist) bool {
	if media.MediaURI == "" || media.MapRange == nil || len(media.Segments) == 0 {
		return false
	}
	if media.MapRange.HasOffset && media.MapRange.Offset != 0 {
		return false
	}
	expectedOff := media.MapRange.Length
	for _, seg := range media.Segments {
		if seg.URI != media.MediaURI || seg.ByteRange == nil {
			return false
		}
		if seg.ByteRange.HasOffset && seg.ByteRange.Offset != expectedOff {
			return false
		}
		expectedOff += seg.ByteRange.Length
	}
	return true
}

func fetchInto(ctx context.Context, hc *http.Client, rawURL string, headers map[string]string, br *hls.ByteRange, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if br != nil && br.Length > 0 {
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
	if br != nil && br.Length > 0 {
		if resp.StatusCode != http.StatusPartialContent || !strings.HasPrefix(resp.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-%d/", br.Offset, br.Offset+br.Length-1)) {
			return errors.New("download: unexpected byte range")
		}
		_, err = io.CopyN(w, resp.Body, br.Length)
		return err
	}
	_, err = io.Copy(w, resp.Body)
	return err
}
