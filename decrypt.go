package amcore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/AMDL-Web/amcore-go/hls"
	"github.com/AMDL-Web/amcore-go/mp4"
)

var (
	digitsRe = regexp.MustCompile(`^\d+$`)
	pathIDRe = regexp.MustCompile(`/(\d+)(?:$|[/?#])`)
)

// ParseAdamID extracts a numeric Apple Music track adamId from either a bare
// numeric ID or an Apple Music URL.
func ParseAdamID(input string) (string, error) {
	s := strings.TrimSpace(input)
	if s == "" {
		return "", errors.New("amcore: empty track URL or adamId")
	}
	if digitsRe.MatchString(s) {
		return s, nil
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("amcore: parse link %q: %w", input, err)
	}
	if iParam := strings.TrimSpace(u.Query().Get("i")); digitsRe.MatchString(iParam) {
		return iParam, nil
	}
	matches := pathIDRe.FindAllStringSubmatch(u.Path, -1)
	if len(matches) > 0 {
		return matches[len(matches)-1][1], nil
	}
	return "", fmt.Errorf("amcore: cannot extract numeric adamId from %q", input)
}

// DownloadResult summarizes a completed DownloadAndDecrypt call.
type DownloadResult struct {
	AdamID     string
	Title      string
	Quality    string
	Variant    hls.AudioVariant
	KeyURIs    []string
	OutputPath string
	Bytes      int64
}

// DownloadAndDecrypt resolves adamID via subPlaybackDispatch, selects the
// requested audio quality ("alac", "hires", "lossless", "aac", "he", "atmos",
// "aac-binaural", "aac-downmix"), acquires FairPlay keys via SPC/CKC, and
// streams decrypted fragmented MP4 to outPath using hardware-accelerated
// fairplay + mp4 decryption.
func (c *Client) DownloadAndDecrypt(ctx context.Context, adamID, quality, outPath string) (*DownloadResult, error) {
	if quality == "" {
		quality = "alac"
	}
	codec, selOpts := resolveQuality(quality)

	disp, err := c.Dispatch(ctx, adamID)
	if err != nil {
		return nil, err
	}
	cdnHdrs := c.CDNHeaders()

	masterBody, err := c.fetchText(ctx, disp.MasterURL, cdnHdrs)
	if err != nil {
		return nil, fmt.Errorf("amcore: fetch master playlist: %w", err)
	}
	variants := hls.ParseAudioMaster(masterBody, disp.MasterURL)
	variant, err := hls.SelectAudioVariant(variants, codec, selOpts)
	if err != nil {
		return nil, fmt.Errorf("amcore: select %s variant: %w", quality, err)
	}

	mediaBody, err := c.fetchText(ctx, variant.URI, cdnHdrs)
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
			reqAdam = PrefetchAdamID
		}
		km, err := c.FetchKey(ctx, reqAdam, uri)
		if err != nil && reqAdam == PrefetchAdamID {
			km, err = c.FetchKey(ctx, adamID, uri)
		}
		if err != nil {
			return nil, fmt.Errorf("amcore: acquire key %s: %w", uri, err)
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

	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil && filepath.Dir(outPath) != "." {
		return nil, err
	}
	tmpPath := outPath + ".part"
	outFile, err := os.Create(tmpPath)
	if err != nil {
		return nil, err
	}

	streamReader := c.openHLSByteStream(ctx, media, cdnHdrs)
	defer streamReader.Close()

	decErr := mp4.DecryptStream(ctx, streamReader, outFile, keySource, mp4.StreamOptions{
		Mode:            mp4.OutputPassthrough,
		DurationSeconds: media.Duration,
		Check:           mp4.PlausibilityChecker(codec),
	})
	closeErr := outFile.Close()
	if decErr != nil {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("amcore: decrypt stream: %w", decErr)
	}
	if closeErr != nil {
		_ = os.Remove(tmpPath)
		return nil, closeErr
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		_ = os.Remove(tmpPath)
		return nil, err
	}
	st, err := os.Stat(outPath)
	if err != nil {
		return nil, err
	}
	return &DownloadResult{
		AdamID:     adamID,
		Title:      disp.Title,
		Quality:    quality,
		Variant:    variant,
		KeyURIs:    uniqueURIs,
		OutputPath: outPath,
		Bytes:      st.Size(),
	}, nil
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

func (c *Client) fetchText(ctx context.Context, rawURL string, headers map[string]string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d for %s", resp.StatusCode, rawURL)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (c *Client) openHLSByteStream(ctx context.Context, media hls.MediaPlaylist, headers map[string]string) io.ReadCloser {
	pr, pw := io.Pipe()
	go func() {
		err := c.streamHLS(ctx, media, headers, pw)
		_ = pw.CloseWithError(err)
	}()
	return pr
}

func (c *Client) streamHLS(ctx context.Context, media hls.MediaPlaylist, headers map[string]string, w io.Writer) error {
	if isContiguousSingleFile(media) {
		return c.fetchInto(ctx, media.MediaURI, headers, nil, w)
	}
	if media.MediaURI != "" {
		if err := c.fetchInto(ctx, media.MediaURI, headers, media.MapRange, w); err != nil {
			return fmt.Errorf("init segment: %w", err)
		}
	}
	for i, seg := range media.Segments {
		if err := c.fetchInto(ctx, seg.URI, headers, seg.ByteRange, w); err != nil {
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

func (c *Client) fetchInto(ctx context.Context, rawURL string, headers map[string]string, br *hls.ByteRange, w io.Writer) error {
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
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		return fmt.Errorf("HTTP %d for %s", resp.StatusCode, rawURL)
	}
	_, err = io.Copy(w, resp.Body)
	return err
}
