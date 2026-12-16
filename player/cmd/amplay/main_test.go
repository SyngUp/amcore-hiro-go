package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/amhelper"
	"github.com/SyngUp/amcore-hiro-go/ampapi"
	"github.com/SyngUp/amcore-hiro-go/ampapi/library"
	"github.com/SyngUp/amcore-hiro-go/amsdk"
	"github.com/SyngUp/amcore-hiro-go/playback"
	"github.com/SyngUp/amcore-hiro-go/player"
	"github.com/SyngUp/amcore-hiro-go/player/audio"
)

func TestPlayFlags(t *testing.T) {
	o, err := parsePlay([]string{"--state", "dir", "i.x", "--account", "jp", "--duration", "500ms", "--volume", "0", "--device", "sink"})
	if err != nil || o.config.Account != "jp" || o.config.StateDir != "dir" || o.duration != time.Second/2 || o.volume != 0 || o.device != "sink" {
		t.Fatalf("options = %+v, %v", o, err)
	}
	songs, err := o.songs(t.Context(), nil)
	if err != nil || len(songs) != 1 || songs[0].LibraryID != "i.x" {
		t.Fatalf("song = %+v, %v", songs, err)
	}
	for _, id := range []string{"p.abc", "pl.u-abc"} {
		o, err := parsePlay([]string{"--playlist", id, "--account", "jp"})
		if err != nil || o.playlist != id || o.config.Account != "jp" {
			t.Fatalf("playlist = %+v, %v", o, err)
		}
	}
	for _, spec := range []string{
		"", "42 43", "--playlist p.x 42", "42 --playlist pl.x", "--playlist pl.x/y",
		"--playlist=", "i.", "42 --duration -1s", "42 --duration 0", "42 --duration private",
		"42 --volume NaN", "42 --volume 1.2", "42 --private",
	} {
		if _, err := parsePlay(strings.Fields(spec)); !errors.Is(err, errUsage) {
			t.Errorf("expected usage error for %q: %v", spec, err)
		}
	}
}

func TestCLIWithoutAccountOrDevice(t *testing.T) {
	if err := run(t.Context(), []string{"play", "42", "--help"}, io.Discard); !errors.Is(err, flag.ErrHelp) {
		t.Errorf("help: %v", err)
	}
	err := run(t.Context(), []string{"play", "42", "--state", t.TempDir(), "--account", "private"}, io.Discard)
	if err == nil || strings.Contains(diagnostic(err), "private") {
		t.Errorf("missing login: %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := run(ctx, []string{"devices"}, io.Discard); !errors.Is(err, context.Canceled) {
		t.Errorf("canceled device enumeration: %v", err)
	}
	if got := diagnostic(&ampapi.RequestError{StatusCode: 403, Path: "/private", Body: "private"}); !strings.Contains(got, "403") || strings.Contains(got, "private") {
		t.Errorf("diagnostic: %q", got)
	}
}

func TestFullPlaylists(t *testing.T) {
	rt := amhelper.NewInProcessRoundTripper(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset := r.URL.Query().Get("offset")
		switch r.URL.Path {
		case "/v1/me/library/playlists/p.mix/tracks":
			switch offset {
			case "":
				io.WriteString(w, `{"next":"/v1/me/library/playlists/p.mix/tracks?offset=2","data":[
					{"type":"library-songs","id":"i.x","attributes":{"playParams":{"catalogId":"1"}}},
					{"type":"library-music-videos","id":"i.video"}]}`)
			case "2":
				io.WriteString(w, `{"data":[{"type":"songs","id":"2"},{"type":"music-videos","id":"3"},
					{"type":"library-songs","id":"i.x","relationships":{"catalog":{"data":[{"type":"songs","id":"1"}]}}},
					{"type":"library-songs","id":"i.up","attributes":{"playParams":{"kind":"song","id":"i.up"}}}]}`)
			default:
				t.Error("unexpected playlist offset")
			}
		case "/v1/me/library/playlists/p.video/tracks":
			io.WriteString(w, `{"data":[{"type":"library-music-videos","id":"i.video"}]}`)
		case "/v1/me/library/playlists/p.bad/tracks":
			io.WriteString(w, `{"data":[{"type":"songs","id":"1"}],"meta":{"total":2}}`)
		case "/v1/catalog/jp/playlists/pl.mix":
			io.WriteString(w, `{"data":[{"id":"pl.mix","type":"playlists","relationships":{"tracks":{
				"next":"/v1/catalog/jp/playlists/pl.mix/tracks?offset=2",
				"data":[{"type":"songs","id":"1"},{"type":"music-videos","id":"3"}]}}}]}`)
		case "/v1/catalog/jp/playlists/pl.mix/tracks":
			io.WriteString(w, `{"data":[{"type":"songs","id":"2"},{"type":"songs","id":"1"}]}`)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	api := ampapi.NewClient(ampapi.Config{
		HTTPClient: &http.Client{Transport: rt}, RequestBurst: 100,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "developer", time.Now().Add(time.Hour), nil
		},
	})
	data := amsdk.NewData(amsdk.DataConfig{API: api, Scope: playback.Scope{Storefront: "jp"}, MediaUserToken: amsdk.FixedToken("test")})
	for _, id := range []string{"p.mix", "pl.mix"} {
		songs, err := (options{playlist: id}).songs(t.Context(), data)
		if err != nil || len(songs) < 3 || songs[0].CatalogID != "1" || songs[1].CatalogID != "2" || songs[2].CatalogID != "1" {
			t.Fatalf("%s: %+v, %v", id, songs, err)
		}
		if id == "p.mix" && (len(songs) != 4 || songs[0].LibraryID != "i.x" || songs[2].LibraryID != "i.x" || !songs[3].Uploaded || songs[3].LibraryID != "i.up") {
			t.Fatalf("library identities: %+v", songs)
		}
		if id == "pl.mix" && len(songs) != 3 {
			t.Fatalf("catalog tracks: %+v", songs)
		}
	}
	for id, want := range map[string]error{"p.video": errNoSongs, "p.bad": library.ErrUnstablePage} {
		if songs, err := (options{playlist: id}).songs(t.Context(), data); !errors.Is(err, want) || len(songs) != 0 {
			t.Errorf("%s: partial queue %+v, %v", id, songs, err)
		}
	}
}

type scriptedPlayer struct {
	states  []player.PlayerState
	changes chan struct{}
}

func (p *scriptedPlayer) State() player.PlayerState {
	st := p.states[0]
	if len(p.states) > 1 {
		p.states = p.states[1:]
	}
	return st
}

func (p *scriptedPlayer) Changes() <-chan struct{} { return p.changes }

func TestWaitCountsPlayedTimeAcrossDuplicateSongs(t *testing.T) {
	playing := player.PlayerState{Length: 2, Snapshot: player.Snapshot{Position: time.Second, TrackID: "42"}}
	repeat := playing
	repeat.Index++
	p := &scriptedPlayer{[]player.PlayerState{playing, playing, {Index: 1, Loading: true}, repeat}, make(chan struct{}, 3)}
	for range 3 {
		p.changes <- struct{}{}
	}
	var buf bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := wait(ctx, p, func() error { return nil }, 2*time.Second, &buf, nil); err != nil || buf.String() != "Playing 1/2: \"42\"\nPlaying 2/2: \"42\"\n" {
		t.Fatalf("playback: %v, %q", err, buf.String())
	}
}

func TestWaitTerminates(t *testing.T) {
	closed := make(chan struct{})
	close(closed)
	for _, tc := range []struct {
		state        player.PlayerState
		changes      chan struct{}
		output, want error
	}{
		{player.PlayerState{Snapshot: player.Snapshot{Ended: true}}, nil, nil, nil},
		{player.PlayerState{Closed: true, Err: amsdk.ErrStaleAccount}, closed, nil, amsdk.ErrStaleAccount},
		{player.PlayerState{}, closed, nil, amsdk.ErrClosed},
		{player.PlayerState{Err: io.ErrUnexpectedEOF}, nil, nil, io.ErrUnexpectedEOF},
		{player.PlayerState{Snapshot: player.Snapshot{Position: time.Second}}, nil, errors.New("private"), audio.ErrDevice},
	} {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		p := &scriptedPlayer{[]player.PlayerState{tc.state}, tc.changes}
		err := wait(ctx, p, func() error { return tc.output }, time.Second, io.Discard, nil)
		cancel()
		if !errors.Is(err, tc.want) {
			t.Errorf("wait = %v, want %v", err, tc.want)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	p := &scriptedPlayer{states: []player.PlayerState{{}}}
	if err := wait(ctx, p, func() error { cancel(); return nil }, 0, io.Discard, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancel during playback: %v", err)
	}
}
