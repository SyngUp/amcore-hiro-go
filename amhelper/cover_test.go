package amhelper

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func TestBlobstoreCoverName(t *testing.T) {
	tests := []struct {
		raw  string
		want string
		ok   bool
	}{
		{
			raw:  "https://store-030.blobstore.apple.com/sq/51/94/cc/5194CCF7-8d6a-655b-b9e2-00ef5180ed89/image?X-Amz=1",
			want: "5194ccf7-8d6a-655b-b9e2-00ef5180ed89",
			ok:   true,
		},
		{
			raw:  "https://is1-ssl.blobstore.apple.com/12345678-1234-5678-9abc-123456789abc/image",
			want: "12345678-1234-5678-9abc-123456789abc",
			ok:   true,
		},
		{
			raw: "http://store-030.blobstore.apple.com/12345678-1234-5678-9abc-123456789abc/image",
			ok:  false,
		},
		{
			raw: "https://blobstore.apple.com/12345678-1234-5678-9abc-123456789abc/image",
			ok:  false,
		},
		{
			raw: "https://evil-blobstore.apple.com/12345678-1234-5678-9abc-123456789abc/image",
			ok:  false,
		},
		{
			raw: "https://store-030.blobstore.apple.com/12345678-1234-5678-9abc-123456789abc/other",
			ok:  false,
		},
		{
			raw: "https://store-030.blobstore.apple.com/not-a-uuid/image",
			ok:  false,
		},
	}

	for _, tc := range tests {
		got, ok := BlobstoreCoverName(tc.raw)
		if ok != tc.ok || got != tc.want {
			t.Errorf("BlobstoreCoverName(%q) = (%q, %v), want (%q, %v)", tc.raw, got, ok, tc.want, tc.ok)
		}
	}
}

func makeRIFFChunk(fourCC string, payload []byte) []byte {
	out := make([]byte, 0, 8+len(payload)+1)
	out = append(out, fourCC...)
	out = binary.LittleEndian.AppendUint32(out, uint32(len(payload)))
	out = append(out, payload...)
	if len(payload)&1 == 1 {
		out = append(out, 0)
	}
	return out
}

func makeWebPContainer(chunks ...[]byte) []byte {
	body := []byte("WEBP")
	for _, c := range chunks {
		body = append(body, c...)
	}
	out := binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body)))
	return append(out, body...)
}

func makeANMFChunk(wMinus1, hMinus1 uint32, subchunks ...[]byte) []byte {
	hdr := make([]byte, 16)
	hdr[6] = byte(wMinus1)
	hdr[7] = byte(wMinus1 >> 8)
	hdr[8] = byte(wMinus1 >> 16)
	hdr[9] = byte(hMinus1)
	hdr[10] = byte(hMinus1 >> 8)
	hdr[11] = byte(hMinus1 >> 16)
	for _, c := range subchunks {
		hdr = append(hdr, c...)
	}
	return makeRIFFChunk("ANMF", hdr)
}

func TestStillCover(t *testing.T) {
	// Non-WebP input is returned unchanged.
	raw := []byte("not-a-webp-jpeg-payload")
	if !bytes.Equal(StillCover(raw), raw) {
		t.Fatal("non-WebP input was modified")
	}

	// Static WebP (no ANMF) is returned unchanged.
	staticVP8L := makeWebPContainer(makeRIFFChunk("VP8L", []byte{0x2f, 1, 2, 3, 4}))
	if !bytes.Equal(StillCover(staticVP8L), staticVP8L) {
		t.Fatal("static WebP was modified")
	}

	// Animated WebP with VP8L first frame -> still WebP containing VP8L.
	vp8lChunk := makeRIFFChunk("VP8L", []byte{0x2f, 0xaa, 0xbb, 0xcc, 0xdd}) // odd length -> padded
	animVP8L := makeWebPContainer(
		makeRIFFChunk("VP8X", []byte{0x02, 0, 0, 0, 99, 0, 0, 99, 0, 0}),
		makeRIFFChunk("ANIM", []byte{0, 0, 0, 0, 0, 0}),
		makeANMFChunk(99, 99, vp8lChunk),
		makeANMFChunk(99, 99, makeRIFFChunk("VP8L", []byte{0x2f, 1, 2, 3})),
	)
	stillL := StillCover(animVP8L)
	wantL := makeWebPContainer(vp8lChunk)
	if !bytes.Equal(stillL, wantL) {
		t.Fatalf("StillCover(animVP8L) mismatch:\n got: %x\nwant: %x", stillL, wantL)
	}

	// Animated WebP with plain VP8 first frame -> still WebP containing VP8.
	vp8Chunk := makeRIFFChunk("VP8 ", []byte{0x9d, 0x01, 0x2a, 0x10, 0x20, 0x30})
	animVP8 := makeWebPContainer(
		makeRIFFChunk("VP8X", []byte{0x02, 0, 0, 0, 49, 0, 0, 49, 0, 0}),
		makeANMFChunk(49, 49, vp8Chunk),
	)
	stillVP8 := StillCover(animVP8)
	wantVP8 := makeWebPContainer(vp8Chunk)
	if !bytes.Equal(stillVP8, wantVP8) {
		t.Fatalf("StillCover(animVP8) mismatch:\n got: %x\nwant: %x", stillVP8, wantVP8)
	}

	// Animated WebP with ALPH + VP8 -> still WebP with VP8X (alpha flag 0x10 + dims) + ALPH + VP8.
	alphChunk := makeRIFFChunk("ALPH", []byte{0x00, 0xff, 0x80}) // odd length -> padded
	animAlpha := makeWebPContainer(
		makeRIFFChunk("VP8X", []byte{0x12, 0, 0, 0, 0x20, 0x01, 0, 0x40, 0x02, 0}),
		makeANMFChunk(0x0120, 0x0240, alphChunk, vp8Chunk),
	)
	stillAlpha := StillCover(animAlpha)
	wantVP8X := makeRIFFChunk("VP8X", []byte{0x10, 0, 0, 0, 0x20, 0x01, 0, 0x40, 0x02, 0})
	wantAlpha := makeWebPContainer(wantVP8X, alphChunk, vp8Chunk)
	if !bytes.Equal(stillAlpha, wantAlpha) {
		t.Fatalf("StillCover(animAlpha) mismatch:\n got: %x\nwant: %x", stillAlpha, wantAlpha)
	}

	// Truncated ANMF does not panic and returns original data.
	truncated := makeWebPContainer(makeRIFFChunk("ANMF", []byte{1, 2, 3}))
	if !bytes.Equal(StillCover(truncated), truncated) {
		t.Fatal("truncated ANMF should be returned unchanged")
	}
}

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 120, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestServerLazyCoverGetSingleFlightAndWhitelist(t *testing.T) {
	pngBytes := makeTestPNG(t, 1200, 1200)
	var hits atomic.Int32
	gate := make(chan struct{})
	started := make(chan struct{}, 1)

	mockBlob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		select {
		case started <- struct{}{}:
		default:
		}
		<-gate
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer mockBlob.Close()

	coversDir := t.TempDir()
	srv, err := StartInProcess(Config{Covers: coversDir, Apple: mockBlob.URL})
	if err != nil {
		t.Fatalf("StartInProcess: %v", err)
	}
	defer srv.Close()

	client := &http.Client{Transport: srv.WrapTransport(nil)}

	const (
		coverUUID1 = "12345678-1234-5678-9abc-123456789abc"
		coverUUID2 = "abcdef01-2345-6789-abcd-ef0123456789"
	)
	blobURL1 := "https://store-037.blobstore.apple.com/sq/" + coverUUID1 + "/image?sig=1"
	blobURL2 := "https://store-037.blobstore.apple.com/sq/" + coverUUID2 + "/image?sig=2"

	// Whitelist rejects non-blobstore URLs and unsafe names.
	if srv.RegisterCover(coverUUID1, "https://evil.example.com/pic.jpg") {
		t.Fatal("RegisterCover accepted non-blobstore URL")
	}
	if srv.RegisterCover("../escape", blobURL1) {
		t.Fatal("RegisterCover accepted path traversal name")
	}
	if n := srv.RegisterCovers(map[string]string{
		coverUUID1: blobURL1,
		"bad/name": blobURL1,
		coverUUID2: "http://store-037.blobstore.apple.com/insecure/image",
	}); n != 1 {
		t.Fatalf("RegisterCovers registered %d, want 1", n)
	}

	// Launch 8 concurrent GETs for the same registered cover; verify single-flight.
	const callers = 8
	var wg sync.WaitGroup
	errs := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := client.Get(srv.CoverURL(coverUUID1))
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errs <- os.ErrInvalid
				return
			}
			if cc := resp.Header.Get("Cache-Control"); cc != "private, max-age=86400" {
				t.Errorf("Cache-Control = %q, want private, max-age=86400", cc)
			}
			img, err := jpeg.Decode(resp.Body)
			if err != nil {
				errs <- err
				return
			}
			if img.Bounds().Dx() != coverWidth || img.Bounds().Dy() != coverWidth {
				t.Errorf("dimensions = %v, want %dx%d", img.Bounds(), coverWidth, coverWidth)
			}
		}()
	}

	<-started
	close(gate)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent GET cover failed: %v", err)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("upstream blobstore hits = %d, want 1 (single-flight)", got)
	}

	// Cached file on disk uses canonical cover-<uuid>.jpg name; next GET skips upstream.
	if _, err := os.Stat(filepath.Join(coversDir, "cover-"+coverUUID1+".jpg")); err != nil {
		t.Fatalf("expected disk cache file: %v", err)
	}
	resp, err := client.Get(srv.CoverURL(coverUUID1))
	if err != nil {
		t.Fatalf("cached GET: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || hits.Load() != 1 {
		t.Fatalf("cached GET status=%d hits=%d, want 200 / 1", resp.StatusCode, hits.Load())
	}

	// Unregistered cover without ?url= returns 404.
	notFoundResp, err := client.Get(srv.CoverURL(coverUUID2))
	if err != nil {
		t.Fatalf("unregistered GET: %v", err)
	}
	_ = notFoundResp.Body.Close()
	if notFoundResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unregistered GET status = %d, want 404", notFoundResp.StatusCode)
	}

	// Non-blobstore ?url= returns 400.
	badURLResp, err := client.Get(srv.CoverURL(coverUUID2) + "?url=" + url.QueryEscape("https://evil.example/img"))
	if err != nil {
		t.Fatalf("bad ?url= GET: %v", err)
	}
	_ = badURLResp.Body.Close()
	if badURLResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("bad ?url= GET status = %d, want 400", badURLResp.StatusCode)
	}

	// Valid ?url= fetches lazily and caches.
	qResp, err := client.Get(srv.CoverURL(coverUUID2) + "?url=" + url.QueryEscape(blobURL2))
	if err != nil {
		t.Fatalf("query ?url= GET: %v", err)
	}
	_ = qResp.Body.Close()
	if qResp.StatusCode != http.StatusOK || hits.Load() != 2 {
		t.Fatalf("query ?url= GET status=%d hits=%d, want 200 / 2", qResp.StatusCode, hits.Load())
	}
}

func TestCoverServerAndCoverHandler(t *testing.T) {
	pngBytes := makeTestPNG(t, 800, 800)
	mockBlob := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write(pngBytes)
	}))
	defer mockBlob.Close()

	baseURL, err := url.Parse(mockBlob.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	standInClient := &http.Client{
		Transport: standInTransport{base: baseURL, next: http.DefaultTransport},
	}

	// 1. Standalone TCP CoverServer.
	cs, err := StartCoverServer(t.TempDir(), standInClient)
	if err != nil {
		t.Fatalf("StartCoverServer: %v", err)
	}
	defer cs.Close()

	if cs.Port() <= 0 || len(cs.Secret()) != 32 {
		t.Fatalf("unexpected CoverServer port=%d secret=%q", cs.Port(), cs.Secret())
	}
	const name = "playlist-1.jpg"
	blobLink := "https://store-031.blobstore.apple.com/sq/12345678-1234-5678-9abc-123456789abc/image?sig=1"
	if !cs.RegisterCover(name, blobLink) {
		t.Fatal("CoverServer.RegisterCover returned false")
	}
	resp, err := http.Get(cs.CoverURL(name))
	if err != nil {
		t.Fatalf("CoverServer GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("CoverServer GET status = %d, want 200", resp.StatusCode)
	}
	if cc := resp.Header.Get("Cache-Control"); cc != "private, max-age=86400" {
		t.Fatalf("Cache-Control = %q", cc)
	}
	img, err := jpeg.Decode(resp.Body)
	if err != nil {
		t.Fatalf("decode JPEG: %v", err)
	}
	if img.Bounds().Dx() != coverWidth {
		t.Fatalf("width = %d, want %d", img.Bounds().Dx(), coverWidth)
	}

	// 2. Standalone CoverHandler via NewInProcessRoundTripper (no TCP).
	ch := NewCoverHandler(t.TempDir(), standInClient)
	defer ch.Close()
	if ch.RegisterCovers(map[string]string{name: blobLink}) != 1 {
		t.Fatal("CoverHandler.RegisterCovers failed")
	}
	inProcClient := &http.Client{Transport: NewInProcessRoundTripper(ch)}
	hResp, err := inProcClient.Get("http://" + InProcessHost + "/cover/" + name)
	if err != nil {
		t.Fatalf("CoverHandler in-process GET: %v", err)
	}
	defer hResp.Body.Close()
	if hResp.StatusCode != http.StatusOK {
		t.Fatalf("CoverHandler status = %d, want 200", hResp.StatusCode)
	}
	if _, err := io.ReadAll(hResp.Body); err != nil {
		t.Fatalf("read body: %v", err)
	}
}

func TestCoverServesOnlyCompleteRegularFiles(t *testing.T) {
	t.Parallel()
	c := newCovers(t.Context(), t.TempDir(), nil)
	const name = "cover.jpg"
	path := filepath.Join(c.dir, name)
	get := func(method, header, value string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "/cover/"+name, nil)
		r.SetPathValue("name", name)
		if header != "" {
			r.Header.Set(header, value)
		}
		w := httptest.NewRecorder()
		c.handleGet(w, r)
		return w
	}
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if w := get("GET", "", ""); w.Code != 404 {
		t.Fatalf("empty cover: %d", w.Code)
	}
	if err := os.WriteFile(path, []byte("123456"), 0600); err != nil {
		t.Fatal(err)
	}
	if w := get("GET", "Range", "bytes=2-4"); w.Code != 206 || w.Body.String() != "345" {
		t.Errorf("range: %d %q", w.Code, w.Body.String())
	}
	head := get("HEAD", "", "")
	if head.Code != 200 || head.Body.Len() != 0 || head.Header().Get("Content-Length") != "6" {
		t.Errorf("HEAD: %d %v", head.Code, head.Header())
	}
	if w := get("GET", "If-Modified-Since", head.Header().Get("Last-Modified")); w.Code != 304 {
		t.Errorf("conditional GET: %d", w.Code)
	}
}
