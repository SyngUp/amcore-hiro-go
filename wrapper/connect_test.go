package wrapper

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestValidateConnectServer(t *testing.T) {
	t.Parallel()
	valid := []struct {
		in   string
		want string
	}{
		{"https://hm.amdl.dev", "https://hm.amdl.dev"},
		{"https://hm.amdl.dev/", "https://hm.amdl.dev"},
		{"HTTPS://HM.AMDL.DEV/wrapper/", "https://HM.AMDL.DEV/wrapper"},
		{"http://127.0.0.1:8080/", "http://127.0.0.1:8080"},
		{"http://localhost:3000", "http://localhost:3000"},
		{"http://[::1]:8080", "http://[::1]:8080"},
	}
	for _, tc := range valid {
		u, err := ValidateConnectServer(tc.in)
		if err != nil {
			t.Errorf("ValidateConnectServer(%q) unexpected error: %v", tc.in, err)
			continue
		}
		if u.String() != tc.want {
			t.Errorf("ValidateConnectServer(%q) = %q, want %q", tc.in, u.String(), tc.want)
		}
	}

	invalid := []string{
		"",
		"   ",
		"http://hm.amdl.dev",
		"http://192.168.1.10:8080",
		"ftp://hm.amdl.dev",
		"https://user:pass@hm.amdl.dev",
		"https://token@hm.amdl.dev",
		"https://hm.amdl.dev?foo=bar",
		"https://hm.amdl.dev?",
		"https://hm.amdl.dev#frag",
		"https://",
		"hm.amdl.dev",
	}
	for _, raw := range invalid {
		if u, err := ValidateConnectServer(raw); err == nil {
			t.Errorf("ValidateConnectServer(%q) succeeded with %q, want error", raw, u)
		}
	}
}

func TestRedeemConnectTicketSuccessAndSecurityContract(t *testing.T) {
	t.Parallel()
	var (
		gotMethod string
		gotPath   string
		gotAuth   string
		gotCookie string
		gotBody   struct {
			Ticket string `json:"ticket"`
		}
	)
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotCookie = r.Header.Get("Cookie")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 0,
			"msg":  "",
			"data": map[string]any{
				"address": srvURL + "/",
				"token":   "hm_secret_token_123",
				"name":    "Hiro Manager Relay",
				"tier":    "user",
				"limits": map[string]any{
					"maxConcurrency":        8,
					"maxRequestsPerSecond":  10,
					"maxRequestsPerMinute":  120,
					"edgeRequestsPerSecond": 20,
					"tier":                  "user",
				},
			},
		})
	}))
	defer srv.Close()
	srvURL = srv.URL

	res, err := RedeemConnectTicket(context.Background(), srv.URL, "ctk_test_ticket", nil)
	if err != nil {
		t.Fatalf("RedeemConnectTicket: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/connect/redeem" {
		t.Fatalf("request = %s %s, want POST /connect/redeem", gotMethod, gotPath)
	}
	if gotAuth != "" || gotCookie != "" {
		t.Fatalf("leaked headers: Authorization=%q Cookie=%q", gotAuth, gotCookie)
	}
	if gotBody.Ticket != "ctk_test_ticket" {
		t.Fatalf("ticket = %q, want ctk_test_ticket", gotBody.Ticket)
	}
	if res.Address != srv.URL || res.Token != "hm_secret_token_123" || res.Name != "Hiro Manager Relay" || res.Tier != "user" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Limits == nil || res.Limits.MaxConcurrency != 8 || res.Limits.MaxRequestsPerSecond != 10 {
		t.Fatalf("unexpected limits: %+v", res.Limits)
	}
}

func TestRedeemConnectTicketRejectsCrossOriginAndRedirectsAndErrors(t *testing.T) {
	t.Parallel()

	t.Run("cross-origin data.address rejected", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"address":"https://evil.example.com","token":"hm_tok"}}`))
		}))
		defer srv.Close()
		_, err := RedeemConnectTicket(context.Background(), srv.URL, "ctk_1", nil)
		if !errors.Is(err, ErrWrapperResponse) {
			t.Fatalf("err = %v, want ErrWrapperResponse", err)
		}
	})

	t.Run("redirect rejected without following", func(t *testing.T) {
		t.Parallel()
		targetHit := false
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHit = true
			w.WriteHeader(http.StatusOK)
		}))
		defer target.Close()

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL+"/connect/redeem", http.StatusFound)
		}))
		defer srv.Close()

		_, err := RedeemConnectTicket(context.Background(), srv.URL, "ctk_2", nil)
		if !errors.Is(err, ErrWrapperResponse) {
			t.Fatalf("err = %v, want ErrWrapperResponse", err)
		}
		if targetHit {
			t.Fatal("redirect target was contacted")
		}
	})

	t.Run("error statuses mapped to ReplyError", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{http.StatusBadRequest, http.StatusForbidden, http.StatusGone, http.StatusTooManyRequests} {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": status,
					"msg":  http.StatusText(status),
				})
			}))
			_, err := RedeemConnectTicket(context.Background(), srv.URL, "ctk_err", nil)
			srv.Close()
			var re *ReplyError
			if !errors.As(err, &re) || re.HTTPStatus != status {
				t.Errorf("status %d: err = %v, want *ReplyError with HTTPStatus=%d", status, err, status)
			}
		}
	})

	t.Run("empty token rejected", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"msg":"","data":{"token":"  "}}`))
		}))
		defer srv.Close()
		_, err := RedeemConnectTicket(context.Background(), srv.URL, "ctk_empty", nil)
		if !errors.Is(err, ErrWrapperResponse) {
			t.Fatalf("err = %v, want ErrWrapperResponse", err)
		}
	})
}
