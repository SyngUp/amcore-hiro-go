package wrapper

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
)

func TestDefaultUserAgentAndSanitization(t *testing.T) {
	t.Parallel()

	bi := &debug.BuildInfo{
		Deps: []*debug.Module{
			{Path: wrapperModulePath, Version: "v1.40.0"},
		},
	}
	if got := formatDefaultUserAgent(bi, "darwin", "arm64", "go1.27.5"); got != "amcore-hiro-go/1.40.0 (darwin/arm64; go1.27.5)" {
		t.Fatalf("formatDefaultUserAgent(dep) = %q", got)
	}

	replaced := &debug.BuildInfo{
		Deps: []*debug.Module{
			{
				Path:    wrapperModulePath,
				Version: "v1.39.0",
				Replace: &debug.Module{Path: "../amcore-hiro-go", Version: "(devel)"},
			},
		},
	}
	if got := formatDefaultUserAgent(replaced, "linux", "amd64", "go1.27.5"); got != "amcore-hiro-go/1.39.0 (linux/amd64; go1.27.5)" {
		t.Fatalf("formatDefaultUserAgent(replaced devel) = %q", got)
	}

	if got := formatDefaultUserAgent(nil, "windows", "amd64", "go1.27.5"); got != "amcore-hiro-go/dev (windows/amd64; go1.27.5)" {
		t.Fatalf("formatDefaultUserAgent(nil) = %q", got)
	}

	def := DefaultUserAgent()
	if !strings.HasPrefix(def, "amcore-hiro-go/") || !strings.Contains(def, runtime.GOOS+"/"+runtime.GOARCH) || !strings.Contains(def, runtime.Version()) {
		t.Fatalf("DefaultUserAgent() = %q, missing expected metadata", def)
	}
	if strings.Contains(def, "Go-http-client") {
		t.Fatalf("DefaultUserAgent() = %q, must not fall back to Go-http-client", def)
	}

	cases := []struct {
		in   string
		want string
	}{
		{"  AMDL/2.8.0   (darwin/arm64;  desktop)  ", "AMDL/2.8.0 (darwin/arm64; desktop)"},
		{"AMDL/2.8.0\r\nX-Injected: bad", "AMDL/2.8.0"},
		{"AMDL/2.8.0\nEvil: 1", "AMDL/2.8.0"},
		{"AMDL/2.8.0\x00\x7f (linux/amd64)", "AMDL/2.8.0 (linux/amd64)"},
		{"   \t  ", ""},
	}
	for _, tc := range cases {
		if got := sanitizeUserAgent(tc.in); got != tc.want {
			t.Errorf("sanitizeUserAgent(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestClientUserAgentPropagation(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		seenByEP = map[string]string{}
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenByEP[r.URL.Path] = r.Header.Get("User-Agent")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/status":
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"ready":true,"regions":["jp"],"capabilities":{"key":true,"license":true,"licenseDrmTypes":["wv"]}}}`))
		case "/m3u8":
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"m3u8":"https://cdn.example/master.m3u8"}}`))
		case "/license":
			_, _ = w.Write([]byte(`{"code":0,"msg":"SUCCESS","data":{"license":"AQID"}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Default UA when unset.
	defClient, err := NewClient(Config{Address: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	defer defClient.Close()
	if defClient.UserAgent() != DefaultUserAgent() {
		t.Fatalf("default UserAgent() = %q, want %q", defClient.UserAgent(), DefaultUserAgent())
	}
	if _, err := defClient.Status(context.Background()); err != nil {
		t.Fatalf("default Status: %v", err)
	}
	mu.Lock()
	gotDefault := seenByEP["/status"]
	mu.Unlock()
	if gotDefault != DefaultUserAgent() {
		t.Fatalf("server saw default UA %q, want %q", gotDefault, DefaultUserAgent())
	}

	// 2. Explicit Config.UserAgent on both GET and POST endpoints.
	const customUA = "AMDL/2.8.0 (darwin/arm64; macOS 15.3.1; desktop; go1.27.5; commit 6ae79e3) amcore-hiro-go/1.40.0"
	c, err := NewClient(Config{
		Address:   srv.URL,
		UserAgent: "  " + customUA + "\r\nInjected: bad",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.UserAgent() != customUA {
		t.Fatalf("custom UserAgent() = %q, want %q", c.UserAgent(), customUA)
	}
	if _, err := c.Status(context.Background()); err != nil {
		t.Fatalf("custom Status: %v", err)
	}
	if _, err := c.M3U8(context.Background(), "123"); err != nil {
		t.Fatalf("custom M3U8: %v", err)
	}
	if _, err := c.AcquireLicense(context.Background(), "123", "wv", "skd://uri", []byte{1, 2, 3}); err != nil {
		t.Fatalf("custom AcquireLicense: %v", err)
	}
	mu.Lock()
	for _, ep := range []string{"/status", "/m3u8", "/license"} {
		if seenByEP[ep] != customUA {
			t.Errorf("%s UA = %q, want %q", ep, seenByEP[ep], customUA)
		}
	}
	mu.Unlock()

	// 3. WithUserAgent option overrides Config.UserAgent.
	const optUA = "AMDL/2.8.1 (linux/amd64; server; go1.27.5)"
	optClient, err := NewClient(Config{Address: srv.URL, UserAgent: customUA}, WithUserAgent(optUA))
	if err != nil {
		t.Fatal(err)
	}
	defer optClient.Close()
	if optClient.UserAgent() != optUA {
		t.Fatalf("option UserAgent() = %q, want %q", optClient.UserAgent(), optUA)
	}
	if _, err := optClient.Status(context.Background()); err != nil {
		t.Fatalf("option Status: %v", err)
	}
	mu.Lock()
	gotOpt := seenByEP["/status"]
	mu.Unlock()
	if gotOpt != optUA {
		t.Fatalf("option /status UA = %q, want %q", gotOpt, optUA)
	}
}

func TestRedeemConnectTicketUserAgent(t *testing.T) {
	t.Parallel()

	var (
		mu     sync.Mutex
		seenUA string
		srvURL string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seenUA = r.Header.Get("User-Agent")
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "",
			"data": map[string]any{
				"address": srvURL,
				"token":   "hm_tok_ua",
			},
		})
	}))
	defer srv.Close()
	srvURL = srv.URL

	if _, err := RedeemConnectTicket(context.Background(), srv.URL, "ctk_def", nil); err != nil {
		t.Fatalf("RedeemConnectTicket: %v", err)
	}
	mu.Lock()
	gotDef := seenUA
	mu.Unlock()
	if gotDef != DefaultUserAgent() {
		t.Fatalf("default redeem UA = %q, want %q", gotDef, DefaultUserAgent())
	}

	const customUA = "AMDL/2.8.0 (windows/amd64; Windows 10.0.26100; desktop; go1.27.5)"
	if _, err := RedeemConnectTicketWithOptions(context.Background(), srv.URL, "ctk_custom", ConnectRedeemOptions{
		UserAgent: customUA + "\r\nBad: header",
	}); err != nil {
		t.Fatalf("RedeemConnectTicketWithOptions: %v", err)
	}
	mu.Lock()
	gotCustom := seenUA
	mu.Unlock()
	if gotCustom != customUA {
		t.Fatalf("custom redeem UA = %q, want %q", gotCustom, customUA)
	}
}
