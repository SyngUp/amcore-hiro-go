package cloudlibrary_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/cloudlibrary"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

// --- Test DMAP helpers (strict TLV writer & parser for acceptance assertions) ---

type testDMAPBuf struct{ b bytes.Buffer }

func (d *testDMAPBuf) tag(code string, payload []byte) {
	d.b.WriteString(code)
	_ = binary.Write(&d.b, binary.BigEndian, uint32(len(payload)))
	d.b.Write(payload)
}
func (d *testDMAPBuf) u8(code string, v uint8) { d.tag(code, []byte{v}) }
func (d *testDMAPBuf) u16(code string, v uint16) {
	var p [2]byte
	binary.BigEndian.PutUint16(p[:], v)
	d.tag(code, p[:])
}
func (d *testDMAPBuf) u32(code string, v uint32) {
	var p [4]byte
	binary.BigEndian.PutUint32(p[:], v)
	d.tag(code, p[:])
}
func (d *testDMAPBuf) str(code string, s string) { d.tag(code, []byte(s)) }
func (d *testDMAPBuf) container(code string, fn func(*testDMAPBuf)) {
	var sub testDMAPBuf
	fn(&sub)
	d.tag(code, sub.b.Bytes())
}
func (d *testDMAPBuf) bytes() []byte { return d.b.Bytes() }

type testDMAPNode struct {
	Tag      string
	Raw      []byte
	Children []testDMAPNode
}

var testDMAPContainers = map[string]bool{
	"mebs": true, "mebr": true, "mebp": true, "mlcl": true, "mlit": true,
	"mlog": true, "mupd": true, "adbs": true, "mida": true, "mudl": true, "merr": true,
}

func parseTestDMAP(b []byte) ([]testDMAPNode, error) {
	var out []testDMAPNode
	for off := 0; off+8 <= len(b); {
		tag := string(b[off : off+4])
		n := int(binary.BigEndian.Uint32(b[off+4 : off+8]))
		off += 8
		if off+n > len(b) {
			return nil, fmt.Errorf("dmap tag %q len %d exceeds remaining %d", tag, n, len(b)-off)
		}
		raw := b[off : off+n]
		off += n
		node := testDMAPNode{Tag: tag, Raw: raw}
		if testDMAPContainers[tag] {
			kids, err := parseTestDMAP(raw)
			if err != nil {
				return nil, err
			}
			node.Children = kids
		}
		out = append(out, node)
	}
	return out, nil
}

func (n *testDMAPNode) find(tag string) *testDMAPNode {
	for i := range n.Children {
		if n.Children[i].Tag == tag {
			return &n.Children[i]
		}
	}
	return nil
}

func (n *testDMAPNode) u32() uint32 {
	if len(n.Raw) < 4 {
		return 0
	}
	return binary.BigEndian.Uint32(n.Raw[:4])
}

func (n *testDMAPNode) u8() uint8 {
	if len(n.Raw) < 1 {
		return 0
	}
	return n.Raw[0]
}

// --- Synthetic MP4 & PNG fixture builders ---

func mp4Box(tag string, payload []byte) []byte {
	out := make([]byte, 8+len(payload))
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	copy(out[4:8], tag)
	copy(out[8:], payload)
	return out
}

func buildSyntheticM4A(t *testing.T, mdatPayload []byte, codec4CC string, includeUserTags bool) []byte {
	t.Helper()
	ftyp := mp4Box("ftyp", append([]byte("M4A \x00\x00\x00\x00M4A isom"), nil...))
	mvhd := mp4Box("mvhd", make([]byte, 100))

	// Minimal trak -> mdia -> minf -> stbl -> (stsd + stco)
	var stsdPayload bytes.Buffer
	stsdPayload.Write(make([]byte, 4)) // version/flags
	_ = binary.Write(&stsdPayload, binary.BigEndian, uint32(1))
	sampleEntry := make([]byte, 28)
	binary.BigEndian.PutUint16(sampleEntry[16:18], 2)         // channels
	binary.BigEndian.PutUint16(sampleEntry[18:20], 16)        // sample size
	binary.BigEndian.PutUint32(sampleEntry[24:28], 44100<<16) // 44100.0 fixed 16.16
	stsdPayload.Write(mp4Box(codec4CC, sampleEntry))
	stsd := mp4Box("stsd", stsdPayload.Bytes())

	// Placeholder stco with 1 chunk offset pointing to mdat payload start (patched below)
	stcoPayload := make([]byte, 12)
	binary.BigEndian.PutUint32(stcoPayload[4:8], 1)
	stco := mp4Box("stco", stcoPayload)

	stbl := mp4Box("stbl", append(stsd, stco...))
	minf := mp4Box("minf", stbl)
	mdia := mp4Box("mdia", minf)
	trak := mp4Box("trak", mdia)

	var udta []byte
	if includeUserTags {
		hdlr := mp4Box("hdlr", append([]byte{0, 0, 0, 0, 0, 0, 0, 0}, []byte("mdirappl\x00\x00\x00\x00\x00\x00\x00\x00\x00")...))
		namData := mp4Box("data", append([]byte{0, 0, 0, 1, 0, 0, 0, 0}, []byte("Original Tag Title")...))
		nam := mp4Box("\xa9nam", namData)
		covrData := mp4Box("data", append([]byte{0, 0, 0, 14, 0, 0, 0, 0}, []byte("FAKEPNGDATA")...))
		covr := mp4Box("covr", covrData)
		ilst := mp4Box("ilst", append(nam, covr...))
		meta := mp4Box("meta", append([]byte{0, 0, 0, 0}, append(hdlr, ilst...)...))
		udta = mp4Box("udta", meta)
	}

	moovInner := append(mvhd, trak...)
	moovInner = append(moovInner, udta...)
	moov := mp4Box("moov", moovInner)
	mdat := mp4Box("mdat", mdatPayload)

	// Patch stco offset to point at exact start of mdat payload
	mdatPayloadOff := uint32(len(ftyp) + len(moov) + 8)
	stcoIdx := bytes.Index(moov, []byte("stco"))
	if stcoIdx < 0 {
		t.Fatal("stco not found")
	}
	binary.BigEndian.PutUint32(moov[stcoIdx+12:stcoIdx+16], mdatPayloadOff)

	out := make([]byte, 0, len(ftyp)+len(moov)+len(mdat))
	out = append(out, ftyp...)
	out = append(out, moov...)
	out = append(out, mdat...)
	return out
}

func extractFirstSTCOOffset(t *testing.T, mp4 []byte) uint32 {
	t.Helper()
	idx := bytes.Index(mp4, []byte("stco"))
	if idx < 0 || idx+16 > len(mp4) {
		t.Fatal("stco not found in mp4")
	}
	return binary.BigEndian.Uint32(mp4[idx+12 : idx+16])
}

func findMP4Box(b []byte, want string) (off int, hdr int, size int, ok bool) {
	for pos := 0; pos+8 <= len(b); {
		sz := int(binary.BigEndian.Uint32(b[pos : pos+4]))
		tag := string(b[pos+4 : pos+8])
		h := 8
		if sz == 1 && pos+16 <= len(b) {
			sz = int(binary.BigEndian.Uint64(b[pos+8 : pos+16]))
			h = 16
		}
		if sz < h || pos+sz > len(b) {
			return 0, 0, 0, false
		}
		if tag == want {
			return pos, h, sz, true
		}
		pos += sz
	}
	return 0, 0, 0, false
}

func sha256HexUpper(b []byte) string {
	s := sha256.Sum256(b)
	return strings.ToUpper(hex.EncodeToString(s[:]))
}

func md5HexUpper(b []byte) string {
	s := md5.Sum(b)
	return strings.ToUpper(hex.EncodeToString(s[:]))
}

func gunzipStrict(t *testing.T, r *http.Request) []byte {
	t.Helper()
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if r.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("expected Content-Encoding: gzip on %s, got %q", r.URL.Path, r.Header.Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("gunzip %s: %v", r.URL.Path, err)
	}
	defer gr.Close()
	dec, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("read gunzipped %s: %v", r.URL.Path, err)
	}
	return dec
}

// --- Mock StoreRequester bridging directly to httptest.Server ---

type recordedStoreCall struct {
	Method     string
	URL        string
	Storefront string
	Headers    map[string]string
	Body       []byte
	Opts       account.RequestOptions
}

type mockStoreRequester struct {
	hc      *http.Client
	profile *account.DeviceProfile
	bag     map[string]any

	mu    sync.Mutex
	calls []recordedStoreCall
}

func (m *mockStoreRequester) Profile() *account.DeviceProfile { return m.profile }
func (m *mockStoreRequester) ServerNow() time.Time {
	return time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)
}
func (m *mockStoreRequester) LoadBag(context.Context) (map[string]any, error) {
	return m.bag, nil
}
func (m *mockStoreRequester) EnsureSAP(context.Context) (*account.SAPSession, error) {
	return nil, nil
}
func (m *mockStoreRequester) Request(ctx context.Context, session *account.StoreSession, method, rawURL string, extraHeaders map[string]string, body []byte) (int, http.Header, []byte, error) {
	return m.RequestWithOptions(ctx, session, method, rawURL, extraHeaders, body, account.RequestOptions{})
}
func (m *mockStoreRequester) RequestWithOptions(ctx context.Context, session *account.StoreSession, method, rawURL string, extraHeaders map[string]string, body []byte, opts account.RequestOptions) (int, http.Header, []byte, error) {
	hdrCopy := make(map[string]string, len(extraHeaders))
	for k, v := range extraHeaders {
		hdrCopy[k] = v
	}
	m.mu.Lock()
	m.calls = append(m.calls, recordedStoreCall{
		Method:     method,
		URL:        rawURL,
		Storefront: session.Storefront,
		Headers:    hdrCopy,
		Body:       append([]byte(nil), body...),
		Opts:       opts,
	})
	m.mu.Unlock()

	req, err := http.NewRequestWithContext(ctx, method, rawURL, bytes.NewReader(body))
	if err != nil {
		return 0, nil, nil, err
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("X-Dsid", session.DSID)
	req.Header.Set("X-Token", session.PasswordToken)
	if session.Storefront != "" {
		req.Header.Set("X-Apple-Store-Front", session.Storefront)
	}
	if session.Cookies != nil {
		if ch := session.Cookies.HeaderFor(rawURL); ch != "" {
			req.Header.Set("Cookie", ch)
		}
	}
	if !opts.NoSign {
		signInput := body
		if opts.HasSignData {
			signInput = opts.SignData
		}
		sum := sha256.Sum256(signInput)
		req.Header.Set("X-Apple-ActionSignature", base64.StdEncoding.EncodeToString(sum[:]))
	}
	resp, err := m.hc.Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	rb, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	if session.Cookies != nil {
		session.Cookies.UpdateFromHeaders(rawURL, resp.Header)
	}
	return resp.StatusCode, resp.Header, rb, nil
}

// --- Full-protocol mock Apple Cloud Library server ---

type mockCloudServer struct {
	t *testing.T

	mu                sync.Mutex
	server            *httptest.Server
	cuid              string
	troveid           string
	updateIDHex       string
	cloudID           uint32
	ulid              string
	daapSessionID     uint32
	daapRev           uint32
	checkAttempts     int
	courierStage      int
	expectTranscode   bool
	uploadedSig       []byte
	uploadedAudio     []byte
	uploadedArtwork   []byte
	lastEditDMAP      []byte
	lastDeleteDMAP    []byte
	blobHadAuthHeader bool
	seenGetFPFallback bool
	seenCheckHexID    string
	seenUpdateDcloc   bool
	seenCheckDcloc    bool
	seenGLRHasSAP     bool
	seenHashAudio     string
	seenHashArtwork   string
	seenPrepareType   string
	tracks            []cloudlibrary.TrackItem
}

func newMockCloudServer(t *testing.T, expectTranscode bool) *mockCloudServer {
	t.Helper()
	m := &mockCloudServer{
		t:               t,
		cuid:            "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		troveid:         "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		updateIDHex:     "deadbeef01",
		cloudID:         1000001,
		ulid:            "i.ACCEPTANCE001",
		daapSessionID:   42001,
		daapRev:         20000100,
		expectTranscode: expectTranscode,
	}
	m.server = httptest.NewServer(http.HandlerFunc(m.handle))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockCloudServer) writePlist(w http.ResponseWriter, doc map[string]any) {
	b, err := plist.MarshalXML(doc)
	if err != nil {
		m.t.Errorf("marshal reply plist: %v", err)
		w.WriteHeader(500)
		return
	}
	w.Header().Set("Content-Type", "application/x-apple-plist")
	w.WriteHeader(200)
	_, _ = w.Write(b)
}

func (m *mockCloudServer) handle(w http.ResponseWriter, r *http.Request) {
	m.mu.Lock()
	defer m.mu.Unlock()

	base := m.server.URL
	switch r.URL.Path {
	case "/commerce/music/cloudLibrary/enable":
		m.writePlist(w, map[string]any{
			"status": int64(0),
			"cloud-info": map[string]any{
				"cuid":    m.cuid,
				"troveid": m.troveid,
			},
		})

	case "/WebObjects/MZDaap.woa/daap/login":
		var buf testDMAPBuf
		buf.container("mlog", func(b *testDMAPBuf) {
			b.u32("mstt", 200)
			b.u32("mlid", m.daapSessionID)
		})
		w.Header().Set("Content-Type", "application/x-dmap-tagged")
		_, _ = w.Write(buf.bytes())

	case "/WebObjects/MZDaap.woa/daap/update":
		var buf testDMAPBuf
		buf.container("mupd", func(b *testDMAPBuf) {
			b.u32("mstt", 200)
			b.u32("musr", m.daapRev)
		})
		w.Header().Set("Content-Type", "application/x-dmap-tagged")
		_, _ = w.Write(buf.bytes())

	case "/WebObjects/MZDaap.woa/daap/databases/1/items":
		var buf testDMAPBuf
		buf.container("adbs", func(b *testDMAPBuf) {
			b.u32("mstt", 200)
			b.container("mlcl", func(b *testDMAPBuf) {
				for _, tr := range m.tracks {
					b.container("mlit", func(b *testDMAPBuf) {
						b.u32("miid", tr.CloudID)
						b.str("ulid", tr.UniversalID)
						b.str("minm", tr.Title)
						b.str("asar", tr.Artist)
						b.str("asal", tr.Album)
						b.str("asaa", tr.AlbumArtist)
						b.str("asgn", tr.Genre)
						b.u16("asyr", tr.Year)
						b.u16("astn", tr.TrackNumber)
						b.u16("astc", tr.TrackCount)
						b.u32("astm", tr.DurationMS)
						b.u32("assz", tr.FileSize)
						b.str("asfm", tr.Format)
						b.u32("ascd", tr.AudioCodec)
						b.u32("ascs", tr.AudioCodecSub)
						b.u32("assr", tr.SampleRate)
						b.u16("asbr", tr.BitRateKbps)
						b.u8("aeCM", tr.MatchStatus)
						b.u8("mavl", tr.Available)
						b.str("aeCT", tr.ArtworkToken)
						b.str("ajAi", tr.AlbumCloudID)
					})
				}
			})
		})
		w.Header().Set("Content-Type", "application/x-dmap-tagged")
		_, _ = w.Write(buf.bytes())

	case "/WebObjects/MZDaap.woa/daap/databases/1/edit":
		raw, _ := io.ReadAll(r.Body)
		if r.Header.Get("Content-Type") != "application/x-dmap-tagged" {
			m.t.Errorf("DAAP edit Content-Type = %q, want application/x-dmap-tagged", r.Header.Get("Content-Type"))
		}
		if r.Header.Get("Content-Encoding") != "" {
			m.t.Errorf("DAAP edit must not set Content-Encoding, got %q", r.Header.Get("Content-Encoding"))
		}
		nodes, err := parseTestDMAP(raw)
		if err != nil || len(nodes) != 1 {
			m.t.Errorf("DAAP edit parse error: %v", err)
			w.WriteHeader(400)
			return
		}
		root := nodes[0]
		m.daapRev++
		switch root.Tag {
		case "mebs":
			m.lastEditDMAP = append([]byte(nil), raw...)
			var ids []uint32
			if mlcl := root.find("mlcl"); mlcl != nil {
				for _, mlit := range mlcl.Children {
					if miid := mlit.find("miid"); miid != nil {
						ids = append(ids, miid.u32())
					}
				}
			}
			var resp testDMAPBuf
			resp.container("mebp", func(b *testDMAPBuf) {
				b.u32("mstt", 200)
				b.u32("musr", m.daapRev)
				b.container("mlcl", func(b *testDMAPBuf) {
					for _, id := range ids {
						b.container("mlit", func(b *testDMAPBuf) {
							b.u32("miid", id)
							b.u32("mstt", 200)
						})
					}
				})
				b.u8("mupr", 1)
			})
			w.Header().Set("Content-Type", "application/x-dmap-tagged")
			_, _ = w.Write(resp.bytes())
		case "mebr":
			m.lastDeleteDMAP = append([]byte(nil), raw...)
			var ids []uint32
			if mida := root.find("mida"); mida != nil {
				for _, child := range mida.Children {
					if child.Tag == "miid" {
						ids = append(ids, child.u32())
					}
				}
			}
			var resp testDMAPBuf
			resp.container("mebp", func(b *testDMAPBuf) {
				b.u32("mstt", 200)
				b.u32("musr", m.daapRev)
				b.container("mlcl", func(b *testDMAPBuf) {
					for _, id := range ids {
						b.container("mlit", func(b *testDMAPBuf) {
							b.u32("miid", id)
							b.u32("mstt", 200)
						})
					}
				})
				b.u8("mupr", 1)
			})
			w.Header().Set("Content-Type", "application/x-dmap-tagged")
			_, _ = w.Write(resp.bytes())
		default:
			w.WriteHeader(400)
		}

	case "/WebObjects/UCGovernor.woa/wa/requestCloudLibraryUpdate":
		dec := gunzipStrict(m.t, r)
		doc, err := plist.UnmarshalXMLDict(dec)
		if err != nil {
			m.t.Errorf("requestCloudLibraryUpdate plist: %v", err)
			w.WriteHeader(400)
			return
		}
		if r.Header.Get("X-Apple-ActionSignature") == "" {
			m.t.Errorf("requestCloudLibraryUpdate missing X-Apple-ActionSignature")
		}
		if v, _ := doc["signature-generation-capable"].(bool); !v {
			m.t.Errorf("signature-generation-capable = %v, want true", doc["signature-generation-capable"])
		}
		http.SetCookie(w, &http.Cookie{Name: "dcloc", Value: "MR22", Path: "/"})
		m.writePlist(w, map[string]any{
			"status":                 int64(0),
			"protocol-version":       int64(1),
			"min-compatible-version": int64(1),
			"cuid":                   m.cuid,
			"troveid":                m.troveid,
			"update-id":              m.updateIDHex,
			"url":                    base + "/updateLibrary/?cuid=" + m.cuid + "&update-id=956397580033",
		})

	case "/updateLibrary/":
		if strings.Contains(r.Header.Get("Cookie"), "dcloc=MR22") {
			m.seenUpdateDcloc = true
		}
		dec := gunzipStrict(m.t, r)
		doc, err := plist.UnmarshalXMLDict(dec)
		if err != nil {
			m.t.Errorf("updateLibrary plist: %v", err)
			w.WriteHeader(400)
			return
		}
		tracks, _ := doc["tracks"].([]any)
		if len(tracks) != 1 {
			m.t.Errorf("updateLibrary tracks len = %d, want 1", len(tracks))
		} else if tr, ok := tracks[0].(map[string]any); ok {
			if _, ok := tr["added-date"].(time.Time); !ok {
				m.t.Errorf("added-date type = %T, want time.Time (<date>)", tr["added-date"])
			}
			if _, ok := tr["sample-rate"].(float64); !ok {
				m.t.Errorf("sample-rate type = %T, want float64 (<real>)", tr["sample-rate"])
			}
		}
		m.writePlist(w, map[string]any{
			"status":      int64(0),
			"retry-in-ms": int64(50),
		})

	case "/WebObjects/UCGovernor.woa/wa/checkCloudUpdateStatus":
		if strings.Contains(r.Header.Get("Cookie"), "dcloc=MR22") {
			m.seenCheckDcloc = true
		}
		dec := gunzipStrict(m.t, r)
		doc, _ := plist.UnmarshalXMLDict(dec)
		m.seenCheckHexID, _ = doc["update-id"].(string)
		m.checkAttempts++
		if m.checkAttempts == 1 {
			m.writePlist(w, map[string]any{
				"status":      int64(0),
				"retry-in-ms": int64(25),
			})
			return
		}
		m.writePlist(w, map[string]any{
			"status":                int64(0),
			"session-id":            int64(9876543210),
			"additional-fields-url": base + "/getLibraryUpdateResponse/",
			"download-requests-url": base + "/SGCourier/downloadRequests/",
			"upload-responses-url":  base + "/SGCourier/uploadResponses/",
		})

	case "/getLibraryUpdateResponse/":
		_ = gunzipStrict(m.t, r)
		m.seenGLRHasSAP = r.Header.Get("X-Apple-ActionSignature") != ""
		m.writePlist(w, map[string]any{
			"status": int64(0),
			"tracks": []any{
				map[string]any{
					"cloud-id": int64(m.cloudID),
				},
			},
		})

	case "/SGCourier/downloadRequests/":
		_ = gunzipStrict(m.t, r)
		switch m.courierStage {
		case 0:
			m.courierStage = 1
			m.writePlist(w, map[string]any{
				"status":      int64(0),
				"sequence-id": int64(1),
				"payload": []any{
					map[string]any{
						"cloud-id": int64(m.cloudID),
						"actions": []any{
							map[string]any{
								"action": "hash-track",
								"assets": map[string]any{
									"artwork": map[string]any{"hash-type": "sha256"},
									"audio":   map[string]any{"hash-type": "sha256"},
								},
								"response-data": map[string]any{
									"cloudId":      fmt.Sprintf("%d", m.cloudID),
									"numProcessed": "1",
								},
							},
						},
					},
				},
			})
		case 5:
			// Complete! Add uploaded track into DAAP items list.
			m.daapRev++
			m.tracks = append(m.tracks, cloudlibrary.TrackItem{
				CloudID:     m.cloudID,
				UniversalID: m.ulid,
				Title:       "Accepted Track",
				MatchStatus: 3,
				Available:   1,
			})
			m.writePlist(w, map[string]any{
				"status":             int64(0),
				"all-work-completed": true,
			})
		default:
			m.writePlist(w, map[string]any{
				"status":             int64(0),
				"all-work-completed": true,
			})
		}

	case "/SGCourier/uploadResponses/":
		dec := gunzipStrict(m.t, r)
		doc, err := plist.UnmarshalXMLDict(dec)
		if err != nil {
			m.t.Errorf("uploadResponses plist: %v", err)
			w.WriteHeader(400)
			return
		}
		payload, ok := doc["payload"].([]any)
		if !ok || len(payload) == 0 {
			m.t.Errorf("uploadResponses missing payload")
			w.WriteHeader(400)
			return
		}
		item, ok := payload[0].(map[string]any)
		if !ok {
			m.t.Errorf("uploadResponses payload[0] not dict")
			w.WriteHeader(400)
			return
		}
		acts, ok := item["actions"].([]any)
		if !ok || len(acts) == 0 {
			m.t.Errorf("uploadResponses missing actions")
			w.WriteHeader(400)
			return
		}
		act, ok := acts[0].(map[string]any)
		if !ok {
			m.t.Errorf("uploadResponses action[0] not dict")
			w.WriteHeader(400)
			return
		}
		actionName, _ := act["action"].(string)

		switch actionName {
		case "hash-track":
			assets, ok := act["assets"].(map[string]any)
			if !ok {
				m.t.Errorf("hash-track missing assets dict")
				w.WriteHeader(400)
				return
			}
			if aud, ok := assets["audio"].(map[string]any); ok {
				m.seenHashAudio, _ = aud["hash-value"].(string)
			}
			if art, ok := assets["artwork"].(map[string]any); ok {
				m.seenHashArtwork, _ = art["hash-value"].(string)
			}
			// Issue get-fingerprint (Gracenote partial) to verify -50/105 fallback!
			m.courierStage = 2
			m.writePlist(w, map[string]any{
				"status": int64(0),
				"payload": []any{
					map[string]any{
						"cloud-id": int64(m.cloudID),
						"actions": []any{
							map[string]any{
								"action":           "get-fingerprint",
								"fingerprint-type": "partial",
								"response-data":    map[string]any{"step": int64(2)},
							},
						},
					},
				},
			})

		case "get-fingerprint":
			st, _ := act["status"].(int64)
			ec, _ := act["error"].(int64)
			_, hasFP := act["fingerprint-value"]
			if st == -50 && ec == 105 && !hasFP {
				m.seenGetFPFallback = true
			}
			m.courierStage = 3
			m.writePlist(w, map[string]any{
				"status": int64(0),
				"payload": []any{
					map[string]any{
						"cloud-id": int64(m.cloudID),
						"actions": []any{
							map[string]any{
								"action":           "prepare-fingerprint",
								"fingerprint-type": "signature",
								"hash-type":        "md5",
								"response-data":    map[string]any{"step": int64(3)},
							},
						},
					},
				},
			})

		case "prepare-fingerprint":
			sz, _ := act["file-size"].(int64)
			md5Hex, _ := act["hash-value"].(string)
			md5Raw, _ := hex.DecodeString(md5Hex)
			m.writePlist(w, map[string]any{
				"status": int64(0),
				"payload": []any{
					map[string]any{
						"cloud-id": int64(m.cloudID),
						"actions": []any{
							map[string]any{
								"action":           "upload-fingerprint",
								"fingerprint-type": "signature",
								"response-data":    map[string]any{"step": int64(4)},
								"upload-info": map[string]any{
									"version": int64(1),
									"operations": []any{
										map[string]any{
											"method":   "PUT",
											"endpoint": base + "/blob/sig?X-Amz-Signature=deadbeef",
											"requiredHeaders": []any{
												map[string]any{"clientGenerated": true, "key": "Date"},
												map[string]any{"key": "Content-Type", "value": "application/octet-stream"},
												map[string]any{"key": "Content-Length", "value": fmt.Sprintf("%d", sz)},
												map[string]any{"key": "Content-MD5", "value": base64.StdEncoding.EncodeToString(md5Raw)},
											},
											"content": map[string]any{"type": "byterange", "offset": int64(0), "length": sz},
										},
									},
								},
							},
						},
					},
				},
			})

		case "upload-fingerprint":
			audReq := map[string]any{"hash-type": "md5", "upload-type": "clean"}
			if m.expectTranscode {
				audReq = map[string]any{
					"hash-types":  []any{"md5", "sha256"},
					"upload-type": "transcode",
					"codec":       "aac",
					"bit-rate":    int64(256),
				}
			}
			m.writePlist(w, map[string]any{
				"status": int64(0),
				"payload": []any{
					map[string]any{
						"cloud-id": int64(m.cloudID),
						"actions": []any{
							map[string]any{
								"action": "prepare-track",
								"assets": map[string]any{
									"artwork": map[string]any{"hash-type": "md5"},
									"audio":   audReq,
								},
								"response-data": map[string]any{"step": int64(5)},
							},
						},
					},
				},
			})

		case "prepare-track":
			assets, ok := act["assets"].(map[string]any)
			if !ok {
				m.t.Errorf("prepare-track missing assets dict")
				w.WriteHeader(400)
				return
			}
			aud, ok := assets["audio"].(map[string]any)
			if !ok {
				m.t.Errorf("prepare-track missing audio asset dict")
				w.WriteHeader(400)
				return
			}
			m.seenPrepareType, _ = aud["upload-type"].(string)
			audSz, _ := aud["file-size"].(int64)
			audHashStr, _ := aud["hash-value"].(string)
			audMD5Raw, err := hex.DecodeString(audHashStr)
			if err != nil || len(audMD5Raw) != 16 {
				m.t.Errorf("prepare-track audio hash-value = %q, want 32-char hex MD5", audHashStr)
				w.WriteHeader(400)
				return
			}

			respAssets := map[string]any{
				"audio": map[string]any{
					"upload-type": m.seenPrepareType,
					"upload-info": map[string]any{
						"version": int64(1),
						"operations": []any{
							map[string]any{
								"method":   "PUT",
								"endpoint": base + "/blob/audio?X-Amz-Signature=deadbeef",
								"requiredHeaders": []any{
									map[string]any{"clientGenerated": true, "key": "Date"},
									map[string]any{"key": "Content-Type", "value": "audio/x-m4a"},
									map[string]any{"key": "Content-Length", "value": fmt.Sprintf("%d", audSz)},
									map[string]any{"key": "Content-MD5", "value": base64.StdEncoding.EncodeToString(audMD5Raw)},
								},
								"content": map[string]any{"type": "byterange", "offset": int64(0), "length": audSz},
							},
						},
					},
				},
			}
			if art, ok := assets["artwork"].(map[string]any); ok {
				artSz, _ := art["file-size"].(int64)
				artHashStr, _ := art["hash-value"].(string)
				artMD5Raw, err := hex.DecodeString(artHashStr)
				if err != nil || len(artMD5Raw) != 16 {
					m.t.Errorf("prepare-track artwork hash-value = %q, want 32-char hex MD5", artHashStr)
					w.WriteHeader(400)
					return
				}
				respAssets["artwork"] = map[string]any{
					"upload-info": map[string]any{
						"version": int64(1),
						"operations": []any{
							map[string]any{
								"method":   "PUT",
								"endpoint": base + "/blob/art?X-Amz-Signature=deadbeef",
								"requiredHeaders": []any{
									map[string]any{"clientGenerated": true, "key": "Date"},
									map[string]any{"key": "Content-Type", "value": "image/png"},
									map[string]any{"key": "Content-Length", "value": fmt.Sprintf("%d", artSz)},
									map[string]any{"key": "Content-MD5", "value": base64.StdEncoding.EncodeToString(artMD5Raw)},
								},
								"content": map[string]any{"type": "byterange", "offset": int64(0), "length": artSz},
							},
						},
					},
				}
			}
			m.writePlist(w, map[string]any{
				"status": int64(0),
				"payload": []any{
					map[string]any{
						"cloud-id": int64(m.cloudID),
						"actions": []any{
							map[string]any{
								"action":        "upload-track",
								"assets":        respAssets,
								"response-data": map[string]any{"step": int64(6)},
							},
						},
					},
				},
			})

		case "upload-track":
			m.courierStage = 5
			m.writePlist(w, map[string]any{
				"status": int64(0),
				"payload": []any{
					map[string]any{
						"cloud-id": int64(m.cloudID),
						"actions": []any{
							map[string]any{
								"action":        "complete",
								"token-artwork": "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff",
								"token-audio":   "ffeeddccbbaa99887766554433221100ffeeddccbbaa99887766554433221100",
							},
						},
					},
				},
			})
		}

	case "/blob/sig", "/blob/audio", "/blob/art":
		if r.Header.Get("Cookie") != "" || r.Header.Get("X-Token") != "" || r.Header.Get("X-Dsid") != "" {
			m.blobHadAuthHeader = true
		}
		b, _ := io.ReadAll(r.Body)
		wantMD5 := r.Header.Get("Content-MD5")
		gotSum := md5.Sum(b)
		if wantMD5 != "" && base64.StdEncoding.EncodeToString(gotSum[:]) != wantMD5 {
			w.WriteHeader(400)
			return
		}
		switch r.URL.Path {
		case "/blob/sig":
			m.uploadedSig = b
		case "/blob/audio":
			m.uploadedAudio = b
		case "/blob/art":
			m.uploadedArtwork = b
		}
		w.WriteHeader(200)

	default:
		w.WriteHeader(404)
	}
}

func newAcceptanceClient(t *testing.T, srv *mockCloudServer) (*cloudlibrary.Client, *account.StoreSession, *mockStoreRequester) {
	t.Helper()
	sess := &account.StoreSession{
		DSID:          "10000001",
		PasswordToken: "FAKE_X_TOKEN",
		Storefront:    "143462-1,31",
		Cookies:       &account.CookieJar{},
	}
	store := &mockStoreRequester{
		hc:      srv.server.Client(),
		profile: &account.DeviceProfile{StoreGUID: "FAKEGUID001"},
		bag:     map[string]any{},
	}
	cl, err := cloudlibrary.NewClient(store, sess,
		cloudlibrary.WithHTTPClient(srv.server.Client()),
		cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{
			EnableURL:      srv.server.URL + "/commerce/music/cloudLibrary/enable",
			UCGovernorBase: srv.server.URL,
			DAAPBase:       srv.server.URL,
		}),
		cloudlibrary.WithSleepFunc(func(context.Context, time.Duration) error { return nil }),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return cl, sess, store
}

// --- Public Acceptance Tests ---

func TestAcceptanceUploadAACCleanFullFlow(t *testing.T) {
	t.Parallel()
	srv := newMockCloudServer(t, false)
	cl, sess, store := newAcceptanceClient(t, srv)

	mdatPayload := bytes.Repeat([]byte{0xde, 0xad, 0xbe, 0xef}, 256)
	audioBytes := buildSyntheticM4A(t, mdatPayload, "mp4a", false)
	coverBytes := []byte("\x89PNG\r\n\x1a\nFAKE_PNG_COVER_BYTES_01")

	res, err := cl.Upload(context.Background(), cloudlibrary.UploadRequest{
		Audio:   audioBytes,
		Artwork: coverBytes,
		Metadata: cloudlibrary.UploadMetadata{
			Title:         "Acceptance AAC Track",
			Artist:        "SyngUp Artist",
			Album:         "SyngUp Album",
			DurationMS:    16021,
			SampleRate:    44100,
			BitRateKbps:   256,
			Format:        cloudlibrary.FormatM4A,
			AudioCodec:    cloudlibrary.CodecAAC,
			AudioCodecSub: 2,
		},
	})
	if err != nil {
		t.Fatalf("Upload failed: %v", err)
	}
	if res.CloudID != srv.cloudID {
		t.Fatalf("CloudID = %d, want %d", res.CloudID, srv.cloudID)
	}
	if res.UniversalID != srv.ulid {
		t.Fatalf("UniversalID = %q, want %q", res.UniversalID, srv.ulid)
	}
	if res.MatchStatus != 3 || res.Available != 1 {
		t.Fatalf("MatchStatus=%d Available=%d, want 3/1", res.MatchStatus, res.Available)
	}
	if res.ServerUploadType != "clean" {
		t.Fatalf("ServerUploadType = %q, want clean", res.ServerUploadType)
	}

	// Verify wire-level invariants recorded by server.
	if !srv.seenUpdateDcloc || !srv.seenCheckDcloc {
		t.Fatalf("dcloc cookie not propagated (update=%v check=%v)", srv.seenUpdateDcloc, srv.seenCheckDcloc)
	}
	if srv.seenCheckHexID != srv.updateIDHex {
		t.Fatalf("checkCloudUpdateStatus update-id = %q, want hex %q", srv.seenCheckHexID, srv.updateIDHex)
	}
	if srv.seenGLRHasSAP {
		t.Fatal("getLibraryUpdateResponse must NOT carry X-Apple-ActionSignature")
	}
	if srv.seenHashAudio != sha256HexUpper(mdatPayload) {
		t.Fatalf("hash-track audio = %q, want mdat SHA-256 %q", srv.seenHashAudio, sha256HexUpper(mdatPayload))
	}
	if srv.seenHashArtwork != sha256HexUpper(coverBytes) {
		t.Fatalf("hash-track artwork = %q, want PNG SHA-256 %q", srv.seenHashArtwork, sha256HexUpper(coverBytes))
	}
	if !srv.seenGetFPFallback {
		t.Fatal("get-fingerprint did not reply status=-50, error=105 without fingerprint-value")
	}
	if srv.blobHadAuthHeader {
		t.Fatal("blobstore PUT leaked Apple auth headers (Cookie/X-Token/X-Dsid)")
	}
	if !bytes.Equal(srv.uploadedAudio, audioBytes) {
		t.Fatalf("uploaded audio len=%d differs from source len=%d", len(srv.uploadedAudio), len(audioBytes))
	}
	if !bytes.Equal(srv.uploadedArtwork, coverBytes) {
		t.Fatalf("uploaded artwork differs from source")
	}
	// Verify dcloc cookie did NOT leak into the caller's shared StoreSession CookieJar
	// and caller's Storefront was NOT mutated.
	if strings.Contains(sess.Cookies.HeaderFor(srv.server.URL+"/updateLibrary/"), "dcloc=") {
		t.Fatal("dcloc cookie leaked into caller's shared StoreSession.Cookies")
	}
	if sess.Storefront != "143462-1,31" {
		t.Fatalf("caller Storefront mutated to %q", sess.Storefront)
	}
	// Verify UCGovernor/SGCourier signed gzip wire bytes (HasSignData=false).
	store.mu.Lock()
	for _, call := range store.calls {
		if strings.Contains(call.URL, "UCGovernor") || strings.Contains(call.URL, "SGCourier") || strings.Contains(call.URL, "updateLibrary") {
			if call.Opts.NoSign || call.Opts.HasSignData {
				t.Fatalf("endpoint %s must sign gzipped wire body (NoSign=%v HasSignData=%v)", call.URL, call.Opts.NoSign, call.Opts.HasSignData)
			}
		}
	}
	store.mu.Unlock()

	// Verify Shazam signature binary container uploaded to blobstore.
	sig := srv.uploadedSig
	if len(sig) < 68 {
		t.Fatalf("Shazam signature too short: %d", len(sig))
	}
	if binary.LittleEndian.Uint32(sig[0:4]) != 0x25802580 ||
		binary.LittleEndian.Uint32(sig[4:8]) != 2 ||
		binary.LittleEndian.Uint32(sig[8:12]) != 12 {
		t.Fatalf("invalid 12B Apple wrapper header: %x", sig[:12])
	}
	if binary.LittleEndian.Uint32(sig[12:16]) != 0xCAFE2580 {
		t.Fatalf("magic1 = 0x%x, want 0xCAFE2580", binary.LittleEndian.Uint32(sig[12:16]))
	}
	if gotCRC, wantCRC := binary.LittleEndian.Uint32(sig[16:20]), crc32.ChecksumIEEE(sig[20:]); gotCRC != wantCRC {
		t.Fatalf("CRC32 = 0x%08x, want 0x%08x", gotCRC, wantCRC)
	}
	if binary.LittleEndian.Uint32(sig[24:28]) != 0x43504010 {
		t.Fatalf("magic2 = 0x%x, want 0x43504010", binary.LittleEndian.Uint32(sig[24:28]))
	}
	if binary.LittleEndian.Uint32(sig[60:64]) != 0x40000000 {
		t.Fatalf("outer TLV tag = 0x%x, want 0x40000000", binary.LittleEndian.Uint32(sig[60:64]))
	}
}

func TestAcceptanceUploadALACPassThroughAndTranscodeHook(t *testing.T) {
	t.Parallel()
	mdat := bytes.Repeat([]byte{0x42}, 512)
	alacM4A := buildSyntheticM4A(t, mdat, "alac", false)

	t.Run("default_passthrough", func(t *testing.T) {
		srv := newMockCloudServer(t, true)
		cl, _, _ := newAcceptanceClient(t, srv)

		res, err := cl.Upload(context.Background(), cloudlibrary.UploadRequest{
			Audio: alacM4A,
			Metadata: cloudlibrary.UploadMetadata{
				Title:       "ALAC 24/96 PassThrough",
				DurationMS:  16000,
				SampleRate:  96000,
				BitRateKbps: 2460,
				Format:      cloudlibrary.FormatM4A,
				AudioCodec:  cloudlibrary.CodecALAC,
			},
		})
		if err != nil {
			t.Fatalf("Upload ALAC passthrough failed: %v", err)
		}
		if res.ServerUploadType != "transcode" || res.ServerTargetCodec != "aac" || res.ServerTargetBR != 256 {
			t.Fatalf("server verdict = (%q, %q, %d), want (transcode, aac, 256)", res.ServerUploadType, res.ServerTargetCodec, res.ServerTargetBR)
		}
		if srv.seenPrepareType != "transcode" {
			t.Fatalf("prepare-track echoed upload-type = %q, want transcode", srv.seenPrepareType)
		}
		if !bytes.Equal(srv.uploadedAudio, alacM4A) {
			t.Fatal("default ALAC upload must send original lossless bytes verbatim")
		}
	})

	t.Run("custom_transcode_hook", func(t *testing.T) {
		srv := newMockCloudServer(t, true)
		cl, _, _ := newAcceptanceClient(t, srv)

		transcoded := buildSyntheticM4A(t, bytes.Repeat([]byte{0x99}, 128), "mp4a", false)
		var hookCalled bool
		res, err := cl.Upload(context.Background(), cloudlibrary.UploadRequest{
			Audio: alacM4A,
			Metadata: cloudlibrary.UploadMetadata{
				Title:       "ALAC With Hook",
				DurationMS:  16000,
				SampleRate:  44100,
				BitRateKbps: 900,
				Format:      cloudlibrary.FormatM4A,
				AudioCodec:  cloudlibrary.CodecALAC,
			},
			Transcode: func(_ context.Context, req cloudlibrary.TranscodeRequest) ([]byte, error) {
				hookCalled = true
				if req.TargetCodec != "aac" || req.BitRateKbps != 256 || !bytes.Equal(req.Source, alacM4A) {
					return nil, fmt.Errorf("unexpected transcode request: codec=%q br=%d len=%d", req.TargetCodec, req.BitRateKbps, len(req.Source))
				}
				return transcoded, nil
			},
		})
		if err != nil {
			t.Fatalf("Upload with Transcode hook failed: %v", err)
		}
		if !hookCalled {
			t.Fatal("Transcode callback was not invoked")
		}
		if !bytes.Equal(srv.uploadedAudio, transcoded) || res.UploadedBytes != len(transcoded) {
			t.Fatalf("uploaded bytes (%d) did not match transcoded payload (%d)", len(srv.uploadedAudio), len(transcoded))
		}
	})
}

func TestAcceptanceMZDaapListEditAndDeleteTracks(t *testing.T) {
	t.Parallel()
	srv := newMockCloudServer(t, false)
	srv.tracks = []cloudlibrary.TrackItem{
		{
			CloudID:     1000002,
			UniversalID: "i.LIST001",
			Title:       "Existing Track",
			Artist:      "Artist A",
			Album:       "Album A",
			Format:      "m4a",
			AudioCodec:  cloudlibrary.CodecAAC,
			SampleRate:  44100,
			BitRateKbps: 256,
			MatchStatus: 3,
			Available:   1,
		},
	}
	cl, _, _ := newAcceptanceClient(t, srv)

	// Invalid input guards: zero DeleteMode, empty cloudIDs, empty edits
	if _, err := cl.DeleteTracks(context.Background(), []uint32{1000002}, 0); err == nil {
		t.Fatal("DeleteTracks with zero DeleteMode = nil, want ErrInvalidRequest")
	}
	if _, err := cl.DeleteTracks(context.Background(), nil, cloudlibrary.DeleteEverywhere); err == nil {
		t.Fatal("DeleteTracks with empty cloudIDs = nil, want ErrInvalidRequest")
	}
	if _, err := cl.EditTracks(context.Background(), nil); err == nil {
		t.Fatal("EditTracks with empty edits = nil, want ErrInvalidRequest")
	}

	// 1. ListTracks
	items, rev, err := cl.ListTracks(context.Background())
	if err != nil {
		t.Fatalf("ListTracks: %v", err)
	}
	if rev != 20000100 || len(items) != 1 || items[0].CloudID != 1000002 || items[0].UniversalID != "i.LIST001" {
		t.Fatalf("ListTracks = (rev=%d, items=%+v)", rev, items)
	}

	// 2. EditTracks (partial update — only Title & Year set)
	newTitle := "Renamed Track"
	newYear := uint16(2026)
	revAfterEdit, err := cl.EditTracks(context.Background(), []cloudlibrary.TrackEdit{
		{CloudID: 1000002, Title: &newTitle, Year: &newYear},
	})
	if err != nil {
		t.Fatalf("EditTracks: %v", err)
	}
	if revAfterEdit != 20000101 {
		t.Fatalf("revAfterEdit = %d, want 20000101", revAfterEdit)
	}
	editNodes, err := parseTestDMAP(srv.lastEditDMAP)
	if err != nil || len(editNodes) != 1 || editNodes[0].Tag != "mebs" {
		t.Fatalf("expected mebs root, got %+v err=%v", editNodes, err)
	}
	mlit := editNodes[0].find("mlcl").find("mlit")
	if mlit == nil || mlit.find("miid").u32() != 1000002 || string(mlit.find("minm").Raw) != newTitle {
		t.Fatalf("mebs mlit missing expected miid/minm: %+v", mlit)
	}
	if mlit.find("asar") != nil {
		t.Fatal("nil pointer field Artist must be omitted from partial mebs edit")
	}

	// 3. DeleteTracks (exact AMPLibraryAgent mebr + ajDM + mida/miid + sibling aeMk)
	revAfterDel, err := cl.DeleteTracks(context.Background(), []uint32{1000002, 1000003}, cloudlibrary.DeleteEverywhere)
	if err != nil {
		t.Fatalf("DeleteTracks: %v", err)
	}
	if revAfterDel != 20000102 {
		t.Fatalf("revAfterDel = %d, want 20000102", revAfterDel)
	}
	delNodes, err := parseTestDMAP(srv.lastDeleteDMAP)
	if err != nil || len(delNodes) != 1 || delNodes[0].Tag != "mebr" {
		t.Fatalf("expected mebr root, got %+v err=%v", delNodes, err)
	}
	mebr := delNodes[0]
	if mebr.find("mlcl") != nil || mebr.find("mudl") != nil {
		t.Fatal("mebr must use mida container, NOT mlcl or mudl")
	}
	if mikd := mebr.find("mikd"); mikd == nil || mikd.u8() != 2 {
		t.Fatalf("mebr mikd = %+v, want u8(2)", mikd)
	}
	if ajdm := mebr.find("ajDM"); ajdm == nil || len(ajdm.Raw) != 4 || ajdm.u32() != 0 {
		t.Fatalf("mebr ajDM = %+v, want u32(0)", ajdm)
	}
	if aemk := mebr.find("aeMk"); aemk == nil || len(aemk.Raw) != 4 || aemk.u32() != 1 {
		t.Fatalf("mebr sibling aeMk = %+v, want u32(1)", aemk)
	}
	mida := mebr.find("mida")
	if mida == nil || len(mida.Children) != 2 || mida.Children[0].Tag != "miid" || mida.Children[0].u32() != 1000002 || mida.Children[1].u32() != 1000003 {
		t.Fatalf("mebr mida children = %+v, want [1000002, 1000003]", mida)
	}
}

func TestAcceptanceStrictAppleMP4PaddingAndMdatExtract(t *testing.T) {
	t.Parallel()
	mdatPayload := []byte("EXACT_AUDIO_MDAT_BYTES_1234567890_ABCDEF")
	orig := buildSyntheticM4A(t, mdatPayload, "mp4a", true)

	// 1. Standard 32-bit mdat extraction
	gotMdat, err := cloudlibrary.ExtractMP4MdatPayload(orig)
	if err != nil || !bytes.Equal(gotMdat, mdatPayload) {
		t.Fatalf("ExtractMP4MdatPayload = (%q, %v), want %q", gotMdat, err, mdatPayload)
	}

	// 2. 64-bit largesize (size==1) mdat extraction
	large := make([]byte, 16+len(mdatPayload))
	binary.BigEndian.PutUint32(large[0:4], 1)
	copy(large[4:8], "mdat")
	binary.BigEndian.PutUint64(large[8:16], uint64(len(large)))
	copy(large[16:], mdatPayload)
	gotLarge, err := cloudlibrary.ExtractMP4MdatPayload(large)
	if err != nil || !bytes.Equal(gotLarge, mdatPayload) {
		t.Fatalf("ExtractMP4MdatPayload(64-bit) = (%q, %v), want %q", gotLarge, err, mdatPayload)
	}

	// 3. PadAppleStrictMP4: exact 512 KiB meta, user tags/covr stripped, iTunSMPB present, stco shifted, mdat intact
	padded, err := cloudlibrary.PadAppleStrictMP4(orig, 2112, 960, 705600)
	if err != nil {
		t.Fatalf("PadAppleStrictMP4: %v", err)
	}
	gotPaddedMdat, err := cloudlibrary.ExtractMP4MdatPayload(padded)
	if err != nil || !bytes.Equal(gotPaddedMdat, mdatPayload) {
		t.Fatalf("padded mdat changed: %v", err)
	}
	if bytes.Contains(padded, []byte("Original Tag Title")) || bytes.Contains(padded, []byte("FAKEPNGDATA")) {
		t.Fatal("PadAppleStrictMP4 must strip user tags and covr")
	}
	if !bytes.Contains(padded, []byte("iTunSMPB")) {
		t.Fatal("PadAppleStrictMP4 must write com.apple.iTunes:iTunSMPB")
	}
	moovOff, moovHdr, moovSize, ok := findMP4Box(padded, "moov")
	if !ok {
		t.Fatal("padded mp4 missing moov")
	}
	moovInner := padded[moovOff+moovHdr : moovOff+moovSize]
	udtaOff, udtaHdr, udtaSize, ok := findMP4Box(moovInner, "udta")
	if !ok {
		t.Fatal("padded moov missing udta")
	}
	udtaInner := moovInner[udtaOff+udtaHdr : udtaOff+udtaSize]
	_, _, metaSize, ok := findMP4Box(udtaInner, "meta")
	if !ok || metaSize != cloudlibrary.AppleStrictMetaSize {
		t.Fatalf("padded meta size = %d (ok=%v), want %d", metaSize, ok, cloudlibrary.AppleStrictMetaSize)
	}
	mdatOff, mdatHdr, _, ok := findMP4Box(padded, "mdat")
	if !ok {
		t.Fatal("padded mp4 missing mdat")
	}
	if gotSTCO, wantSTCO := extractFirstSTCOOffset(t, padded), uint32(mdatOff+mdatHdr); gotSTCO != wantSTCO {
		t.Fatalf("padded stco offset = %d, want exact mdat payload offset %d", gotSTCO, wantSTCO)
	}
}
