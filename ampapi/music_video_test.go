package ampapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func testStaticToken(context.Context, bool) (string, time.Time, error) {
	return "tok", time.Now().Add(time.Hour), nil
}

func TestMusicVideoAndBatch(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/catalog/jp/music-videos/1558533900":
			if r.URL.Query().Get("include") != "albums,artists" {
				t.Errorf("MusicVideo include = %q, want albums,artists", r.URL.Query().Get("include"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":   "1558533900",
					"type": "music-videos",
					"attributes": map[string]any{
						"name":             "Never Gonna Give You Up",
						"artistName":       "Rick Astley",
						"durationInMillis": 213000,
						"genreNames":       []string{"Pop"},
						"releaseDate":      "1987-07-27",
						"url":              "https://music.apple.com/jp/music-video/never-gonna-give-you-up/1558533900",
						"artwork":          map[string]any{"url": "https://art.test/{w}x{h}.jpg", "bgColor": "112233"},
					},
					"relationships": map[string]any{
						"artists": map[string]any{"data": []map[string]any{{
							"id":         "669771",
							"attributes": map[string]any{"name": "Rick Astley", "url": "https://music.apple.com/jp/artist/rick-astley/669771"},
						}}},
						"albums": map[string]any{"data": []map[string]any{{
							"id":         "1452434832",
							"attributes": map[string]any{"name": "Whenever You Need Somebody", "artistName": "Rick Astley"},
						}}},
					},
				}},
			})
		case "/v1/catalog/jp/music-videos":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "2", "type": "music-videos", "attributes": map[string]any{"name": "Second"}},
					{"id": "1", "type": "music-videos", "attributes": map[string]any{"name": "First"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewClient(Config{
		HTTPClient:             srv.Client(),
		APIBase:                srv.URL,
		AllowInsecureHTTP:      true,
		DeveloperTokenProvider: testStaticToken,
	})

	mv, err := c.MusicVideo(context.Background(), "jp", "1558533900")
	if err != nil {
		t.Fatalf("MusicVideo: %v", err)
	}
	if !mv.IsMusicVideo() || mv.MediaKind() != TypeVideo {
		t.Fatalf("Kind = %q, want %q", mv.Kind, TypeVideo)
	}
	if mv.AlbumName != "Whenever You Need Somebody" || mv.AlbumID != "1452434832" || mv.ArtistID != "669771" {
		t.Fatalf("mv = %+v", mv)
	}

	batch, err := c.MusicVideosBatch(context.Background(), "jp", []string{"1", "2"})
	if err != nil {
		t.Fatalf("MusicVideosBatch: %v", err)
	}
	if len(batch) != 2 || batch[0].ID != "1" || !batch[0].IsMusicVideo() || batch[1].ID != "2" || !batch[1].IsMusicVideo() {
		t.Fatalf("batch = %+v", batch)
	}
}

func TestCollectionIncludeMusicVideos(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/catalog/us/albums/alb-1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":   "alb-1",
					"type": "albums",
					"attributes": map[string]any{
						"name":       "Mixed Album",
						"artistName": "Artist",
						"trackCount": 2,
					},
					"relationships": map[string]any{
						"tracks": map[string]any{"data": []map[string]any{
							{"id": "s1", "type": "songs", "attributes": map[string]any{"name": "Track 1", "trackNumber": 1, "discNumber": 1}},
							{"id": "mv1", "type": "music-videos", "attributes": map[string]any{"name": "Video 1", "trackNumber": 2, "discNumber": 1}},
						}},
					},
				}},
			})
		case "/v1/catalog/us/playlists/pl.1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":         "pl.1",
					"type":       "playlists",
					"attributes": map[string]any{"name": "Mixed Playlist"},
					"relationships": map[string]any{
						"tracks": map[string]any{"data": []map[string]any{
							{"id": "s1", "type": "songs", "attributes": map[string]any{"name": "Song 1"}},
							{"id": "mv1", "type": "music-videos", "attributes": map[string]any{"name": "MV 1"}},
						}},
					},
				}},
			})
		case "/v1/me/stations/next-tracks/ra.1":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{
					{"id": "s1", "type": "songs", "attributes": map[string]any{"name": "Song 1"}},
					{"id": "mv1", "type": "music-videos", "attributes": map[string]any{"name": "MV 1"}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	baseCfg := Config{
		HTTPClient:             srv.Client(),
		APIBase:                srv.URL,
		AllowInsecureHTTP:      true,
		DeveloperTokenProvider: testStaticToken,
	}

	// Default client preserves audio-only behavior for downstream compatibility.
	defaultClient := NewClient(baseCfg)
	albDef, err := defaultClient.Album(context.Background(), "us", "alb-1")
	if err != nil {
		t.Fatalf("default Album: %v", err)
	}
	if len(albDef.Tracks) != 1 || albDef.Tracks[0].ID != "s1" || albDef.Tracks[0].IsMusicVideo() {
		t.Fatalf("default Album tracks = %+v, want only song s1", albDef.Tracks)
	}

	// Opt-in client keeps embedded music videos tagged with Kind == TypeVideo.
	mvCfg := baseCfg
	mvCfg.IncludeMusicVideos = true
	mvClient := NewClient(mvCfg)

	albMV, err := mvClient.Album(context.Background(), "us", "alb-1")
	if err != nil {
		t.Fatalf("IncludeMusicVideos Album: %v", err)
	}
	if len(albMV.Tracks) != 2 || albMV.Tracks[0].IsMusicVideo() || !albMV.Tracks[1].IsMusicVideo() || albMV.Tracks[1].ID != "mv1" {
		t.Fatalf("IncludeMusicVideos Album tracks = %+v", albMV.Tracks)
	}

	plMV, err := mvClient.Playlist(context.Background(), "us", "pl.1", "")
	if err != nil {
		t.Fatalf("IncludeMusicVideos Playlist: %v", err)
	}
	if len(plMV.Tracks) != 2 || plMV.Tracks[0].IsMusicVideo() || !plMV.Tracks[1].IsMusicVideo() || plMV.Tracks[1].ID != "mv1" {
		t.Fatalf("IncludeMusicVideos Playlist tracks = %+v", plMV.Tracks)
	}

	stMV, err := mvClient.StationNextTracks(context.Background(), "ra.1", "mut", 10)
	if err != nil {
		t.Fatalf("IncludeMusicVideos StationNextTracks: %v", err)
	}
	if len(stMV) != 2 || stMV[0].IsMusicVideo() || !stMV[1].IsMusicVideo() || stMV[1].ID != "mv1" {
		t.Fatalf("IncludeMusicVideos StationNextTracks = %+v", stMV)
	}
}

func TestArtistMusicVideosAndDiscography(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/catalog/jp/artists/159260351":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": []map[string]any{{
					"id":         "159260351",
					"type":       "artists",
					"attributes": map[string]any{"name": "Taylor Swift"},
					"views": map[string]any{
						"full-albums": map[string]any{
							"data": []map[string]any{{
								"id":         "alb-1",
								"type":       "albums",
								"attributes": map[string]any{"name": "reputation", "releaseDate": "2017-11-10"},
							}},
						},
					},
				}},
			})
		case "/v1/catalog/jp/artists/159260351/music-videos":
			if r.URL.Query().Get("offset") == "1" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"data": []map[string]any{{
						"id":   "1358176127",
						"type": "music-videos",
						"attributes": map[string]any{
							"name":        "Delicate",
							"artistName":  "Taylor Swift",
							"releaseDate": "2018-03-11",
						},
					}},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"next": "/v1/catalog/jp/artists/159260351/music-videos?offset=1",
				"data": []map[string]any{{
					"id":   "1460866705",
					"type": "music-videos",
					"attributes": map[string]any{
						"name":        "ME!",
						"artistName":  "Taylor Swift",
						"releaseDate": "2019-04-26",
					},
				}},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(Config{
		HTTPClient:             srv.Client(),
		APIBase:                srv.URL,
		AllowInsecureHTTP:      true,
		DeveloperTokenProvider: testStaticToken,
		IncludeMusicVideos:     true,
	})
	disc, err := client.ArtistDiscography(context.Background(), "jp", "159260351")
	if err != nil {
		t.Fatalf("ArtistDiscography: %v", err)
	}
	if len(disc.MusicVideos) != 2 || disc.MusicVideos[0].ID != "1460866705" || disc.MusicVideos[1].ID != "1358176127" {
		t.Fatalf("disc.MusicVideos = %+v, want [1460866705, 1358176127]", disc.MusicVideos)
	}
	if !disc.MusicVideos[0].IsMusicVideo() || disc.MusicVideos[0].ArtistID != "159260351" {
		t.Fatalf("unexpected music video metadata: %+v", disc.MusicVideos[0])
	}
}
