package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/playback"
)

func TestSDKFlags(t *testing.T) {
	c, err := parseSDK("download", []string{"--account", "jp", "i.abc", "--state", "dir", "--quality", "hires", "--overwrite"})
	if err != nil || c.config.Account != "jp" || c.config.StateDir != "dir" || c.file.Path != "i.abc.m4a" || !c.file.Overwrite || c.quality != "hires" {
		t.Fatalf("parsed %+v: %v", c, err)
	}
	c, err = parseSDK("search", []string{"two words", "--storefront", "JP"})
	if err != nil || c.storefront != "jp" || c.arg != "two words" {
		t.Fatalf("guest search: %+v, %v", c, err)
	}
	if _, err := parseSDK("library", []string{"songs", "--help"}); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("help: %v", err)
	}
	for _, spec := range []string{
		"search", "search x --account private --storefront jp", "search x --storefront private", "search x --storefront=",
		"download 42 --quality alac", "download i.x/../../private", "download 42 extra",
		"library albums", "library songs --limit 101", "library songs --offset -1",
		"library songs --limit private", "replay extra", "replay --private",
	} {
		args := strings.Fields(spec)
		if _, err := parseSDK(args[0], args[1:]); err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("%s: %v", spec, err)
		}
	}
}

type testHost struct{ rt http.RoundTripper }

func (h testHost) Base() string                                      { return "http://" + amhelper.InProcessHost + "/private" }
func (h testHost) WrapTransport(http.RoundTripper) http.RoundTripper { return h.rt }
func (h testHost) Close() error                                      { return nil }

func TestSDKCommands(t *testing.T) {
	rt := amhelper.NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/catalog/jp/search":
			io.WriteString(w, `{"results":{"songs":{"data":[{"id":"42","type":"songs","attributes":{"name":"Song","artwork":{"url":"private"}}}]}}}`)
		case "/v1/me/library/songs":
			q := r.URL.Query()
			if q.Get("limit") != "5" || q.Get("offset") != "10" {
				t.Error("missing pagination")
			}
			io.WriteString(w, `{"data":[{"id":"i.x","type":"library-songs","attributes":{"name":"Saved"}}]}`)
		case "/v1/me/music-summaries":
			io.WriteString(w, `{"data":[{"id":"private","type":"music-summaries","attributes":{"year":2025,"period":"year"},
				"views":{"top-songs":{"next":"private","data":[{"relationships":{"song":{"data":[{"attributes":{"name":"Top"}}]}}}]}}}]}`)
		case "/private/prepare/42":
			io.WriteString(w, `{"bitRate":256000}`)
		case "/private/song/42.m4a":
			io.WriteString(w, "audio")
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	api := ampapi.NewClient(ampapi.Config{
		HTTPClient: &http.Client{Transport: rt},
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "private", time.Now().Add(time.Hour), nil
		},
	})
	s, err := amsdk.NewSession(amsdk.SessionConfig{
		Playback: playback.Config{API: api, MediaUserToken: amsdk.FixedToken("private"), Scope: playback.Scope{Storefront: "jp"}},
		Start:    func(amhelper.Config) (amsdk.Host, error) { return testHost{rt}, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, tc := range []struct {
		cmd, want string
	}{
		{"search test", `"catalogId":"42"`},
		{"library songs --limit 5 --offset 10", `"libraryId":"i.x"`},
		{"replay", `"topSongs":["Top"]`},
		{"download 42", `"Bytes":5`},
		{"download 42 --quality efficient", `"ActualQuality":"efficient"`},
	} {
		t.Run(tc.cmd, func(t *testing.T) {
			args := strings.Fields(tc.cmd)
			if args[0] == "download" {
				args = append(args, "--out", filepath.Join(t.TempDir(), "song.m4a"))
			}
			c, err := parseSDK(args[0], args[1:])
			if err != nil {
				t.Fatal(err)
			}
			var buf bytes.Buffer
			if err := c.execute(t.Context(), s, json.NewEncoder(&buf)); err != nil {
				t.Fatal(err)
			}
			if got := buf.String(); !strings.Contains(got, tc.want) || strings.Contains(got, "private") {
				t.Errorf("output: %s", got)
			}
			if c.name == "download" {
				if err := c.execute(t.Context(), s, json.NewEncoder(&buf)); !errors.Is(err, os.ErrExist) {
					t.Errorf("expected overwrite protection, got %v", err)
				}
			}
		})
	}
}

func TestSDKSafeErrors(t *testing.T) {
	err := cmdSDK(t.Context(), "replay", []string{"--state", t.TempDir(), "--account", "private"}, io.Discard)
	if err == nil || strings.Contains(err.Error(), "private") {
		t.Fatalf("missing login: %v", err)
	}
	err = sdkError(&ampapi.RequestError{StatusCode: 403, Path: "/private", Body: "private"})
	if !strings.Contains(err.Error(), "403") || strings.Contains(err.Error(), "private") {
		t.Errorf("HTTP diagnostic: %v", err)
	}
}
