package cloudlibrary_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/cloudlibrary"
	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

func TestHeldResponseDataTypePreservationAndWireGzipSigning(t *testing.T) {
	t.Parallel()

	var (
		mu           sync.Mutex
		stage        int
		dlEchoRawXML string
		upEchoRawXML string
		cloudID      uint32 = 1000090
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		writePlist := func(doc map[string]any) {
			b, _ := plist.MarshalXML(doc)
			w.Header().Set("Content-Type", "application/x-apple-plist")
			_, _ = w.Write(b)
		}
		switch r.URL.Path {
		case "/commerce/music/cloudLibrary/enable":
			writePlist(map[string]any{"status": int64(0), "cloud-info": map[string]any{"cuid": "11111111111111111111111111111111", "troveid": "22222222222222222222222222222222"}})
		case "/WebObjects/MZDaap.woa/daap/login":
			var b testDMAPBuf
			b.container("mlog", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("mlid", 101) })
			_, _ = w.Write(b.bytes())
		case "/WebObjects/MZDaap.woa/daap/update":
			var b testDMAPBuf
			b.container("mupd", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("musr", 500) })
			_, _ = w.Write(b.bytes())
		case "/WebObjects/MZDaap.woa/daap/databases/1/edit":
			var b testDMAPBuf
			b.container("mebp", func(x *testDMAPBuf) {
				x.u32("mstt", 200)
				x.u32("musr", 501)
				x.container("mlcl", func(y *testDMAPBuf) {
					y.container("mlit", func(z *testDMAPBuf) {
						z.u32("miid", cloudID)
						z.u32("mstt", 200)
					})
				})
				x.u8("mupr", 1)
			})
			_, _ = w.Write(b.bytes())
		case "/WebObjects/MZDaap.woa/daap/databases/1/items":
			var b testDMAPBuf
			b.container("adbs", func(x *testDMAPBuf) {
				x.u32("mstt", 200)
				x.container("mlcl", func(y *testDMAPBuf) {
					y.container("mlit", func(z *testDMAPBuf) {
						z.u32("miid", cloudID)
						z.str("ulid", "i.HELD001")
						z.u8("aeCM", 3)
						z.u8("mavl", 1)
					})
				})
			})
			_, _ = w.Write(b.bytes())
		case "/WebObjects/UCGovernor.woa/wa/requestCloudLibraryUpdate":
			_ = gunzipStrict(t, r)
			writePlist(map[string]any{"status": int64(0), "update-id": "abcdef01", "url": srv.URL + "/updateLibrary/"})
		case "/updateLibrary/":
			dec := gunzipStrict(t, r)
			doc, _ := plist.UnmarshalXMLDict(dec)
			tracks, _ := doc["tracks"].([]any)
			if len(tracks) == 1 {
				tr, _ := tracks[0].(map[string]any)
				if tr["item-name"] != "Held Type Test" || tr["kind"] != "song" {
					t.Errorf("updateLibrary track missing item-name/kind: %+v", tr)
				}
			}
			writePlist(map[string]any{"status": int64(0), "retry-in-ms": int64(10)})
		case "/WebObjects/UCGovernor.woa/wa/checkCloudUpdateStatus":
			_ = gunzipStrict(t, r)
			writePlist(map[string]any{
				"status":                int64(0),
				"session-id":            int64(55555),
				"additional-fields-url": srv.URL + "/getLibraryUpdateResponse/",
				"download-requests-url": srv.URL + "/SGCourier/downloadRequests/",
				"upload-responses-url":  srv.URL + "/SGCourier/uploadResponses/",
			})
		case "/getLibraryUpdateResponse/":
			_ = gunzipStrict(t, r)
			writePlist(map[string]any{"status": int64(0), "tracks": []any{map[string]any{"cloud-id": int64(cloudID)}}})
		case "/SGCourier/downloadRequests/":
			_ = gunzipStrict(t, r)
			if stage == 0 {
				stage = 1
				// downloadRequests encodes response-data numbers/bools as <string>
				writePlist(map[string]any{
					"status": int64(0), "sequence-id": int64(1),
					"payload": []any{map[string]any{
						"cloud-id": int64(cloudID),
						"actions": []any{map[string]any{
							"action": "hash-track",
							"assets": map[string]any{"audio": map[string]any{"hash-type": "sha256"}},
							"response-data": map[string]any{
								"duration": "16021",
								"started":  "true",
							},
						}},
					}},
				})
				return
			}
			writePlist(map[string]any{"status": int64(0), "all-work-completed": true})
		case "/SGCourier/uploadResponses/":
			dec := gunzipStrict(t, r)
			doc, _ := plist.UnmarshalXMLDict(dec)
			act := doc["payload"].([]any)[0].(map[string]any)["actions"].([]any)[0].(map[string]any)
			switch act["action"].(string) {
			case "hash-track":
				dlEchoRawXML = string(dec)
				// uploadResponses encodes response-data numbers/bools as <integer> and <true/>
				writePlist(map[string]any{
					"status": int64(0),
					"payload": []any{map[string]any{
						"cloud-id": int64(cloudID),
						"actions": []any{map[string]any{
							"action": "prepare-track",
							"assets": map[string]any{"audio": map[string]any{"hash-type": "md5", "upload-type": "clean"}},
							"response-data": map[string]any{
								"duration": int64(16021),
								"started":  true,
							},
						}},
					}},
				})
			case "prepare-track":
				upEchoRawXML = string(dec)
				aud := act["assets"].(map[string]any)["audio"].(map[string]any)
				sz := aud["file-size"].(int64)
				mraw, _ := hex.DecodeString(aud["hash-value"].(string))
				writePlist(map[string]any{
					"status": int64(0),
					"payload": []any{map[string]any{
						"cloud-id": int64(cloudID),
						"actions": []any{map[string]any{
							"action": "upload-track",
							"assets": map[string]any{
								"audio": map[string]any{
									"upload-info": map[string]any{
										"operations": []any{map[string]any{
											"method":   "PUT",
											"endpoint": srv.URL + "/blob/audio",
											"requiredHeaders": []any{
												map[string]any{"clientGenerated": true, "key": "Date"},
												map[string]any{"key": "Content-MD5", "value": base64.StdEncoding.EncodeToString(mraw)},
											},
											"content": map[string]any{"type": "byterange", "offset": int64(0), "length": sz},
										}},
									},
								},
							},
							"response-data": map[string]any{"done": true},
						}},
					}},
				})
			case "upload-track":
				stage = 9
				writePlist(map[string]any{
					"status": int64(0),
					"payload": []any{map[string]any{
						"cloud-id": int64(cloudID),
						"actions":  []any{map[string]any{"action": "complete"}},
					}},
				})
			}
		case "/blob/audio":
			_, _ = io.ReadAll(r.Body)
			w.WriteHeader(200)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	origStorefront := "143462-1,31"
	sess := &account.StoreSession{
		DSID: "1001", PasswordToken: "TOK", Storefront: origStorefront, Cookies: &account.CookieJar{},
	}
	store := &mockStoreRequester{hc: srv.Client(), profile: &account.DeviceProfile{StoreGUID: "GUID1"}, bag: map[string]any{}}
	cl, err := cloudlibrary.NewClient(store, sess,
		cloudlibrary.WithHTTPClient(srv.Client()),
		cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{
			EnableURL:      srv.URL + "/commerce/music/cloudLibrary/enable",
			UCGovernorBase: srv.URL,
			DAAPBase:       srv.URL,
		}),
		cloudlibrary.WithSleepFunc(func(context.Context, time.Duration) error { return nil }),
	)
	if err != nil {
		t.Fatal(err)
	}

	m4a := buildSyntheticM4A(t, bytes.Repeat([]byte{0x11}, 256), "mp4a", false)
	if _, err := cl.Upload(context.Background(), cloudlibrary.UploadRequest{
		Audio: m4a,
		Metadata: cloudlibrary.UploadMetadata{
			Title: "Held Type Test", DurationMS: 16021, SampleRate: 44100, BitRateKbps: 256,
			Format: cloudlibrary.FormatM4A, AudioCodec: cloudlibrary.CodecAAC, AudioCodecSub: 2,
		},
	}); err != nil {
		t.Fatalf("Upload: %v", err)
	}

	// 1. Caller's session.Storefront must NOT be mutated!
	if sess.Storefront != origStorefront {
		t.Fatalf("session.Storefront mutated from %q to %q", origStorefront, sess.Storefront)
	}

	// 2. response-data XML types must be preserved verbatim in both directions.
	if !strings.Contains(dlEchoRawXML, "<string>16021</string>") || !strings.Contains(dlEchoRawXML, "<string>true</string>") {
		t.Fatalf("hash-track response-data drifted from <string> types:\n%s", dlEchoRawXML)
	}
	if !strings.Contains(upEchoRawXML, "<integer>16021</integer>") || !strings.Contains(upEchoRawXML, "<true/>") {
		t.Fatalf("prepare-track response-data drifted from <integer>/<true/> types:\n%s", upEchoRawXML)
	}

	// 3. UCGovernor/SGCourier signed calls must sign gzipped wire bytes (HasSignData=false, gzip magic 1f 8b).
	store.mu.Lock()
	defer store.mu.Unlock()
	for _, call := range store.calls {
		if strings.Contains(call.URL, "UCGovernor") || strings.Contains(call.URL, "SGCourier") || strings.Contains(call.URL, "updateLibrary") {
			if call.Opts.NoSign {
				t.Fatalf("expected SAP signing on %s", call.URL)
			}
			if call.Opts.HasSignData {
				t.Fatalf("must sign gzipped wire body (HasSignData=false) on %s", call.URL)
			}
			if len(call.Body) < 2 || call.Body[0] != 0x1f || call.Body[1] != 0x8b {
				t.Fatalf("expected gzip wire body on %s", call.URL)
			}
			if !strings.Contains(call.Storefront, ",42 t:musicstore1") {
				t.Fatalf("expected desktop storefront on %s, got %q", call.URL, call.Storefront)
			}
		}
	}
}

func TestHeldNonMP4WholeFileHashAndMultiOpByterangeUpload(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		format cloudlibrary.AudioFormat
		codec  uint32
		raw    []byte
	}{
		{"mp3_320", cloudlibrary.FormatMP3, cloudlibrary.CodecMP3, append([]byte{0xff, 0xfb, 0x90, 0x00}, bytes.Repeat([]byte{0xaa, 0x55}, 512)...)},
		{"flac_24_96", cloudlibrary.FormatFLAC, cloudlibrary.CodecFLAC, append([]byte("fLaC"), bytes.Repeat([]byte{0x33, 0x77}, 600)...)},
	} {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var (
				mu            sync.Mutex
				stage         int
				seenAudioHash string
				chunk1        []byte
				chunk2        []byte
			)
			var srv *httptest.Server
			srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				writePlist := func(doc map[string]any) {
					b, _ := plist.MarshalXML(doc)
					w.Header().Set("Content-Type", "application/x-apple-plist")
					_, _ = w.Write(b)
				}
				switch r.URL.Path {
				case "/commerce/music/cloudLibrary/enable":
					writePlist(map[string]any{"status": int64(0), "cloud-info": map[string]any{"cuid": "33333333333333333333333333333333", "troveid": "44444444444444444444444444444444"}})
				case "/WebObjects/MZDaap.woa/daap/login":
					var b testDMAPBuf
					b.container("mlog", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("mlid", 202) })
					_, _ = w.Write(b.bytes())
				case "/WebObjects/MZDaap.woa/daap/update":
					var b testDMAPBuf
					b.container("mupd", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("musr", 700) })
					_, _ = w.Write(b.bytes())
				case "/WebObjects/MZDaap.woa/daap/databases/1/edit":
					var b testDMAPBuf
					b.container("mebp", func(x *testDMAPBuf) {
						x.u32("mstt", 200)
						x.u32("musr", 701)
						x.container("mlcl", func(y *testDMAPBuf) {
							y.container("mlit", func(z *testDMAPBuf) {
								z.u32("miid", 9001)
								z.u32("mstt", 200)
							})
						})
						x.u8("mupr", 1)
					})
					_, _ = w.Write(b.bytes())
				case "/WebObjects/MZDaap.woa/daap/databases/1/items":
					var b testDMAPBuf
					b.container("adbs", func(x *testDMAPBuf) {
						x.u32("mstt", 200)
						x.container("mlcl", func(y *testDMAPBuf) {
							y.container("mlit", func(z *testDMAPBuf) {
								z.u32("miid", 9001)
								z.str("ulid", "i.MULTIOP")
								z.u8("aeCM", 3)
								z.u8("mavl", 1)
							})
						})
					})
					_, _ = w.Write(b.bytes())
				case "/WebObjects/UCGovernor.woa/wa/requestCloudLibraryUpdate":
					_ = gunzipStrict(t, r)
					writePlist(map[string]any{"status": int64(0), "update-id": "f00d", "url": srv.URL + "/updateLibrary/"})
				case "/updateLibrary/":
					_ = gunzipStrict(t, r)
					writePlist(map[string]any{"status": int64(0), "retry-in-ms": int64(5)})
				case "/WebObjects/UCGovernor.woa/wa/checkCloudUpdateStatus":
					_ = gunzipStrict(t, r)
					writePlist(map[string]any{
						"status": int64(0), "session-id": int64(888),
						"additional-fields-url": srv.URL + "/getLibraryUpdateResponse/",
						"download-requests-url": srv.URL + "/SGCourier/downloadRequests/",
						"upload-responses-url":  srv.URL + "/SGCourier/uploadResponses/",
					})
				case "/getLibraryUpdateResponse/":
					_ = gunzipStrict(t, r)
					writePlist(map[string]any{"status": int64(0), "tracks": []any{map[string]any{"cloud-id": int64(9001)}}})
				case "/SGCourier/downloadRequests/":
					_ = gunzipStrict(t, r)
					if stage == 0 {
						stage = 1
						writePlist(map[string]any{
							"status": int64(0), "sequence-id": int64(1),
							"payload": []any{map[string]any{
								"cloud-id": int64(9001),
								"actions": []any{map[string]any{
									"action":        "hash-track",
									"assets":        map[string]any{"audio": map[string]any{"hash-type": "sha256"}},
									"response-data": map[string]any{"k": "v"},
								}},
							}},
						})
						return
					}
					writePlist(map[string]any{"status": int64(0), "all-work-completed": true})
				case "/SGCourier/uploadResponses/":
					dec := gunzipStrict(t, r)
					doc, _ := plist.UnmarshalXMLDict(dec)
					act := doc["payload"].([]any)[0].(map[string]any)["actions"].([]any)[0].(map[string]any)
					switch act["action"].(string) {
					case "hash-track":
						seenAudioHash = act["assets"].(map[string]any)["audio"].(map[string]any)["hash-value"].(string)
						writePlist(map[string]any{
							"status": int64(0),
							"payload": []any{map[string]any{
								"cloud-id": int64(9001),
								"actions": []any{map[string]any{
									"action":        "prepare-track",
									"assets":        map[string]any{"audio": map[string]any{"upload-type": "transcode", "codec": "aac", "bit-rate": int64(256)}},
									"response-data": map[string]any{"k": "v"},
								}},
							}},
						})
					case "prepare-track":
						total := int(act["assets"].(map[string]any)["audio"].(map[string]any)["file-size"].(int64))
						half := total / 2
						rest := total - half
						m1 := md5.Sum(tc.raw[:half])
						m2 := md5.Sum(tc.raw[half:])
						writePlist(map[string]any{
							"status": int64(0),
							"payload": []any{map[string]any{
								"cloud-id": int64(9001),
								"actions": []any{map[string]any{
									"action": "upload-track",
									"assets": map[string]any{
										"audio": map[string]any{
											"upload-info": map[string]any{
												"operations": []any{
													map[string]any{
														"method":   "PUT",
														"endpoint": srv.URL + "/blob/part1",
														"requiredHeaders": []any{
															map[string]any{"clientGenerated": true, "key": "Date"},
															map[string]any{"key": "Content-MD5", "value": base64.StdEncoding.EncodeToString(m1[:])},
														},
														"content": map[string]any{"type": "byterange", "offset": int64(0), "length": int64(half)},
													},
													map[string]any{
														"method":   "PUT",
														"endpoint": srv.URL + "/blob/part2",
														"requiredHeaders": []any{
															map[string]any{"clientGenerated": true, "key": "Date"},
															map[string]any{"key": "Content-MD5", "value": base64.StdEncoding.EncodeToString(m2[:])},
														},
														"content": map[string]any{"type": "byterange", "offset": int64(half), "length": int64(rest)},
													},
												},
											},
										},
									},
									"response-data": map[string]any{"k": "v"},
								}},
							}},
						})
					case "upload-track":
						stage = 9
						writePlist(map[string]any{
							"status": int64(0),
							"payload": []any{map[string]any{
								"cloud-id": int64(9001),
								"actions":  []any{map[string]any{"action": "complete"}},
							}},
						})
					}
				case "/blob/part1":
					chunk1, _ = io.ReadAll(r.Body)
					w.WriteHeader(200)
				case "/blob/part2":
					chunk2, _ = io.ReadAll(r.Body)
					w.WriteHeader(200)
				default:
					w.WriteHeader(404)
				}
			}))
			defer srv.Close()

			sess := &account.StoreSession{DSID: "1", PasswordToken: "T", Storefront: "143462-1,31", Cookies: &account.CookieJar{}}
			store := &mockStoreRequester{hc: srv.Client(), profile: &account.DeviceProfile{StoreGUID: "G"}, bag: map[string]any{}}
			cl, err := cloudlibrary.NewClient(store, sess,
				cloudlibrary.WithHTTPClient(srv.Client()),
				cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{
					EnableURL:      srv.URL + "/commerce/music/cloudLibrary/enable",
					UCGovernorBase: srv.URL,
					DAAPBase:       srv.URL,
				}),
				cloudlibrary.WithSleepFunc(func(context.Context, time.Duration) error { return nil }),
			)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := cl.Upload(context.Background(), cloudlibrary.UploadRequest{
				Audio: tc.raw,
				Metadata: cloudlibrary.UploadMetadata{
					Title: tc.name, DurationMS: 10000, SampleRate: 44100, BitRateKbps: 320,
					Format: tc.format, AudioCodec: tc.codec,
				},
			}); err != nil {
				t.Fatalf("Upload(%s): %v", tc.name, err)
			}
			if seenAudioHash != sha256HexUpper(tc.raw) {
				t.Fatalf("%s hash = %q, want full-file SHA-256 %q", tc.name, seenAudioHash, sha256HexUpper(tc.raw))
			}
			reassembled := append(append([]byte(nil), chunk1...), chunk2...)
			if !bytes.Equal(reassembled, tc.raw) {
				t.Fatalf("%s multi-op reassembled len=%d differs from source len=%d", tc.name, len(reassembled), len(tc.raw))
			}
		})
	}
}

func TestHeldErrorPropagationAndContextCancellation(t *testing.T) {
	t.Parallel()

	t.Run("ucgovernor_4002_rejected", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writePlist := func(doc map[string]any) {
				b, _ := plist.MarshalXML(doc)
				_, _ = w.Write(b)
			}
			switch r.URL.Path {
			case "/commerce/music/cloudLibrary/enable":
				writePlist(map[string]any{"status": int64(0), "cloud-info": map[string]any{"cuid": "a1", "troveid": "b1"}})
			case "/WebObjects/MZDaap.woa/daap/login":
				var b testDMAPBuf
				b.container("mlog", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("mlid", 1) })
				_, _ = w.Write(b.bytes())
			case "/WebObjects/MZDaap.woa/daap/update":
				var b testDMAPBuf
				b.container("mupd", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("musr", 1) })
				_, _ = w.Write(b.bytes())
			case "/WebObjects/UCGovernor.woa/wa/requestCloudLibraryUpdate":
				writePlist(map[string]any{"status": int64(0), "update-id": "1234", "url": srv.URL + "/updateLibrary/"})
			case "/updateLibrary/":
				writePlist(map[string]any{"status": int64(0), "retry-in-ms": int64(1)})
			case "/WebObjects/UCGovernor.woa/wa/checkCloudUpdateStatus":
				writePlist(map[string]any{"status": int64(4002)})
			}
		}))
		defer srv.Close()
		sess := &account.StoreSession{DSID: "1", PasswordToken: "T", Storefront: "143462-1,31", Cookies: &account.CookieJar{}}
		store := &mockStoreRequester{hc: srv.Client(), profile: &account.DeviceProfile{StoreGUID: "G"}, bag: map[string]any{}}
		cl, _ := cloudlibrary.NewClient(store, sess,
			cloudlibrary.WithHTTPClient(srv.Client()),
			cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{EnableURL: srv.URL + "/commerce/music/cloudLibrary/enable", UCGovernorBase: srv.URL, DAAPBase: srv.URL}),
			cloudlibrary.WithSleepFunc(func(context.Context, time.Duration) error { return nil }),
		)
		_, err := cl.Upload(context.Background(), cloudlibrary.UploadRequest{
			Audio:    buildSyntheticM4A(t, []byte("abcd"), "mp4a", false),
			Metadata: cloudlibrary.UploadMetadata{Title: "Fail 4002", DurationMS: 1000, Format: cloudlibrary.FormatM4A, AudioCodec: cloudlibrary.CodecAAC},
		})
		if !errors.Is(err, cloudlibrary.ErrUploadRejected) {
			t.Fatalf("err = %v, want ErrUploadRejected", err)
		}
		var pe *cloudlibrary.ProtocolError
		if !errors.As(err, &pe) || pe.Code != 4002 {
			t.Fatalf("expected *ProtocolError with Code=4002, got %T (%+v)", err, pe)
		}
	})

	t.Run("daap_per_item_error_not_swallowed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/WebObjects/MZDaap.woa/daap/login":
				var b testDMAPBuf
				b.container("mlog", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("mlid", 1) })
				_, _ = w.Write(b.bytes())
			case "/WebObjects/MZDaap.woa/daap/update":
				var b testDMAPBuf
				b.container("mupd", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("musr", 10) })
				_, _ = w.Write(b.bytes())
			case "/WebObjects/MZDaap.woa/daap/databases/1/edit":
				var b testDMAPBuf
				b.container("mebp", func(x *testDMAPBuf) {
					x.u32("mstt", 200)
					x.u32("musr", 10)
					x.container("mlcl", func(y *testDMAPBuf) {
						y.container("mlit", func(z *testDMAPBuf) {
							z.u32("miid", 999)
							z.u32("mstt", 404)
						})
					})
				})
				_, _ = w.Write(b.bytes())
			}
		}))
		defer srv.Close()
		sess := &account.StoreSession{DSID: "1", PasswordToken: "T", Storefront: "143462-1,31", Cookies: &account.CookieJar{}}
		store := &mockStoreRequester{hc: srv.Client(), profile: &account.DeviceProfile{StoreGUID: "G"}, bag: map[string]any{}}
		cl, _ := cloudlibrary.NewClient(store, sess, cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{DAAPBase: srv.URL}))
		_, err := cl.DeleteTracks(context.Background(), []uint32{999}, cloudlibrary.DeleteEverywhere)
		if !errors.Is(err, cloudlibrary.ErrDAAPError) {
			t.Fatalf("DeleteTracks per-item 404 err = %v, want ErrDAAPError", err)
		}
		var pe *cloudlibrary.ProtocolError
		if !errors.As(err, &pe) || pe.Code != 404 {
			t.Fatalf("expected *ProtocolError with Code=404, got %T (%+v)", err, pe)
		}
	})

	t.Run("poll_context_canceled", func(t *testing.T) {
		var srv *httptest.Server
		srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			writePlist := func(doc map[string]any) { b, _ := plist.MarshalXML(doc); _, _ = w.Write(b) }
			switch r.URL.Path {
			case "/commerce/music/cloudLibrary/enable":
				writePlist(map[string]any{"status": int64(0), "cloud-info": map[string]any{"cuid": "a1", "troveid": "b1"}})
			case "/WebObjects/MZDaap.woa/daap/login":
				var b testDMAPBuf
				b.container("mlog", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("mlid", 1) })
				_, _ = w.Write(b.bytes())
			case "/WebObjects/MZDaap.woa/daap/update":
				var b testDMAPBuf
				b.container("mupd", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("musr", 1) })
				_, _ = w.Write(b.bytes())
			case "/WebObjects/UCGovernor.woa/wa/requestCloudLibraryUpdate":
				writePlist(map[string]any{"status": int64(0), "update-id": "1234", "url": srv.URL + "/updateLibrary/"})
			case "/updateLibrary/":
				writePlist(map[string]any{"status": int64(0), "retry-in-ms": int64(5000)})
			}
		}))
		defer srv.Close()
		ctx, cancel := context.WithCancel(context.Background())
		sess := &account.StoreSession{DSID: "1", PasswordToken: "T", Storefront: "143462-1,31", Cookies: &account.CookieJar{}}
		store := &mockStoreRequester{hc: srv.Client(), profile: &account.DeviceProfile{StoreGUID: "G"}, bag: map[string]any{}}
		cl, _ := cloudlibrary.NewClient(store, sess,
			cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{EnableURL: srv.URL + "/commerce/music/cloudLibrary/enable", UCGovernorBase: srv.URL, DAAPBase: srv.URL}),
			cloudlibrary.WithSleepFunc(func(c context.Context, _ time.Duration) error {
				cancel()
				return c.Err()
			}),
		)
		_, err := cl.Upload(ctx, cloudlibrary.UploadRequest{
			Audio:    buildSyntheticM4A(t, []byte("abcd"), "mp4a", false),
			Metadata: cloudlibrary.UploadMetadata{Title: "Cancel", DurationMS: 1000, Format: cloudlibrary.FormatM4A, AudioCodec: cloudlibrary.CodecAAC},
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want context.Canceled", err)
		}
	})
}

func TestHeldDeleteHonorSettingAndStrictMP4Co64(t *testing.T) {
	t.Parallel()
	srv := newMockCloudServer(t, false)
	cl, _, _ := newAcceptanceClient(t, srv)

	if _, err := cl.DeleteTracks(context.Background(), []uint32{42}, cloudlibrary.DeleteHonorUserSetting); err != nil {
		t.Fatalf("DeleteTracks(HonorUserSetting): %v", err)
	}
	nodes, err := parseTestDMAP(srv.lastDeleteDMAP)
	if err != nil || len(nodes) != 1 || nodes[0].find("ajDM").u32() != 1 {
		t.Fatalf("expected ajDM=1 for DeleteHonorUserSetting, got %+v err=%v", nodes, err)
	}

	// StrictAppleMP4Padding on non-M4A must fail with ErrInvalidRequest
	if _, err := cl.Upload(context.Background(), cloudlibrary.UploadRequest{
		Audio:                 []byte("fLaC0000"),
		StrictAppleMP4Padding: true,
		Metadata:              cloudlibrary.UploadMetadata{Title: "Bad Pad", DurationMS: 1000, Format: cloudlibrary.FormatFLAC, AudioCodec: cloudlibrary.CodecFLAC},
	}); !errors.Is(err, cloudlibrary.ErrInvalidRequest) {
		t.Fatalf("StrictAppleMP4Padding on FLAC err = %v, want ErrInvalidRequest", err)
	}

	// Build an M4A using co64 (64-bit chunk offset) and verify PadAppleStrictMP4 shifts co64 accurately.
	mdatPayload := []byte("CO64_PAYLOAD_TEST_BYTES_01234567")
	ftyp := mp4Box("ftyp", []byte("M4A \x00\x00\x00\x00M4A isom"))
	mvhd := mp4Box("mvhd", make([]byte, 100))
	co64Payload := make([]byte, 16)
	binary.BigEndian.PutUint32(co64Payload[4:8], 1)
	co64 := mp4Box("co64", co64Payload)
	moov := mp4Box("moov", append(mvhd, mp4Box("trak", mp4Box("mdia", mp4Box("minf", mp4Box("stbl", co64))))...))
	mdat := mp4Box("mdat", mdatPayload)
	origOffset := uint64(len(ftyp) + len(moov) + 8)
	co64Idx := bytes.Index(moov, []byte("co64"))
	binary.BigEndian.PutUint64(moov[co64Idx+12:co64Idx+20], origOffset)
	orig := append(append(ftyp, moov...), mdat...)

	padded, err := cloudlibrary.PadAppleStrictMP4(orig, 1024, 512, 44100)
	if err != nil {
		t.Fatalf("PadAppleStrictMP4(co64): %v", err)
	}
	mdatOff, mdatHdr, _, ok := findMP4Box(padded, "mdat")
	if !ok {
		t.Fatal("missing mdat after PadAppleStrictMP4")
	}
	pIdx := bytes.Index(padded, []byte("co64"))
	if pIdx < 0 {
		t.Fatal("missing co64 after PadAppleStrictMP4")
	}
	gotCO64 := binary.BigEndian.Uint64(padded[pIdx+12 : pIdx+20])
	if wantCO64 := uint64(mdatOff + mdatHdr); gotCO64 != wantCO64 {
		t.Fatalf("co64 offset = %d, want %d", gotCO64, wantCO64)
	}
}

func TestHeldConcurrentBootstrapAndDAAPRaceSafety(t *testing.T) {
	t.Parallel()
	var enableCalls atomic.Int32
	var daapRev atomic.Uint32
	daapRev.Store(88)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/commerce/music/cloudLibrary/enable":
			enableCalls.Add(1)
			b, _ := plist.MarshalXML(map[string]any{"status": int64(0), "cloud-info": map[string]any{"cuid": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "troveid": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"}})
			_, _ = w.Write(b)
		case "/WebObjects/MZDaap.woa/daap/login":
			var b testDMAPBuf
			b.container("mlog", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("mlid", 77) })
			_, _ = w.Write(b.bytes())
		case "/WebObjects/MZDaap.woa/daap/update":
			var b testDMAPBuf
			b.container("mupd", func(x *testDMAPBuf) { x.u32("mstt", 200); x.u32("musr", daapRev.Load()) })
			_, _ = w.Write(b.bytes())
		case "/WebObjects/MZDaap.woa/daap/databases/1/items":
			var b testDMAPBuf
			b.container("adbs", func(x *testDMAPBuf) { x.u32("mstt", 200); x.container("mlcl", func(*testDMAPBuf) {}) })
			_, _ = w.Write(b.bytes())
		case "/WebObjects/MZDaap.woa/daap/databases/1/edit":
			nr := daapRev.Add(1)
			var b testDMAPBuf
			b.container("mebp", func(x *testDMAPBuf) {
				x.u32("mstt", 200)
				x.u32("musr", nr)
				x.container("mlcl", func(y *testDMAPBuf) {
					y.container("mlit", func(z *testDMAPBuf) {
						z.u32("miid", 1)
						z.u32("mstt", 200)
					})
				})
				x.u8("mupr", 1)
			})
			_, _ = w.Write(b.bytes())
		}
	}))
	defer srv.Close()

	sess := &account.StoreSession{DSID: "1", PasswordToken: "T", Storefront: "143462-1,31", Cookies: &account.CookieJar{}}
	store := &mockStoreRequester{hc: srv.Client(), profile: &account.DeviceProfile{StoreGUID: "G"}, bag: map[string]any{}}
	cl, err := cloudlibrary.NewClient(store, sess, cloudlibrary.WithEndpoints(cloudlibrary.Endpoints{
		EnableURL: srv.URL + "/commerce/music/cloudLibrary/enable",
		DAAPBase:  srv.URL,
	}))
	if err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errs := make(chan error, 12)
	for i := 0; i < 4; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			if _, err := cl.Bootstrap(context.Background()); err != nil {
				errs <- fmt.Errorf("Bootstrap: %w", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, _, err := cl.ListTracks(context.Background()); err != nil {
				errs <- fmt.Errorf("ListTracks: %w", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := cl.DeleteTracks(context.Background(), []uint32{1}, cloudlibrary.DeleteEverywhere); err != nil {
				errs <- fmt.Errorf("DeleteTracks: %w", err)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if sess.Storefront != "143462-1,31" {
		t.Fatalf("session.Storefront changed under concurrency: %q", sess.Storefront)
	}
}
