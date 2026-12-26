package wrapper

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func testJSONResponse(payload any) *http.Response {
	raw, _ := json.Marshal(payload)
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(bytes.NewReader(raw)),
	}
}

func TestRemoteWrapperRejectsUnsafeReturnedURLs(t *testing.T) {
	t.Parallel()

	goodHexKey := hex.EncodeToString(bytes.Repeat([]byte{0x12}, 16))
	goodHexIV := hex.EncodeToString(bytes.Repeat([]byte{0x34}, 16))

	unsafeURLs := []struct {
		name string
		raw  string
	}{
		{"file_scheme", "file:///etc/passwd"},
		{"ftp_scheme", "ftp://cdn.example/master.m3u8"},
		{"gopher_scheme", "gopher://cdn.example:70/1"},
		{"javascript_scheme", "javascript:alert(1)"},
		{"data_scheme", "data:text/plain;base64,QQ=="},
		{"skd_scheme", "skd://itunes.apple.com/k"},
		{"scheme_relative", "//cdn.example/master.m3u8"},
		{"relative_path", "/etc/passwd"},
		{"opaque_http", "http:127.0.0.1"},
		{"userinfo_pass", "https://secretuser:secretpass@cdn.example/master.m3u8"},
		{"userinfo_only", "https://secrettoken@cdn.example/master.m3u8"},
		{"userinfo_empty", "https://@cdn.example/master.m3u8"},
		{"loopback_v4", "http://127.0.0.1:8080/api/settings"},
		{"loopback_v4_https", "https://127.0.0.1/master.m3u8"},
		{"loopback_v4_other", "http://127.0.0.2/master.m3u8"},
		{"loopback_localhost", "http://localhost:8080/api/settings"},
		{"loopback_localhost_dot", "http://localhost./api/settings"},
		{"loopback_sub_localhost", "http://evil.localhost/master.m3u8"},
		{"loopback_v6", "http://[::1]:8080/api/settings"},
		{"loopback_v4_mapped", "http://[::ffff:127.0.0.1]/master.m3u8"},
		{"aws_metadata", "http://169.254.169.254/latest/meta-data/"},
		{"rfc1918_10", "http://10.0.0.1/master.m3u8"},
		{"rfc1918_172", "http://172.16.0.1/master.m3u8"},
		{"rfc1918_192", "http://192.168.1.1/master.m3u8"},
		{"cgnat_100", "http://100.64.0.1/master.m3u8"},
		{"unspecified_v4", "http://0.0.0.0/master.m3u8"},
		{"this_network_v4", "http://0.0.0.1/master.m3u8"},
		{"unspecified_v6", "http://[::]/master.m3u8"},
		{"link_local_v6", "http://[fe80::1]/master.m3u8"},
		{"link_local_v6_zone", "http://[fe80::1%25eth0]/master.m3u8"},
		{"ula_v6_fc", "http://[fc00::1]/master.m3u8"},
		{"ula_v6_fd", "http://[fd12:3456::1]/master.m3u8"},
		{"mapped_metadata", "http://[::ffff:169.254.169.254]/latest/meta-data/"},
		{"mapped_private", "http://[::ffff:10.0.0.1]/master.m3u8"},
		{"nat64_metadata", "http://[64:ff9b::169.254.169.254]/latest/meta-data/"},
		{"sixtofour_metadata", "http://[2002:a9fe:a9fe::]/latest/meta-data/"},
		{"v4_compat_loopback", "http://[::127.0.0.1]/master.m3u8"},
		{"multicast_v4", "http://224.0.0.1/master.m3u8"},
		{"reserved_v4", "http://240.0.0.1/master.m3u8"},
		{"broadcast_v4", "http://255.255.255.255/master.m3u8"},
		{"decimal_ipv4", "http://2130706433/master.m3u8"},
		{"hex_ipv4", "http://0x7f000001/master.m3u8"},
		{"octal_ipv4", "http://0177.0.0.1/master.m3u8"},
		{"short_ipv4", "http://127.1/master.m3u8"},
		{"short_metadata_ipv4", "http://169.254.43518/latest/meta-data/"},
		{"hex_metadata_ipv4", "http://0xa9fea9fe/latest/meta-data/"},
		{"gcp_metadata", "http://metadata.google.internal/computeMetadata/v1/"},
		{"gcp_metadata_goog", "http://metadata.goog/computeMetadata/v1/"},
		{"internal_tld", "http://service.internal/master.m3u8"},
		{"local_mdns", "http://printer.local/master.m3u8"},
		{"home_arpa", "http://nas.home.arpa/master.m3u8"},
		{"single_label", "http://redis:6379/master.m3u8"},
		{"percent_encoded_ipv4", "http://127%2e0%2e0%2e1/master.m3u8"},
		{"percent_encoded_localhost", "http://%6c%6f%63%61%6c%68%6f%73%74/master.m3u8"},
		{"backslash_authority", `https://cdn.example\@127.0.0.1/master.m3u8`},
		{"port_zero", "https://cdn.example:0/master.m3u8"},
		{"port_overflow", "https://cdn.example:70000/master.m3u8"},
		{"empty_port", "https://cdn.example:/master.m3u8"},
		{"crlf_injection", "https://cdn.example/master.m3u8\r\nX-Test: 1"},
	}

	var mode atomic.Value
	mode.Store("good")
	var currentRaw atomic.Value
	currentRaw.Store("https://cdn.example/good.m3u8")

	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		raw := currentRaw.Load().(string)
		m := mode.Load().(string)
		switch req.URL.Path {
		case "/m3u8":
			return testJSONResponse(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{"m3u8": raw},
			}), nil
		case "/webplayback":
			data := map[string]any{
				"m3u8":         "https://mvod.itunes.apple.com/good.m3u8",
				"keyServerUrl": "https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense",
				"keyCertUrl":   "https://s.mzstatic.com/cert.der",
			}
			switch m {
			case "wp_m3u8":
				data["m3u8"] = raw
			case "wp_ks":
				data["keyServerUrl"] = raw
			case "wp_cert":
				data["keyCertUrl"] = raw
			}
			return testJSONResponse(map[string]any{"code": 0, "msg": "SUCCESS", "data": data}), nil
		case "/classic":
			assetURL := "https://mvod.itunes.apple.com/good.m4v"
			artURL := "https://is1-ssl.mzstatic.com/art.jpg"
			switch m {
			case "classic_url":
				assetURL = raw
			case "classic_art":
				artURL = raw
			}
			return testJSONResponse(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"adamId": "100",
					"assets": []map[string]any{{
						"flavor":     "1080p",
						"url":        assetURL,
						"artworkUrl": artURL,
						"keys": map[string]any{
							"video": map[string]any{"trackId": 1, "key": goodHexKey, "iv": goodHexIV},
						},
					}},
				},
			}), nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
		}
	})

	c, err := NewClient(
		Config{Address: "https://wrapper.example.com"},
		WithHTTPClient(&http.Client{Transport: tr}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	for _, tc := range unsafeURLs {
		currentRaw.Store(tc.raw)

		// 1. /m3u8
		mode.Store("m3u8")
		if got, err := c.M3U8(context.Background(), "m3u8-"+tc.name); !errors.Is(err, ErrWrapperResponse) {
			t.Errorf("M3U8(%s=%q) = (%q, %v), want ErrWrapperResponse", tc.name, tc.raw, got, err)
		} else if strings.Contains(err.Error(), "secretpass") || strings.Contains(err.Error(), "secrettoken") {
			t.Errorf("M3U8(%s) error leaked credentials: %v", tc.name, err)
		}

		// 2. /webplayback m3u8, keyServerUrl, keyCertUrl
		for _, field := range []string{"wp_m3u8", "wp_ks", "wp_cert"} {
			mode.Store(field)
			if got, err := c.WebPlayback(context.Background(), field+"-"+tc.name); !errors.Is(err, ErrWrapperResponse) {
				t.Errorf("WebPlayback(%s %s=%q) = (%+v, %v), want ErrWrapperResponse", field, tc.name, tc.raw, got, err)
			}
		}

		// 3. /classic assets[].url and assets[].artworkUrl
		for _, field := range []string{"classic_url", "classic_art"} {
			mode.Store(field)
			if got, err := c.Classic(context.Background(), field+"-"+tc.name, ClassicOptions{}); !errors.Is(err, ErrWrapperResponse) {
				t.Errorf("Classic(%s %s=%q) = (%+v, %v), want ErrWrapperResponse", field, tc.name, tc.raw, got, err)
			}
		}
	}

	// Verify rejected responses were NOT cached: switching the same adamID to a valid URL must succeed.
	mode.Store("good")
	currentRaw.Store("https://aod.itunes.apple.com/good.m3u8")
	if got, err := c.M3U8(context.Background(), "m3u8-aws_metadata"); err != nil || got != "https://aod.itunes.apple.com/good.m3u8" {
		t.Fatalf("M3U8 after rejected call = (%q, %v), want valid URL", got, err)
	}
	if got, err := c.WebPlayback(context.Background(), "wp_m3u8-aws_metadata"); err != nil || got.HLSPlaylistURL != "https://mvod.itunes.apple.com/good.m3u8" {
		t.Fatalf("WebPlayback after rejected call = (%+v, %v), want valid URL", got, err)
	}
	if got, err := c.Classic(context.Background(), "classic_url-aws_metadata", ClassicOptions{}); err != nil || len(got.Assets) != 1 {
		t.Fatalf("Classic after rejected call = (%+v, %v), want valid asset", got, err)
	}

	// Verify MVFairPlayKey rejects unsafe caller-supplied keyServerUrl / keyCertUrl.
	if _, err := c.MVFairPlayKey(context.Background(), "123", "skd://itunes.apple.com/k", MVKeyOptions{
		KeyServerURL: "http://169.254.169.254/latest/meta-data/",
	}); err == nil {
		t.Fatal("MVFairPlayKey accepted metadata keyServerUrl")
	}
	if _, err := c.MVFairPlayKey(context.Background(), "123", "skd://itunes.apple.com/k", MVKeyOptions{
		KeyCertURL: "file:///etc/passwd",
	}); err == nil {
		t.Fatal("MVFairPlayKey accepted file:// keyCertUrl")
	}
}

func TestRemoteWrapperAllowsLegitimateAppleCDNAndLoopbackTestServers(t *testing.T) {
	t.Parallel()

	goodHexKey := hex.EncodeToString(bytes.Repeat([]byte{0x12}, 16))
	goodHexIV := hex.EncodeToString(bytes.Repeat([]byte{0x34}, 16))

	// 1. Remote wrapper allows legitimate Apple CDN URLs (https and http, plus public IP literals).
	validRemoteURLs := []string{
		"https://aod.itunes.apple.com/itunes-assets/Music/master.m3u8",
		"http://aod.itunes.apple.com/itunes-assets/Music/master.m3u8",
		"https://mvod.itunes.apple.com/itunes-assets/Video/master.m3u8",
		"https://play.itunes.apple.com/WebObjects/MZPlay.woa/wa/acquireWebPlaybackLicense",
		"https://s.mzstatic.com/cert.der",
		"https://is1-ssl.mzstatic.com/image/thumb/art.jpg",
		"https://17.253.144.10/master.m3u8",
		"https://[2620:149:a44::10]/master.m3u8",
	}

	var wantURL atomic.Value
	tr := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		u := wantURL.Load().(string)
		switch req.URL.Path {
		case "/m3u8":
			return testJSONResponse(map[string]any{"code": 0, "msg": "SUCCESS", "data": map[string]any{"m3u8": u}}), nil
		case "/webplayback":
			return testJSONResponse(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{"m3u8": u, "keyServerUrl": u, "keyCertUrl": u},
			}), nil
		case "/classic":
			return testJSONResponse(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"adamId": "100",
					"assets": []map[string]any{{
						"url": u, "artworkUrl": u,
						"keys": map[string]any{"audio": map[string]any{"trackId": 1, "key": goodHexKey, "iv": goodHexIV}},
					}},
				},
			}), nil
		default:
			return &http.Response{StatusCode: http.StatusNotFound, Body: http.NoBody}, nil
		}
	})

	remoteClient, err := NewClient(
		Config{Address: "https://wrapper.example.com"},
		WithHTTPClient(&http.Client{Transport: tr}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer remoteClient.Close()

	for i, raw := range validRemoteURLs {
		wantURL.Store(raw)
		id := string(rune('a' + i))
		if got, err := remoteClient.M3U8(context.Background(), "m-"+id); err != nil || got != raw {
			t.Fatalf("remote M3U8(%q) = (%q, %v)", raw, got, err)
		}
		if got, err := remoteClient.WebPlayback(context.Background(), "w-"+id); err != nil || got.HLSPlaylistURL != raw {
			t.Fatalf("remote WebPlayback(%q) = (%+v, %v)", raw, got, err)
		}
		if got, err := remoteClient.Classic(context.Background(), "c-"+id, ClassicOptions{}); err != nil || got.Assets[0].URL != raw {
			t.Fatalf("remote Classic(%q) = (%+v, %v)", raw, got, err)
		}
	}

	// 2. Loopback httptest.Server wrapper permits another loopback httptest.Server CDN URL
	// while still rejecting non-loopback SSRF (metadata, private LAN, file://, credentials, mapped IPs).
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer cdnSrv.Close()

	var localTarget atomic.Value
	wrapperSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u := localTarget.Load().(string)
		switch r.URL.Path {
		case "/m3u8":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "SUCCESS", "data": map[string]any{"m3u8": u}})
		case "/webplayback":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "SUCCESS", "data": map[string]any{"m3u8": u}})
		case "/classic":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "SUCCESS",
				"data": map[string]any{
					"adamId": "100",
					"assets": []map[string]any{{
						"url":  u,
						"keys": map[string]any{"audio": map[string]any{"trackId": 1, "key": goodHexKey, "iv": goodHexIV}},
					}},
				},
			})
		}
	}))
	defer wrapperSrv.Close()

	localClient, err := NewClient(Config{Address: wrapperSrv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer localClient.Close()

	for i, allowed := range []string{
		cdnSrv.URL + "/master.m3u8",
		"http://localhost:8080/master.m3u8",
		"http://[::1]:8080/master.m3u8",
	} {
		localTarget.Store(allowed)
		id := string(rune('1' + i))
		if got, err := localClient.M3U8(context.Background(), "loc-m-"+id); err != nil || got != allowed {
			t.Fatalf("loopback M3U8(%q) = (%q, %v)", allowed, got, err)
		}
		if got, err := localClient.WebPlayback(context.Background(), "loc-w-"+id); err != nil || got.HLSPlaylistURL != allowed {
			t.Fatalf("loopback WebPlayback(%q) = (%+v, %v)", allowed, got, err)
		}
		if got, err := localClient.Classic(context.Background(), "loc-c-"+id, ClassicOptions{}); err != nil || got.Assets[0].URL != allowed {
			t.Fatalf("loopback Classic(%q) = (%+v, %v)", allowed, got, err)
		}
	}

	for i, denied := range []string{
		"file:///etc/passwd",
		"http://user:pass@127.0.0.1:8080/master.m3u8",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.1/master.m3u8",
		"http://192.168.1.1/master.m3u8",
		"http://127.0.0.2/master.m3u8",
		"http://[::ffff:127.0.0.1]/master.m3u8",
		"http://0.0.0.0/master.m3u8",
		"http://metadata.google.internal/computeMetadata/v1/",
	} {
		localTarget.Store(denied)
		id := string(rune('a' + i))
		if _, err := localClient.M3U8(context.Background(), "deny-m-"+id); !errors.Is(err, ErrWrapperResponse) || !errors.Is(err, ErrUnsafeRemoteURL) {
			t.Errorf("loopback M3U8(%q) err = %v, want ErrWrapperResponse + ErrUnsafeRemoteURL", denied, err)
		}
		if _, err := localClient.WebPlayback(context.Background(), "deny-w-"+id); !errors.Is(err, ErrWrapperResponse) || !errors.Is(err, ErrUnsafeRemoteURL) {
			t.Errorf("loopback WebPlayback(%q) err = %v, want ErrWrapperResponse + ErrUnsafeRemoteURL", denied, err)
		}
		if _, err := localClient.Classic(context.Background(), "deny-c-"+id, ClassicOptions{}); !errors.Is(err, ErrWrapperResponse) || !errors.Is(err, ErrUnsafeRemoteURL) {
			t.Errorf("loopback Classic(%q) err = %v, want ErrWrapperResponse + ErrUnsafeRemoteURL", denied, err)
		}
	}
}

func TestCheckRedirectRejectsEmbeddedUserinfo(t *testing.T) {
	t.Parallel()

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		target := strings.Replace(srv.URL, "http://", "http://evil:pass@", 1) + "/status"
		http.Redirect(w, r, target, http.StatusFound)
	}))
	defer srv.Close()

	c, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	if _, err := c.Status(context.Background()); !errors.Is(err, ErrWrapperResponse) {
		t.Fatalf("redirect with embedded userinfo err = %v, want ErrWrapperResponse", err)
	}
}

func FuzzValidateReturnedURL(f *testing.F) {
	seeds := []string{
		"",
		"https://aod.itunes.apple.com/master.m3u8",
		"http://mvod.itunes.apple.com/v.m4v?a=1",
		"http://127.0.0.1:8080/master.m3u8",
		"http://[::1]:8080/master.m3u8",
		"http://localhost:8080/master.m3u8",
		"http://169.254.169.254/latest/meta-data/",
		"http://[::ffff:127.0.0.1]/a",
		"http://[fe80::1%25eth0]/a",
		"http://0177.0.0.1/a",
		"http://2130706433/a",
		"http://0x7f000001/a",
		"http://127.1/a",
		"file:///etc/passwd",
		"https://user:pass@cdn.example/a",
		`https://cdn.example\@127.0.0.1/a`,
		"http://metadata.google.internal/computeMetadata/v1/",
		"https://17.253.144.10/master.m3u8",
		"https://[2620:149:a44::10]/master.m3u8",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, raw string) {
		// Must never panic under either mode.
		errStrict := validateReturnedURL(raw, false)
		errLoopback := validateReturnedURL(raw, true)

		// Strict mode must be a subset of loopback-allowed mode.
		if errStrict == nil && errLoopback != nil {
			t.Fatalf("strict accepted %q but loopback mode rejected: %v", raw, errLoopback)
		}
		if errStrict != nil {
			return
		}
		// Any URL accepted in strict mode must satisfy core SSRF invariants.
		trimmed := strings.TrimSpace(raw)
		u, err := url.Parse(trimmed)
		if err != nil {
			t.Fatalf("accepted unparseable URL %q: %v", raw, err)
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "http" && scheme != "https" {
			t.Fatalf("accepted non-http(s) scheme %q in %q", u.Scheme, raw)
		}
		if u.User != nil {
			t.Fatalf("accepted embedded credentials in %q", raw)
		}
		host := strings.ToLower(strings.TrimRight(u.Hostname(), "."))
		if host == "" || host == "localhost" || strings.HasSuffix(host, ".localhost") {
			t.Fatalf("accepted loopback/empty host %q in %q", host, raw)
		}
		if addr, perr := netip.ParseAddr(host); perr == nil {
			uaddr := addr.Unmap()
			if uaddr.IsLoopback() || uaddr.IsPrivate() || uaddr.IsLinkLocalUnicast() || uaddr.IsUnspecified() || uaddr.IsMulticast() {
				t.Fatalf("accepted non-public IP %s in %q", uaddr, raw)
			}
		}
	})
}
