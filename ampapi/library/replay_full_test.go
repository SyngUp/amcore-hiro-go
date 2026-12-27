package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

func TestReplayColorScheme(t *testing.T) {
	t.Parallel()
	cases := []struct {
		periodID string
		want     string
	}{
		{"all-time", "-1"},
		{"year-2015", "0"},
		{"year-2025", "0"},
		{"year-2026", "1"},
		{"month-2026-11", "1"},
		{"month-2024-1", "9"},
		{"year-2014", "9"},
		{"", "-1"},
		{"unknown", "-1"},
	}
	for _, tc := range cases {
		if got := ReplayColorScheme(tc.periodID); got != tc.want {
			t.Errorf("ReplayColorScheme(%q) = %q, want %q", tc.periodID, got, tc.want)
		}
	}
}

func TestReplayIndexAndStorefrontLanguageResolution(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/storefronts/cn":
			io.WriteString(w, `{"data":[{"id":"cn","attributes":{"name":"China","defaultLanguageTag":"zh-Hans-CN","supportedLanguageTags":["zh-Hans-CN","en-GB"]}}]}`)
		case "/v1/me/music-summaries/search":
			q := r.URL.Query()
			if q.Get("period") != "year,all-time" ||
				q.Get("fields[music-summaries]") != "period,year,month,name" ||
				q.Get("with") != "emptyCurrentYear" ||
				q.Get("omit[resource]") != "autos" ||
				q.Get("format[resources]") != "map" ||
				q.Get("timezone") != "+08:00" ||
				q.Get("l") != "en-GB" {
				t.Errorf("unexpected ReplayIndex query: %s", r.URL.RawQuery)
			}
			io.WriteString(w, `{
				"data": [
					{"id":"year-2024","type":"music-summaries"},
					{"id":"all-time","type":"music-summaries"},
					{"id":"year-2026","type":"music-summaries","meta":{"default":true}},
					{"id":"year-2019","type":"music-summaries"}
				],
				"resources": {
					"music-summaries": {
						"all-time":  {"id":"all-time","type":"music-summaries","attributes":{"period":"all-time","name":"All Time"}},
						"year-2026": {"id":"year-2026","type":"music-summaries","attributes":{"period":"year","year":2026,"name":"2026"}},
						"year-2024": {"id":"year-2024","type":"music-summaries","attributes":{"period":"year","year":2024,"name":"2024"}},
						"year-2019": {"id":"year-2019","type":"music-summaries","attributes":{"period":"year","year":2019,"name":"2019"}}
					}
				},
				"meta": {"latestYear": 2026, "isEndOfYear": true}
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	c := newTestLibraryClient(t, srv.URL)
	idx, err := c.ReplayIndex(t.Context(), "mut-token", ReplayOptions{
		Language:   "en-US",
		Storefront: "cn",
		Timezone:   "+08:00",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !idx.HasAllTime || idx.FirstYear != 2019 || idx.DefaultPeriodID != "year-2026" || idx.LatestYear != 2026 || !idx.IsEndOfYear {
		t.Fatalf("unexpected ReplayIndex summary fields: %+v", idx)
	}
	if !slices.Equal(idx.Years, []int{2026, 2024, 2019}) {
		t.Fatalf("Years = %v, want [2026 2024 2019]", idx.Years)
	}
	if len(idx.Items) != 4 || idx.Items[0].ID != "all-time" || idx.Items[1].ID != "year-2026" || !idx.Items[1].Default {
		t.Fatalf("unexpected item ordering: %+v", idx.Items)
	}
}

func TestReplayMonthsOmitsTimezoneAndHandlesInProgressDescription(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v1/me/music-summaries/search" {
			t.Errorf("unexpected path: %s", r.URL.Path)
		}
		if q.Has("timezone") {
			t.Errorf("ReplayMonths must NEVER send timezone, got %q", q.Get("timezone"))
		}
		if q.Get("period") != "month" || q.Get("year") != "2026" || q.Get("with") != "emptyMonths" ||
			q.Get("omit[resource]") != "autos" || q.Get("format[resources]") != "map" {
			t.Errorf("unexpected ReplayMonths query: %s", r.URL.RawQuery)
		}
		io.WriteString(w, `{
			"data": [
				{"id":"month-2026-12","type":"music-summaries"},
				{"id":"month-2026-1","type":"music-summaries"},
				{"id":"month-2026-11","type":"music-summaries"}
			],
			"resources": {
				"music-summaries": {
					"month-2026-1":  {"id":"month-2026-1","type":"music-summaries","attributes":{"period":"month","year":2026,"month":1,"name":"January","listenTimeInMinutes":3200,"uniqueSongCount":180,"uniqueArtistCount":60,"uniqueAlbumCount":20,"uniqueGenreCount":8,"uniquePlaylistCount":4,"uniqueStationCount":1,"topSongCount":30}},
					"month-2026-11": {"id":"month-2026-11","type":"music-summaries","attributes":{"period":"month","year":2026,"month":11,"name":"November","listenTimeInMinutes":4100,"uniqueSongCount":220,"uniqueArtistCount":75,"uniqueAlbumCount":25,"uniqueGenreCount":9,"uniquePlaylistCount":5,"uniqueStationCount":2,"topSongCount":30}},
					"month-2026-12": {"id":"month-2026-12","type":"music-summaries","attributes":{"period":"month","year":2026,"month":12,"name":"December","description":"December Replay is still processing.","listenTimeInMinutes":0}}
				}
			},
			"meta": {"latestYear": 2026, "isEndOfYear": false}
		}`)
	}))
	t.Cleanup(srv.Close)

	c := newTestLibraryClient(t, srv.URL)
	got, err := c.ReplayMonths(t.Context(), "mut-token", 2026, ReplayOptions{Timezone: "+08:00"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Year != 2026 || got.LatestYear != 2026 || got.IsEndOfYear || got.DefaultMonth != 11 {
		t.Fatalf("unexpected ReplayMonthIndex: %+v", got)
	}
	if len(got.Months) != 3 || got.Months[0].Month != 1 || got.Months[1].Month != 11 || got.Months[2].Month != 12 {
		t.Fatalf("months not sorted ascending: %+v", got.Months)
	}
	if got.Months[2].Description != "December Replay is still processing." {
		t.Fatalf("month 12 description = %q", got.Months[2].Description)
	}
}

func TestReplayMonthsAbridged(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Has("format[resources]") || q.Has("timezone") {
			t.Errorf("ReplayMonthsAbridged must omit format[resources] and timezone: %s", r.URL.RawQuery)
		}
		if q.Get("period") != "month" || q.Get("year") != "2026" || q.Get("omit[resource]") != "autos" ||
			q.Get("include") != "top-songs-abridged,top-albums-abridged,top-artists-abridged" ||
			q.Get("fields[songs]") != "name,artwork" || q.Get("fields[artists]") != "name,artwork" || q.Get("fields[albums]") != "name,artwork" {
			t.Errorf("unexpected ReplayMonthsAbridged query: %s", r.URL.RawQuery)
		}
		io.WriteString(w, `{
			"data": [
				{
					"id": "month-2026-2",
					"type": "music-summaries",
					"attributes": {"period":"month","year":2026,"month":2,"name":"February","listenTimeInMinutes":2100,"uniqueArtistCount":42},
					"relationships": {
						"top-songs-abridged":   {"data":[{"id":"s2","type":"songs","attributes":{"name":"Track B","artwork":{"url":"https://img/s2"}}}]},
						"top-artists-abridged": {"data":[{"id":"ar2","type":"artists","attributes":{"name":"Artist B","artwork":{"url":"https://img/ar2"}}}]},
						"top-albums-abridged":  {"data":[{"id":"al2","type":"albums","attributes":{"name":"Album B","artwork":{"url":"https://img/al2"}}}]}
					}
				},
				{
					"id": "month-2026-1",
					"type": "music-summaries",
					"attributes": {"period":"month","year":2026,"month":1,"name":"January","listenTimeInMinutes":1900,"uniqueArtistCount":38},
					"relationships": {
						"top-songs-abridged":   {"data":[{"id":"s1","type":"songs","attributes":{"name":"Track A","artwork":{"url":"https://img/s1"}}}]},
						"top-artists-abridged": {"data":[{"id":"ar1","type":"artists","attributes":{"name":"Artist A"}}]},
						"top-albums-abridged":  {"data":[]}
					}
				}
			]
		}`)
	}))
	t.Cleanup(srv.Close)

	c := newTestLibraryClient(t, srv.URL)
	got, err := c.ReplayMonthsAbridged(t.Context(), "mut-token", 2026, ReplayOptions{Timezone: "+08:00"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Month != 1 || got[1].Month != 2 {
		t.Fatalf("unexpected months order: %+v", got)
	}
	if got[1].ListenTimeInMinutes != 2100 || got[1].UniqueArtistCount != 42 ||
		len(got[1].TopSongs) != 1 || got[1].TopSongs[0].Name != "Track B" ||
		len(got[1].TopArtists) != 1 || got[1].TopArtists[0].ArtworkURL != "https://img/ar2" ||
		len(got[1].TopAlbums) != 1 || got[1].TopAlbums[0].ID != "al2" {
		t.Fatalf("unexpected abridged month[1]: %+v", got[1])
	}
	if got[0].TopArtists[0].ArtworkURL != "" || got[0].TopArtists[0].Unavailable {
		t.Fatalf("missing artwork should not mark artist unavailable: %+v", got[0].TopArtists[0])
	}
}

func TestReplayYearParallelMergeAndWireQuirks(t *testing.T) {
	t.Parallel()
	year := time.Now().Year()
	periodID := fmt.Sprintf("year-%d", year)
	priorYear := year - 1

	var pageCalls, highlightsCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/me/music-summaries/"+periodID {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		if q.Get("format[resources]") == "map" {
			pageCalls.Add(1)
			if q.Get("meta") != "highlightReel" {
				t.Errorf("Page request missing meta=highlightReel: %s", r.URL.RawQuery)
			}
			fmt.Fprintf(w, `{
				"data": [{"id":%q,"type":"music-summaries"}],
				"resources": {
					"music-summaries": {
						%q: {
							"id": %q,
							"type": "music-summaries",
							"attributes": {
								"period": "year", "year": %d, "name": "%d",
								"listenTimeInMinutes": 54321, "uniqueSongCount": 400, "uniqueArtistCount": 120,
								"uniqueAlbumCount": 55, "uniqueGenreCount": 12, "uniquePlaylistCount": 9,
								"uniqueStationCount": 3, "topSongCount": 100
							},
							"meta": {
								"views": {"order": ["top-artists","top-songs","top-albums","top-genres","top-artist-by-month","year-summary-comparison","achieved-and-in-progress-milestones"]},
								"highlightReel": {
									"title": "<mark>Replay</mark> your year.",
									"ctaTitle": "Highlight Reel",
									"url": "https://replay.music.apple.com/?year=%d&highlights=true",
									"artwork": {
										"desktopFlavor": {"url":"https://img/desk","width":1180,"height":445},
										"mobileFlavor":  {"url":"https://img/mob","width":351,"height":460}
									}
								}
							},
							"relationships": {
								"playlist": {
									"meta": {"title": "Replay %d Playlist"},
									"data": [{"id":"pl.rp-year","type":"playlists"}]
								}
							},
							"views": {
								"top-songs": {
									"href": "/v1/me/music-summaries/%s/view/top-songs",
									"next": "/v1/me/music-summaries/%s/view/top-songs?offset=1",
									"attributes": {"title":"Top Songs","shortTitle":"Songs","subtitle":"2 Songs","highlights":[{"kind":"discovery","currentYear":%d,"pastYear":0}]},
									"meta": {"count": 2},
									"data": [{"id":"sum-song-1","type":"song-period-summaries"}]
								},
								"top-artists": {
									"href": "/v1/me/music-summaries/%s/view/top-artists",
									"attributes": {"title":"Top Artists","highlights":[{"kind":"loyalty","currentYear":%d,"pastYear":%d}]},
									"meta": {"count": 1},
									"data": [{"id":"sum-art-1","type":"artist-period-summaries"}]
								},
								"top-albums": {
									"attributes": {"title":"Top Albums"},
									"meta": {"count": 2},
									"data": [{"id":"sum-alb-1","type":"album-period-summaries"}]
								},
								"top-genres": {
									"attributes": {"title":"Top Genres","highlights":[{"kind":"throwback","currentYear":%d,"pastYear":2020}]},
									"meta": {"count": 1},
									"data": [{"id":"sum-gen-1","type":"genre-period-summaries"}]
								},
								"top-playlists": {
									"attributes": {"title":"Top Playlists"},
									"meta": {"count": 1},
									"data": [{"id":"sum-pl-1","type":"playlist-period-summaries"}]
								},
								"top-artist-by-month": {
									"attributes": {"title":"Top Artist by Month"},
									"data": [
										{"id":"art-1","type":"artists","meta":{"months":[5,2,1]}},
										{"id":"art-1","type":"artists","meta":{"months":[5,2,1]}},
										{"id":"art-2","type":"artists","meta":{"months":[6]}}
									]
								},
								"year-summary-comparison": {
									"attributes": {"title":"Remember last year?","year":"%d","priorYear":"%d"},
									"meta": {
										"comparisonOrder": [
											{"type":"artist-period-summaries","title":"Top Artist"},
											{"type":"song-period-summaries","title":"Top Song"},
											{"type":"album-period-summaries","title":"Top Album"}
										]
									},
									"data": [
										{"id":"sum-art-1","type":"artist-period-summaries"},
										{"id":"sum-art-prior","type":"artist-period-summaries"},
										{"id":"sum-song-1","type":"song-period-summaries"},
										{"id":"","type":"song-period-summaries"}
									]
								},
								"achieved-and-in-progress-milestones": {
									"attributes": {"title":"Milestones"},
									"data": [
										{"id":"ms-100k","type":"music-summaries-milestones"},
										{"id":"ms-next","type":"music-summaries-milestones"}
									]
								}
							}
						}
					},
					"song-period-summaries": {
						"sum-song-1": {"id":"sum-song-1","type":"song-period-summaries","attributes":{"playCount":120,"year":"%d","firstPlayed":"%d-01-02T00:00:00Z"},"relationships":{"song":{"data":[{"id":"song-1","type":"songs"}]}}}
					},
					"artist-period-summaries": {
						"sum-art-1":     {"id":"sum-art-1","type":"artist-period-summaries","attributes":{"listenTimeInMinutes":3400,"playCount":900,"year":"%d"},"relationships":{"artist":{"data":[{"id":"art-1","type":"artists"}]}}},
						"sum-art-prior": {"id":"sum-art-prior","type":"artist-period-summaries","attributes":{"listenTimeInMinutes":2100,"playCount":500,"year":"%d"},"relationships":{"artist":{"data":[{"id":"art-2","type":"artists"}]}}}
					},
					"album-period-summaries": {
						"sum-alb-1": {"id":"sum-alb-1","type":"album-period-summaries","attributes":{"listenTimeInMinutes":1800,"playCount":400,"year":"%d"},"relationships":{"album":{"data":[{"id":"alb-1","type":"albums"}]}}}
					},
					"genre-period-summaries": {
						"sum-gen-1": {"id":"sum-gen-1","type":"genre-period-summaries","attributes":{"genreName":"Indie","listenTimeInMinutes":9000,"playCount":2000},"relationships":{"genre":{"data":[{"id":"20","type":"genres"}]}}}
					},
					"playlist-period-summaries": {
						"sum-pl-1": {"id":"sum-pl-1","type":"playlist-period-summaries","attributes":{"listenTimeInMinutes":1200,"playCount":300},"relationships":{"playlist":{"data":[{"id":"pl.rp-year","type":"playlists"}]}}}
					},
					"songs": {
						"song-1": {"id":"song-1","type":"songs","attributes":{"name":"Lead Track","artistName":"Artist One","albumName":"Album One","artwork":{"url":"https://img/song1","bgColor":"112233"}}}
					},
					"artists": {
						"art-1": {"id":"art-1","type":"artists","attributes":{"name":"Artist One","inFavorites":true,"artwork":{"url":"https://img/art1"}}},
						"art-2": {"id":"art-2","type":"artists","attributes":{"name":"Artist Two"}}
					},
					"albums": {
						"alb-1": {"id":"alb-1","type":"albums","attributes":{"name":"Album One","artistName":"Artist One"}}
					},
					"genres": {
						"20": {"id":"20","type":"genres","attributes":{"name":"Indie","parentId":"14","parentName":"Pop","url":"https://music.apple.com/genre/20"}}
					},
					"playlists": {
						"pl.rp-year": {
							"id":"pl.rp-year","type":"playlists",
							"attributes":{
								"name":"Replay %d","artistNames":"Artist One, Artist Two","playlistType":"replay","url":"https://music.apple.com/pl/rp",
								"artwork":{"url":"https://img/pl"},
								"editorialArtwork":{"superHeroWide":{"url":"https://img/wide"},"superHeroTall":{"url":"https://img/tall"}},
								"editorialVideo":{"motionWideVideo21x9":{"video":"https://vid/wide.m3u8","previewFrame":{"url":"https://vid/wide.jpg"}},"motionTallVideo3x4":{"video":"https://vid/tall.m3u8"}}
							}
						}
					},
					"music-summaries-milestones": {
						"ms-100k": {"id":"ms-100k","type":"music-summaries-milestones","href":"/v1/me/music-summaries/milestones/ms-100k","attributes":{"kind":"listen-time","status":"achieved","value":"100000","dateReached":"%d-10-10","listenTimeInMinutes":100050,"artwork":{"darkFlavor":{"url":"https://img/ms-dark"},"lightFlavor":{"url":"https://img/ms-light"}}}},
						"ms-next": {"id":"ms-next","type":"music-summaries-milestones","attributes":{"kind":"artist","status":"in-progress","value":500}}
					}
				}
			}`, periodID, periodID, periodID, year, year, year, year, periodID, periodID, year, periodID, year, priorYear, year, year, priorYear, year, year, year, priorYear, year, year, year)
			return
		}

		// Highlights mode: MUST NOT carry format[resources]=map.
		highlightsCalls.Add(1)
		if q.Has("format[resources]") {
			t.Errorf("Highlights request must omit format[resources]=map: %s", r.URL.RawQuery)
		}
		fmt.Fprintf(w, `{
			"data": [{
				"id": %q,
				"type": "music-summaries",
				"attributes": {
					"period": "year", "year": %d, "name": "%d",
					"listenTimeInMinutes": 54321,
					"previousYearListenTimeInMinutes": 40000,
					"dailyAverageListenTimeInMinutes": 149,
					"achievedMilestoneCount": 9,
					"listeningStreaks": [{"lengthInDays": 64, "startDate": "%d-03-01", "endDate": "%d-05-03"}],
					"editorialTags": [{"tag": "focusing", "frequency": 8}]
				},
				"relationships": {
					"highest-milestones": {
						"data": [{"id":"ms-100k","type":"music-summaries-milestones","attributes":{"kind":"listen-time","status":"achieved","value":"100000","dateReached":"%d-10-10","listenTimeInMinutes":100050}}]
					}
				},
				"views": {
					"top-songs": {
						"meta": {"count": 2},
						"data": [
							{
								"id":"sum-song-1","type":"song-period-summaries",
								"attributes":{"playCount":120,"peakMonth":4,"year":"%d"},
								"relationships":{"song":{"data":[{"id":"song-1","type":"songs","attributes":{"name":"Lead Track","artistName":"Artist One","previews":[{"url":"https://audio/p1.m4a"}]}}]}}
							},
							{
								"id":"sum-song-2","type":"song-period-summaries",
								"attributes":{"playCount":45,"peakMonth":9,"year":"%d"},
								"relationships":{"song":{"data":[]}}
							}
						]
					},
					"top-artists": {
						"meta": {"count": 1},
						"data": [{
							"id":"sum-art-1","type":"artist-period-summaries",
							"attributes":{
								"listenTimeInMinutes":3400,"playCount":900,"firstListenYear":2022,"year":"%d",
								"insightKinds":["top-100-listener"],
								"insightHistory":[{"kind":"top-100-listener","achievedYears":[2025,%d],"occurrenceCount":2}]
							},
							"relationships":{"artist":{"data":[{"id":"art-1","type":"artists","attributes":{"name":"Artist One","editorialVideo":{"motionArtistSquare1x1":{"video":"https://vid/art-sq.m3u8","previewFrame":{"url":"https://vid/art-pf.jpg"}}}}}]}}
						}]
					},
					"top-albums": {
						"meta": {"count": 2},
						"data": [
							{
								"id":"sum-alb-1","type":"album-period-summaries",
								"attributes":{"listenTimeInMinutes":1800,"playCount":400,"year":"%d"},
								"relationships":{
									"album":{"data":[{"id":"alb-1","type":"albums","attributes":{"name":"Album One","artistName":"Artist One"},"relationships":{"tracks":{"data":[{"id":"song-1","type":"songs","attributes":{"name":"Lead Track","previews":[{"url":"https://audio/p1.m4a"}]}}]}}}]},
									"top-song":{"data":[{"id":"song-1","type":"songs","attributes":{"name":"Lead Track","previews":[{"url":"https://audio/p1.m4a"}]}}]}
								}
							},
							{
								"id":"sum-alb-2","type":"album-period-summaries",
								"attributes":{"listenTimeInMinutes":600,"playCount":120,"year":"%d"},
								"relationships":{
									"album":{"data":[{"id":"alb-2","type":"albums","attributes":{"name":"Album Two","artistName":"Artist Two"}}]},
									"top-song":{"data":[]}
								}
							}
						]
					},
					"top-genres": {
						"meta": {"count": 1},
						"data": [{
							"id":"sum-gen-1","type":"genre-period-summaries",
							"attributes":{"genreName":"Indie","listenTimeInMinutes":9000,"playCount":2000,"insightKinds":["top-500-listener"]},
							"relationships":{"genre":{"data":[{"id":"20","type":"genres","attributes":{"name":"Indie","parentId":"14","parentName":"Pop"}}]}}
						}]
					},
					"all-time-top-artists": {
						"data": [{
							"id":"sum-alltime-1","type":"artist-period-summaries",
							"attributes":{"listenTimeInMinutes":18000,"playCount":4500,"firstListenYear":2019},
							"relationships":{"artist":{"data":[{"id":"art-1","type":"artists","attributes":{"name":"Artist One"}}]}}
						}]
					}
				}
			}]
		}`, periodID, year, year, year, year, year, year, year, year, year, year, year)
	}))
	t.Cleanup(srv.Close)

	c := newTestLibraryClient(t, srv.URL)
	got, err := c.ReplayYear(t.Context(), "mut-token", year, ReplayOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pageCalls.Load() != 1 || highlightsCalls.Load() != 1 {
		t.Fatalf("expected 1 page + 1 highlights call, got %d + %d", pageCalls.Load(), highlightsCalls.Load())
	}
	if got.HighlightsPartial {
		t.Fatal("expected HighlightsPartial=false when both requests succeed")
	}
	if got.PreviousYearListenTimeInMinutes != 40000 || got.DailyAverageListenTimeInMinutes != 149 || got.AchievedMilestoneCount != 9 {
		t.Fatalf("extended stats not merged: %+v", got)
	}
	if len(got.ListeningStreaks) != 1 || got.ListeningStreaks[0].LengthInDays != 64 || got.ListeningStreaks[0].StartDate != fmt.Sprintf("%d-03-01", year) {
		t.Fatalf("unexpected ListeningStreaks: %+v", got.ListeningStreaks)
	}
	if len(got.EditorialTags) != 1 || got.EditorialTags[0].Tag != "focusing" || got.EditorialTags[0].Frequency != 8 {
		t.Fatalf("unexpected EditorialTags: %+v", got.EditorialTags)
	}
	if got.HighlightReel == nil || got.HighlightReel.Title != "Replay your year." || got.HighlightReel.CTATitle != "Highlight Reel" || got.HighlightReel.DesktopArtwork.Width != 1180 {
		t.Fatalf("unexpected HighlightReel: %+v", got.HighlightReel)
	}
	if got.Playlist == nil || got.Playlist.ID != "pl.rp-year" || got.Playlist.PlaylistType != "replay" || got.Playlist.WideVideoURL != "https://vid/wide.m3u8" || got.Playlist.SuperHeroWideURL != "https://img/wide" {
		t.Fatalf("unexpected Playlist: %+v", got.Playlist)
	}

	// TopSongs: Highlights supplied all 2 items (with peakMonth + preview + delisted #2),
	// Page supplied title + highlights + albumName + artwork; stale Page next cursor cleared!
	if got.TopSongs == nil || len(got.TopSongs.Items) != 2 || got.TopSongs.Next != "" || got.TopSongs.Title != "Top Songs" {
		t.Fatalf("unexpected TopSongs: %+v", got.TopSongs)
	}
	if got.TopSongs.Items[0].PeakMonth != 4 || got.TopSongs.Items[0].Item.PreviewURL != "https://audio/p1.m4a" || got.TopSongs.Items[0].Item.AlbumName != "Album One" {
		t.Fatalf("unexpected TopSongs[0]: %+v", got.TopSongs.Items[0])
	}
	if !got.TopSongs.Items[1].Item.Unavailable || got.TopSongs.Items[1].PlayCount != 45 {
		t.Fatalf("expected delisted TopSongs[1] unavailable with playCount intact: %+v", got.TopSongs.Items[1])
	}

	// TopArtists: merged Page inFavorites + Highlights firstListenYear/insights/video.
	if got.TopArtists == nil || len(got.TopArtists.Items) != 1 {
		t.Fatalf("unexpected TopArtists: %+v", got.TopArtists)
	}
	art0 := got.TopArtists.Items[0]
	if !art0.Item.InFavorites || art0.FirstListenYear != 2022 || !slices.Equal(art0.InsightKinds, []string{"top-100-listener"}) ||
		len(art0.InsightHistory) != 1 || art0.InsightHistory[0].OccurrenceCount != 2 || art0.Item.SquareVideoURL != "https://vid/art-sq.m3u8" {
		t.Fatalf("unexpected merged TopArtists[0]: %+v", art0)
	}

	// TopAlbums: album 1 has TopSong + TrackPreviews; album 2 has nil TopSong.
	if got.TopAlbums == nil || len(got.TopAlbums.Items) != 2 {
		t.Fatalf("unexpected TopAlbums: %+v", got.TopAlbums)
	}
	if got.TopAlbums.Items[0].TopSong == nil || got.TopAlbums.Items[0].TopSong.ID != "song-1" || len(got.TopAlbums.Items[0].TrackPreviews) != 1 {
		t.Fatalf("unexpected TopAlbums[0]: %+v", got.TopAlbums.Items[0])
	}
	if got.TopAlbums.Items[1].TopSong != nil {
		t.Fatalf("expected nil TopSong on album 2, got %+v", got.TopAlbums.Items[1].TopSong)
	}

	// TopGenres & TopPlaylists
	if got.TopGenres == nil || len(got.TopGenres.Items) != 1 || got.TopGenres.Items[0].GenreID != "20" || got.TopGenres.Items[0].ParentName != "Pop" || !slices.Equal(got.TopGenres.Items[0].InsightKinds, []string{"top-500-listener"}) {
		t.Fatalf("unexpected TopGenres: %+v", got.TopGenres)
	}
	if got.TopPlaylists == nil || len(got.TopPlaylists.Items) != 1 || got.TopPlaylists.Items[0].PlaylistType != "replay" || got.TopPlaylists.Items[0].ArtistNames == "" {
		t.Fatalf("unexpected TopPlaylists: %+v", got.TopPlaylists)
	}

	// By-month deduplication & sorted Months
	if got.TopArtistByMonth == nil || len(got.TopArtistByMonth.Items) != 2 || !slices.Equal(got.TopArtistByMonth.Items[0].Months, []int{1, 2, 5}) {
		t.Fatalf("unexpected TopArtistByMonth: %+v", got.TopArtistByMonth)
	}

	// YearComparison respects comparisonOrder and tolerates missing prior entry
	if got.YearComparison == nil || got.YearComparison.Year != year || got.YearComparison.PriorYear != priorYear || len(got.YearComparison.Cards) != 2 {
		t.Fatalf("unexpected YearComparison: %+v", got.YearComparison)
	}
	if got.YearComparison.Cards[0].Current == nil || got.YearComparison.Cards[0].Prior == nil ||
		got.YearComparison.Cards[1].Current == nil || got.YearComparison.Cards[1].Prior != nil {
		t.Fatalf("unexpected comparison cards: %+v", got.YearComparison.Cards)
	}

	// Milestones (string "100000" and int 500) + HighestMilestones + AllTimeTopArtists
	if got.Milestones == nil || len(got.Milestones.Milestones) != 2 || got.Milestones.Milestones[0].Value != "100000" || got.Milestones.Milestones[1].Value != "500" ||
		got.Milestones.Milestones[0].ArtworkDarkURL != "https://img/ms-dark" {
		t.Fatalf("unexpected Milestones: %+v", got.Milestones)
	}
	if len(got.HighestMilestones) != 1 || len(got.AllTimeTopArtists) != 1 {
		t.Fatalf("unexpected HighestMilestones/AllTimeTopArtists: %+v / %+v", got.HighestMilestones, got.AllTimeTopArtists)
	}
}

func TestReplayYearHighlightsDowngradePolicy(t *testing.T) {
	t.Parallel()
	const pagePayload = `{"data":[{"id":"year-2026","type":"music-summaries"}],"resources":{"music-summaries":{"year-2026":{"id":"year-2026","type":"music-summaries","attributes":{"period":"year","year":2026,"name":"2026","listenTimeInMinutes":1000}}}}}`

	cases := []struct {
		name           string
		hiStatus       int
		wantPartial    bool
		wantStatusCode int
	}{
		{"404 downgrades", http.StatusNotFound, true, 0},
		{"500 downgrades", http.StatusInternalServerError, true, 0},
		{"503 downgrades", http.StatusServiceUnavailable, true, 0},
		{"501 must not downgrade", http.StatusNotImplemented, false, http.StatusNotImplemented},
		{"401 must not downgrade", http.StatusUnauthorized, false, http.StatusUnauthorized},
		{"403 must not downgrade", http.StatusForbidden, false, http.StatusForbidden},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("format[resources]") == "map" {
					io.WriteString(w, pagePayload)
					return
				}
				w.WriteHeader(tc.hiStatus)
				fmt.Fprintf(w, `{"errors":[{"status":"%d","title":"err"}]}`, tc.hiStatus)
			}))
			t.Cleanup(srv.Close)

			got, err := newTestLibraryClient(t, srv.URL).ReplayYear(t.Context(), "mut-token", 2026, ReplayOptions{})
			if tc.wantPartial {
				if err != nil {
					t.Fatalf("expected partial success, got err: %v", err)
				}
				if !got.HighlightsPartial || got.ListenTimeInMinutes != 1000 {
					t.Fatalf("expected HighlightsPartial=true with page data, got %+v", got)
				}
				return
			}
			var reqErr *ampapi.RequestError
			if !errors.As(err, &reqErr) || reqErr.StatusCode != tc.wantStatusCode {
				t.Fatalf("expected HTTP %d error, got %v", tc.wantStatusCode, err)
			}
		})
	}

	t.Run("canceled context must not downgrade", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("format[resources]") == "map" {
				io.WriteString(w, pagePayload)
				return
			}
			cancel()
			<-r.Context().Done()
		}))
		t.Cleanup(srv.Close)

		_, err := newTestLibraryClient(t, srv.URL).ReplayYear(ctx, "mut-token", 2026, ReplayOptions{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
	})
}

func TestReplayMonthAndAllTime(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/v1/me/music-summaries/month-2026-11":
			if q.Get("format[resources]") != "map" ||
				q.Get("include[monthly-song-period-summaries]") != "song" ||
				!strings.Contains(q.Get("views"), "top-songs-for-months") ||
				!strings.Contains(q.Get("views"), "top-genres") ||
				!strings.Contains(q.Get("views"), "top-playlists") ||
				!strings.Contains(q.Get("views"), "top-stations") {
				t.Errorf("unexpected ReplayMonth query: %s", r.URL.RawQuery)
			}
			io.WriteString(w, `{
				"data":[{"id":"month-2026-11","type":"music-summaries"}],
				"resources":{
					"music-summaries":{"month-2026-11":{
						"id":"month-2026-11","type":"music-summaries",
						"attributes":{"period":"month","year":2026,"month":11,"name":"November","listenTimeInMinutes":3500},
						"views":{
							"top-songs-for-months":{"attributes":{"title":"Top Songs"},"meta":{"count":1},"data":[{"id":"ms1","type":"monthly-song-period-summaries"}]},
							"top-stations":{"attributes":{"title":"Top Stations"},"meta":{"count":1},"data":[{"id":"st1","type":"station-period-summaries"}]}
						}
					}},
					"monthly-song-period-summaries":{"ms1":{"id":"ms1","type":"monthly-song-period-summaries","attributes":{"playCount":18},"relationships":{"song":{"data":[{"id":"s1","type":"songs"}]}}}},
					"songs":{"s1":{"id":"s1","type":"songs","attributes":{"name":"Monthly Track","artistName":"Artist M"}}},
					"station-period-summaries":{"st1":{"id":"st1","type":"station-period-summaries","attributes":{"listenTimeInMinutes":90,"playCount":20},"relationships":{"station":{"data":[{"id":"ra.1","type":"stations"}]}}}},
					"stations":{"ra.1":{"id":"ra.1","type":"stations","attributes":{"name":"Discovery Station"}}}
				}
			}`)
		case "/v1/me/music-summaries/month-2026-12":
			io.WriteString(w, `{
				"data":[{"id":"month-2026-12","type":"music-summaries"}],
				"resources":{"music-summaries":{"month-2026-12":{"id":"month-2026-12","type":"music-summaries","attributes":{"period":"month","year":2026,"month":12,"name":"December","description":"Still processing."}}}}
			}`)
		case "/v1/me/music-summaries/all-time":
			if q.Get("format[resources]") != "map" || q.Get("views") != "top-songs,top-albums,top-artists" {
				t.Errorf("unexpected ReplayAllTime query: %s", r.URL.RawQuery)
			}
			io.WriteString(w, `{
				"data":[{"id":"all-time","type":"music-summaries"}],
				"resources":{
					"music-summaries":{"all-time":{
						"id":"all-time","type":"music-summaries",
						"attributes":{"period":"all-time","name":"All Time","listenTimeInMinutes":120000,"uniqueSongCount":1500},
						"relationships":{"playlist":{"data":[{"id":"pl.rp-all","type":"playlists"}]}},
						"views":{"top-artists":{"meta":{"count":1},"data":[{"id":"at-a1","type":"artist-period-summaries"}]}}
					}},
					"artist-period-summaries":{"at-a1":{"id":"at-a1","type":"artist-period-summaries","attributes":{"listenTimeInMinutes":15000},"relationships":{"artist":{"data":[{"id":"ar1","type":"artists"}]}}}},
					"artists":{"ar1":{"id":"ar1","type":"artists","attributes":{"name":"All Time Favorite"}}},
					"playlists":{"pl.rp-all":{"id":"pl.rp-all","type":"playlists","attributes":{"name":"Replay All Time","playlistType":"replay"}}}
				}
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	c := newTestLibraryClient(t, srv.URL)
	m11, err := c.ReplayMonth(t.Context(), "mut-token", 2026, 11, ReplayOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if m11.ID != "month-2026-11" || m11.Month != 11 || m11.TopSongs == nil || m11.TopSongs.Name != "top-songs-for-months" ||
		len(m11.TopSongs.Items) != 1 || m11.TopSongs.Items[0].Item.Name != "Monthly Track" ||
		m11.TopStations == nil || len(m11.TopStations.Items) != 1 || m11.TopStations.Items[0].Item.Name != "Discovery Station" {
		t.Fatalf("unexpected ReplayMonth 11: %+v", m11)
	}

	m12, err := c.ReplayMonth(t.Context(), "mut-token", 2026, 12, ReplayOptions{})
	if err != nil || m12.Description != "Still processing." || m12.ListenTimeInMinutes != 0 {
		t.Fatalf("unexpected ReplayMonth 12: %+v, err=%v", m12, err)
	}

	if _, err := c.ReplayMonth(t.Context(), "mut-token", 2026, 13, ReplayOptions{}); err == nil {
		t.Fatal("expected error for invalid month 13")
	}

	at, err := c.ReplayAllTime(t.Context(), "mut-token", ReplayOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if at.ID != "all-time" || at.ListenTimeInMinutes != 120000 || at.Playlist == nil || at.Playlist.ID != "pl.rp-all" ||
		at.TopArtists == nil || len(at.TopArtists.Items) != 1 || at.TopArtists.Items[0].Item.Name != "All Time Favorite" {
		t.Fatalf("unexpected ReplayAllTime: %+v", at)
	}
}

func TestReplayViewPageClampingValidationAndSSRF(t *testing.T) {
	t.Parallel()
	var gotRequests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequests.Add(1)
		q := r.URL.Query()
		switch r.URL.Path {
		case "/v1/me/music-summaries/year-2026/view/top-songs":
			if q.Get("limit") != "100" {
				t.Errorf("top-songs limit = %q, want clamped 100", q.Get("limit"))
			}
			io.WriteString(w, `{"data":[{"id":"s1","type":"song-period-summaries","attributes":{"playCount":50,"peakMonth":2},"relationships":{"song":{"data":[{"id":"101","type":"songs","attributes":{"name":"Song 101"}}]}}}]}`)
		case "/v1/me/music-summaries/all-time/view/top-artists":
			if q.Get("offset") == "60" {
				if q.Get("limit") != "30" {
					t.Errorf("NextURL limit = %q, want clamped 30", q.Get("limit"))
				}
				io.WriteString(w, `{"next":"/v1/me/music-summaries/all-time/view/top-artists?offset=90","data":[{"id":"a61","type":"artist-period-summaries","attributes":{"listenTimeInMinutes":300},"relationships":{"artist":{"data":[{"id":"61","type":"artists","attributes":{"name":"Artist 61"}}]}}}]}`)
				return
			}
			if q.Get("limit") != "30" || q.Get("offset") != "30" {
				t.Errorf("top-artists query = %s, want limit=30&offset=30", r.URL.RawQuery)
			}
			io.WriteString(w, `{"next":"/v1/me/music-summaries/all-time/view/top-artists?offset=60","data":[{"id":"a31","type":"artist-period-summaries","attributes":{"listenTimeInMinutes":500},"relationships":{"artist":{"data":[{"id":"31","type":"artists","attributes":{"name":"Artist 31"}}]}}}]}`)
		case "/v1/me/music-summaries/year-2026/view/achieved-and-in-progress-milestones":
			if q.Get("limit") != "30" {
				t.Errorf("milestones limit = %q, want clamped 30", q.Get("limit"))
			}
			io.WriteString(w, `{"data":[{"id":"ms-1","type":"music-summaries-milestones","attributes":{"kind":"song","status":"achieved","value":"500"}}]}`)
		default:
			t.Errorf("unexpected view path hit: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	c := newTestLibraryClient(t, srv.URL)
	ctx := t.Context()

	// Limit clamping: 500 -> 100 for top-songs.
	songsView, err := c.ReplayViewPage(ctx, "mut", "year-2026", "top-songs", ReplayViewOptions{Limit: 500})
	if err != nil || len(songsView.Items) != 1 || songsView.Items[0].Rank != 1 || songsView.Items[0].PeakMonth != 2 {
		t.Fatalf("top-songs view = %+v, err = %v", songsView, err)
	}

	// Limit clamping: 100 -> 30 for top-artists with offset=30 -> Rank=31.
	artistsView, err := c.ReplayViewPage(ctx, "mut", "all-time", "top-artists", ReplayViewOptions{Offset: 30, Limit: 100})
	if err != nil || len(artistsView.Items) != 1 || artistsView.Items[0].Rank != 31 || artistsView.Next == "" {
		t.Fatalf("top-artists view = %+v, err = %v", artistsView, err)
	}

	// Follow valid relative NextURL (and clamp excessive limit on NextURL).
	nextView, err := c.ReplayViewPage(ctx, "mut", "all-time", "top-artists", ReplayViewOptions{
		NextURL: "/v1/me/music-summaries/all-time/view/top-artists?offset=60&limit=99",
	})
	if err != nil || len(nextView.Items) != 1 || nextView.Items[0].Rank != 61 {
		t.Fatalf("next view = %+v, err = %v", nextView, err)
	}

	// Milestone view populates Milestones slice.
	msView, err := c.ReplayViewPage(ctx, "mut", "year-2026", "achieved-and-in-progress-milestones", ReplayViewOptions{Limit: 50})
	if err != nil || len(msView.Milestones) != 1 || msView.Milestones[0].Value != "500" || len(msView.Items) != 0 {
		t.Fatalf("milestone view = %+v, err = %v", msView, err)
	}

	requestsBeforeRejections := gotRequests.Load()

	// Guardrail rejections (zero HTTP requests allowed).
	rejectCases := []struct {
		name     string
		periodID string
		viewName string
		opts     ReplayViewOptions
	}{
		{"year-summary-comparison blocked", "year-2026", "year-summary-comparison", ReplayViewOptions{}},
		{"invalid periodID", "year-26", "top-songs", ReplayViewOptions{}},
		{"padded month periodID rejected", "month-2026-01", "top-songs-for-months", ReplayViewOptions{}},
		{"offset and NextURL mutually exclusive", "all-time", "top-artists", ReplayViewOptions{Offset: 30, NextURL: "/v1/me/music-summaries/all-time/view/top-artists?offset=30"}},
		{"SSRF absolute https URL", "all-time", "top-artists", ReplayViewOptions{NextURL: "https://evil.example/v1/me/music-summaries/all-time/view/top-artists"}},
		{"SSRF absolute http URL", "all-time", "top-artists", ReplayViewOptions{NextURL: "http://127.0.0.1/v1/me/music-summaries/all-time/view/top-artists"}},
		{"SSRF scheme-relative URL", "all-time", "top-artists", ReplayViewOptions{NextURL: "//evil.example/v1/me/music-summaries/all-time/view/top-artists"}},
		{"SSRF wrong prefix", "all-time", "top-artists", ReplayViewOptions{NextURL: "/v1/catalog/us/songs/1"}},
		{"SSRF dot-dot traversal", "all-time", "top-artists", ReplayViewOptions{NextURL: "/v1/me/music-summaries/../library/songs"}},
		{"SSRF encoded dot-dot traversal", "all-time", "top-artists", ReplayViewOptions{NextURL: "/v1/me/music-summaries/%2e%2e/library/songs"}},
		{"SSRF comparison via NextURL", "year-2026", "top-songs", ReplayViewOptions{NextURL: "/v1/me/music-summaries/year-2026/view/year-summary-comparison"}},
	}
	for _, tc := range rejectCases {
		if _, err := c.ReplayViewPage(ctx, "mut", tc.periodID, tc.viewName, tc.opts); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
	if gotRequests.Load() != requestsBeforeRejections {
		t.Fatalf("rejected calls issued %d unexpected HTTP requests", gotRequests.Load()-requestsBeforeRejections)
	}
}

func TestReplayMilestonesAndShareAsset(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch r.URL.Path {
		case "/v1/me/music-summaries/milestones":
			if q.Get("ids") != "year-2026" || q.Get("include[music-summaries-milestones]") != "top-artists,top-songs,top-albums" {
				t.Errorf("unexpected ReplayMilestones query: %s", r.URL.RawQuery)
			}
			io.WriteString(w, `{
				"data": [{
					"id": "year-2026-listen-time-minutes-100000",
					"type": "music-summaries-milestones",
					"href": "/v1/me/music-summaries/milestones/year-2026-listen-time-minutes-100000",
					"attributes": {
						"kind": "listen-time", "status": "achieved", "value": "100000",
						"dateReached": "2026-10-29", "listenTimeInMinutes": 100063,
						"artwork": {"darkFlavor":{"url":"https://img/dark"},"lightFlavor":{"url":"https://img/light"}}
					},
					"relationships": {
						"top-artists": {"data":[{"id":"a1","type":"artists","attributes":{"name":"Snapshot Artist"}}]},
						"top-songs":   {"data":[{"id":"s1","type":"songs","attributes":{"name":"Snapshot Song","artistName":"Snapshot Artist"}}]},
						"top-albums":  {"data":[{"id":"al1","type":"albums","attributes":{"name":"Snapshot Album","artistName":"Snapshot Artist"}}]}
					}
				}]
			}`)
		case "/v1/me/music-summaries/year-2026/share-asset":
			if q.Get("action") != "generate-url" || q.Get("assetKind") != "yearly-summary" ||
				q.Get("colorTheme") != "dark" || q.Get("backgroundColorScheme") != "1" {
				t.Errorf("unexpected year-2026 share-asset query: %s", r.URL.RawQuery)
			}
			io.WriteString(w, `{"results":{"share-asset":{"url":"https://is1-ssl.mzstatic.com/image/thumb/gen/{w}x{h}AMRply.MYSC03.{f}?sig=abc"}}}`)
		case "/v1/me/music-summaries/all-time/share-asset":
			if q.Get("colorTheme") != "light" || q.Get("backgroundColorScheme") != "-1" || q.Get("value") != "ms-1" {
				t.Errorf("unexpected all-time share-asset query: %s", r.URL.RawQuery)
			}
			io.WriteString(w, `{"results":{"share-asset":{"url":"https://is1-ssl.mzstatic.com/image/thumb/gen/{w}x{h}AMRply.MYSC03.{f}?sig=def"}}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	c := newTestLibraryClient(t, srv.URL)
	ctx := t.Context()

	snaps, err := c.ReplayMilestones(ctx, "mut", 2026, ReplayOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 1 || snaps[0].Value != "100000" || snaps[0].ListenTimeInMinutes != 100063 ||
		snaps[0].ArtworkDarkURL != "https://img/dark" || snaps[0].ArtworkLightURL != "https://img/light" ||
		len(snaps[0].TopArtists) != 1 || snaps[0].TopArtists[0].Name != "Snapshot Artist" ||
		len(snaps[0].TopSongs) != 1 || snaps[0].TopSongs[0].Name != "Snapshot Song" ||
		len(snaps[0].TopAlbums) != 1 || snaps[0].TopAlbums[0].Name != "Snapshot Album" {
		t.Fatalf("unexpected milestone snapshot: %+v", snaps)
	}

	asset, err := c.ReplayShareAsset(ctx, "mut", "year-2026", ReplayShareAssetOptions{
		AssetKind: "yearly-summary",
	})
	if err != nil {
		t.Fatal(err)
	}
	if asset.Width != 1080 || asset.Height != 1920 || asset.Format != "png" ||
		asset.URL != "https://is1-ssl.mzstatic.com/image/thumb/gen/1080x1920AMRply.MYSC03.png?sig=abc" {
		t.Fatalf("unexpected share asset: %+v", asset)
	}

	atAsset, err := c.ReplayShareAsset(ctx, "mut", "all-time", ReplayShareAssetOptions{
		AssetKind:  "all-time-summary",
		ColorTheme: "light",
		Value:      "ms-1",
	})
	if err != nil || !strings.Contains(atAsset.URL, "1080x1920AMRply.MYSC03.png?sig=def") {
		t.Fatalf("unexpected all-time share asset: %+v, err=%v", atAsset, err)
	}

	if _, err := c.ReplayShareAsset(ctx, "mut", "year-2026", ReplayShareAssetOptions{}); err == nil {
		t.Fatal("expected error for missing AssetKind")
	}
	if _, err := c.ReplayShareAsset(ctx, "mut", "year-2026", ReplayShareAssetOptions{AssetKind: "yearly-summary", ColorTheme: "neon"}); err == nil {
		t.Fatal("expected error for invalid ColorTheme")
	}
}

func TestAmpapiResourceAdditiveFieldsPreserveIntValue(t *testing.T) {
	t.Parallel()
	const raw = `{
		"id":"pl.rp-1","type":"playlists",
		"attributes":{
			"name":"Replay 2026",
			"playlistType":"replay",
			"value":1,
			"previews":[{"url":"https://audio-ssl.itunes.apple.com/preview.m4a"}]
		}
	}`
	var res ampapi.Resource
	if err := json.Unmarshal([]byte(raw), &res); err != nil {
		t.Fatal(err)
	}
	a := res.Attrs()
	if a.PlaylistType != "replay" || a.Value != 1 || len(a.Previews) != 1 || a.Previews[0].URL != "https://audio-ssl.itunes.apple.com/preview.m4a" {
		t.Fatalf("unexpected decoded attributes: %+v", a)
	}
}

func TestReplayArtworkTemplateNormalizationAndTextCleaning(t *testing.T) {
	t.Parallel()

	t.Run("helpers", func(t *testing.T) {
		t.Parallel()
		artCases := []struct {
			raw      string
			isArtist bool
			want     string
		}{
			{
				raw:      "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/{w}x{h}{c}.{f}",
				isArtist: true,
				want:     "https://is1-ssl.mzstatic.com/image/thumb/AMCArtistImages221/{w}x{h}cc.jpg",
			},
			{
				raw:      "https://is1-ssl.mzstatic.com/image/thumb/Music221/{w}x{h}{c}.{f}",
				isArtist: false,
				want:     "https://is1-ssl.mzstatic.com/image/thumb/Music221/{w}x{h}bb.jpg",
			},
			{
				raw:      "https://is1-ssl.mzstatic.com/image/thumb/gen/{w}x{h}AMRply.MAG01.{f}?sig=1",
				isArtist: false,
				want:     "https://is1-ssl.mzstatic.com/image/thumb/gen/{w}x{h}AMRply.MAG01.png?sig=1",
			},
			{
				raw:      "https://is1-ssl.mzstatic.com/image/thumb/share-asset/{w}x{h}{c}.{f}",
				isArtist: false,
				want:     "https://is1-ssl.mzstatic.com/image/thumb/share-asset/{w}x{h}bb.png",
			},
			{
				raw:      "https://store-039.blobstore.apple.com/itms2-assets-massilia-039001/Purple221/v4/12/34/56/image?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=abc%2F20261227&X-Amz-Signature=deadbeef",
				isArtist: false,
				want:     "https://store-039.blobstore.apple.com/itms2-assets-massilia-039001/Purple221/v4/12/34/56/image?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=abc%2F20261227&X-Amz-Signature=deadbeef",
			},
			{
				raw:      "",
				isArtist: true,
				want:     "",
			},
		}
		for _, tc := range artCases {
			if got := normalizeReplayArtworkURL(tc.raw, tc.isArtist); got != tc.want {
				t.Errorf("normalizeReplayArtworkURL(%q, %v) = %q, want %q", tc.raw, tc.isArtist, got, tc.want)
			}
		}

		textCases := []struct {
			in   string
			want string
		}{
			{"<mark>最爱歌曲</mark>\n比较", "最爱歌曲 比较"},
			{`<mark>最爱歌曲</mark>\n比较`, "最爱歌曲 比较"},
			{"<mark>Replay</mark> your year.", "Replay your year."},
			{"  <mark>Top\r\nArtist</mark>  <br/>  Comparison  ", "Top Artist Comparison"},
			{"", ""},
		}
		for _, tc := range textCases {
			if got := cleanReplayText(tc.in); got != tc.want {
				t.Errorf("cleanReplayText(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})

	t.Run("parsed replay year fields", func(t *testing.T) {
		t.Parallel()
		const payload = `{
			"data": [{"id":"year-2026","type":"music-summaries"}],
			"resources": {
				"music-summaries": {
					"year-2026": {
						"id": "year-2026",
						"type": "music-summaries",
						"attributes": {"period":"year","year":2026,"name":"2026","listenTimeInMinutes":5000},
						"meta": {
							"highlightReel": {
								"title": "<mark>2026</mark>\n音乐回忆",
								"ctaTitle": "Watch",
								"artwork": {
									"desktopFlavor": {"url":"https://img/desk/{w}x{h}{c}.{f}"},
									"mobileFlavor":  {"url":"https://img/mob/{w}x{h}AMRply.HR01.{f}"}
								}
							}
						},
						"relationships": {
							"playlist": {"data":[{"id":"pl.rp-2026","type":"playlists"}]}
						},
						"views": {
							"top-artists": {"data":[{"id":"sa-1","type":"artist-period-summaries"}]},
							"top-songs":   {"data":[{"id":"ss-1","type":"song-period-summaries"}]},
							"year-summary-comparison": {
								"attributes": {"title":"<mark>年度</mark>\\n对比","year":"2026","priorYear":"2025"},
								"meta": {"comparisonOrder":[{"type":"song-period-summaries","title":"<mark>最爱歌曲</mark>\n比较"}]},
								"data": [{"id":"ss-1","type":"song-period-summaries"}]
							},
							"achieved-and-in-progress-milestones": {
								"data": [{"id":"ms-1","type":"music-summaries-milestones"}]
							}
						}
					}
				},
				"artist-period-summaries": {
					"sa-1": {"id":"sa-1","type":"artist-period-summaries","attributes":{"listenTimeInMinutes":900},"relationships":{"artist":{"data":[{"id":"ar-1","type":"artists"}]}}}
				},
				"song-period-summaries": {
					"ss-1": {"id":"ss-1","type":"song-period-summaries","attributes":{"playCount":50,"year":"2026"},"relationships":{"song":{"data":[{"id":"s-1","type":"songs"}]}}}
				},
				"artists": {
					"ar-1": {
						"id":"ar-1","type":"artists",
						"attributes":{
							"name":"Artist One",
							"artwork":{"url":"https://img/artist/{w}x{h}{c}.{f}"},
							"editorialVideo":{"motionArtistSquare1x1":{"video":"https://vid/a.m3u8","previewFrame":{"url":"https://img/vp/{w}x{h}{c}.{f}"}}}
						}
					}
				},
				"songs": {
					"s-1": {"id":"s-1","type":"songs","attributes":{"name":"Song One","artwork":{"url":"https://img/song/{w}x{h}{c}.{f}"}}}
				},
				"playlists": {
					"pl.rp-2026": {
						"id":"pl.rp-2026","type":"playlists",
						"attributes":{
							"name":"Replay 2026",
							"artwork":{"url":"https://img/pl/{w}x{h}{c}.{f}"},
							"editorialArtwork":{
								"superHeroWide":{"url":"https://img/wide/{w}x{h}{c}.{f}"},
								"superHeroTall":{"url":"https://img/tall/{w}x{h}{c}.{f}"}
							}
						}
					}
				},
				"music-summaries-milestones": {
					"ms-1": {
						"id":"ms-1","type":"music-summaries-milestones",
						"attributes":{
							"kind":"listen-time","status":"achieved","value":"100000",
							"artwork":{
								"darkFlavor":{"url":"https://img/ms/{w}x{h}AMRply.MAG01.{f}"},
								"lightFlavor":{"url":"https://img/ms/{w}x{h}AMRply.MAG01L.{f}"}
							}
						}
					}
				}
			}
		}`

		var doc replayDocument
		if err := json.Unmarshal([]byte(payload), &doc); err != nil {
			t.Fatal(err)
		}
		got, err := parseReplayPeriod(&doc)
		if err != nil {
			t.Fatal(err)
		}
		if got.HighlightReel == nil || got.HighlightReel.Title != "2026 音乐回忆" ||
			got.HighlightReel.DesktopArtwork.URL != "https://img/desk/{w}x{h}bb.jpg" ||
			got.HighlightReel.MobileArtwork.URL != "https://img/mob/{w}x{h}AMRply.HR01.png" {
			t.Fatalf("unexpected HighlightReel: %+v", got.HighlightReel)
		}
		if got.TopArtists == nil || len(got.TopArtists.Items) != 1 ||
			got.TopArtists.Items[0].Item.ArtworkURL != "https://img/artist/{w}x{h}cc.jpg" ||
			got.TopArtists.Items[0].Item.VideoPreviewURL != "https://img/vp/{w}x{h}bb.jpg" {
			t.Fatalf("unexpected TopArtists artwork: %+v", got.TopArtists)
		}
		if got.TopSongs == nil || len(got.TopSongs.Items) != 1 ||
			got.TopSongs.Items[0].Item.ArtworkURL != "https://img/song/{w}x{h}bb.jpg" {
			t.Fatalf("unexpected TopSongs artwork: %+v", got.TopSongs)
		}
		if got.Playlist == nil ||
			got.Playlist.ArtworkURL != "https://img/pl/{w}x{h}bb.jpg" ||
			got.Playlist.SuperHeroWideURL != "https://img/wide/{w}x{h}bb.jpg" ||
			got.Playlist.SuperHeroTallURL != "https://img/tall/{w}x{h}bb.jpg" {
			t.Fatalf("unexpected Playlist artwork: %+v", got.Playlist)
		}
		if got.Milestones == nil || len(got.Milestones.Milestones) != 1 ||
			got.Milestones.Milestones[0].ArtworkDarkURL != "https://img/ms/{w}x{h}AMRply.MAG01.png" ||
			got.Milestones.Milestones[0].ArtworkLightURL != "https://img/ms/{w}x{h}AMRply.MAG01L.png" {
			t.Fatalf("unexpected Milestones artwork: %+v", got.Milestones)
		}
		if got.YearComparison == nil || got.YearComparison.Title != "年度 对比" ||
			len(got.YearComparison.Cards) != 1 || got.YearComparison.Cards[0].Title != "最爱歌曲 比较" {
			t.Fatalf("unexpected YearComparison titles: %+v", got.YearComparison)
		}
	})
}

func TestReplayPlaylistRefSquareVideoAndMerge(t *testing.T) {
	t.Parallel()

	t.Run("prefers motionSquareVideo1x1 over motionDetailSquare without mixing WideVideoURL", func(t *testing.T) {
		t.Parallel()
		const payload = `{
			"data": [{"id":"year-2026","type":"music-summaries"}],
			"resources": {
				"music-summaries": {
					"year-2026": {
						"id":"year-2026","type":"music-summaries",
						"attributes":{"period":"year","year":2026,"name":"2026"},
						"relationships":{"playlist":{"data":[{"id":"pl.rp-2026","type":"playlists"}]}}
					}
				},
				"playlists": {
					"pl.rp-2026": {
						"id":"pl.rp-2026","type":"playlists",
						"attributes":{
							"name":"Replay 2026",
							"playlistType":"replay",
							"editorialVideo":{
								"motionSquareVideo1x1":{"video":"https://vid/sq-1x1.m3u8","previewFrame":{"url":"https://img/sq/{w}x{h}{c}.{f}"}},
								"motionDetailSquare":{"video":"https://vid/sq-detail.m3u8","previewFrame":{"url":"https://img/detail/{w}x{h}{c}.{f}"}},
								"motionWideVideo21x9":{"video":"https://vid/wide-21x9.m3u8","previewFrame":{"url":"https://img/wide/{w}x{h}{c}.{f}"}},
								"motionTallVideo3x4":{"video":"https://vid/tall-3x4.m3u8"}
							}
						}
					}
				}
			}
		}`
		var doc replayDocument
		if err := json.Unmarshal([]byte(payload), &doc); err != nil {
			t.Fatal(err)
		}
		got, err := parseReplayPeriod(&doc)
		if err != nil {
			t.Fatal(err)
		}
		if got.Playlist == nil {
			t.Fatal("expected non-nil Playlist")
		}
		if got.Playlist.SquareVideoURL != "https://vid/sq-1x1.m3u8" {
			t.Errorf("SquareVideoURL = %q, want motionSquareVideo1x1 URL", got.Playlist.SquareVideoURL)
		}
		if got.Playlist.WideVideoURL != "https://vid/wide-21x9.m3u8" {
			t.Errorf("WideVideoURL = %q, want motionWideVideo21x9 URL", got.Playlist.WideVideoURL)
		}
		if got.Playlist.TallVideoURL != "https://vid/tall-3x4.m3u8" {
			t.Errorf("TallVideoURL = %q, want motionTallVideo3x4 URL", got.Playlist.TallVideoURL)
		}
		if got.Playlist.VideoPreviewURL != "https://img/sq/{w}x{h}bb.jpg" {
			t.Errorf("VideoPreviewURL = %q, want normalized square preview frame", got.Playlist.VideoPreviewURL)
		}
	})

	t.Run("falls back to motionDetailSquare when motionSquareVideo1x1 is absent", func(t *testing.T) {
		t.Parallel()
		const payload = `{
			"data": [{"id":"year-2026","type":"music-summaries"}],
			"resources": {
				"music-summaries": {
					"year-2026": {
						"id":"year-2026","type":"music-summaries",
						"attributes":{"period":"year","year":2026,"name":"2026"},
						"relationships":{"playlist":{"data":[{"id":"pl.rp-2026","type":"playlists"}]}}
					}
				},
				"playlists": {
					"pl.rp-2026": {
						"id":"pl.rp-2026","type":"playlists",
						"attributes":{
							"name":"Replay 2026",
							"editorialVideo":{
								"motionDetailSquare":{"video":"https://vid/sq-detail.m3u8"},
								"motionWideVideo21x9":{"video":"https://vid/wide-21x9.m3u8"}
							}
						}
					}
				}
			}
		}`
		var doc replayDocument
		if err := json.Unmarshal([]byte(payload), &doc); err != nil {
			t.Fatal(err)
		}
		got, err := parseReplayPeriod(&doc)
		if err != nil {
			t.Fatal(err)
		}
		if got.Playlist == nil || got.Playlist.SquareVideoURL != "https://vid/sq-detail.m3u8" || got.Playlist.WideVideoURL != "https://vid/wide-21x9.m3u8" {
			t.Fatalf("unexpected playlist videos: %+v", got.Playlist)
		}
	})

	t.Run("mergePlaylistRef preserves SquareVideoURL independently from WideVideoURL", func(t *testing.T) {
		t.Parallel()
		pageOnlyWide := &ReplayPlaylistRef{
			ID:           "pl.rp-2026",
			WideVideoURL: "https://vid/wide-21x9.m3u8",
		}
		hiOnlySquare := &ReplayPlaylistRef{
			ID:             "pl.rp-2026",
			SquareVideoURL: "https://vid/sq-1x1.m3u8",
			TallVideoURL:   "https://vid/tall-3x4.m3u8",
		}
		merged := mergePlaylistRef(pageOnlyWide, hiOnlySquare)
		if merged.SquareVideoURL != "https://vid/sq-1x1.m3u8" || merged.WideVideoURL != "https://vid/wide-21x9.m3u8" || merged.TallVideoURL != "https://vid/tall-3x4.m3u8" {
			t.Fatalf("unexpected merged playlist videos: %+v", merged)
		}

		// Page SquareVideoURL takes precedence over Highlights SquareVideoURL.
		pageWithSquare := &ReplayPlaylistRef{
			ID:             "pl.rp-2026",
			SquareVideoURL: "https://vid/page-sq.m3u8",
			WideVideoURL:   "https://vid/page-wide.m3u8",
		}
		mergedPref := mergePlaylistRef(pageWithSquare, hiOnlySquare)
		if mergedPref.SquareVideoURL != "https://vid/page-sq.m3u8" || mergedPref.WideVideoURL != "https://vid/page-wide.m3u8" {
			t.Fatalf("expected page SquareVideoURL precedence, got %+v", mergedPref)
		}

		// WideVideoURL alone must never spill into SquareVideoURL.
		wideOnly := mergePlaylistRef(pageOnlyWide, &ReplayPlaylistRef{ID: "pl.rp-2026"})
		if wideOnly.SquareVideoURL != "" || wideOnly.WideVideoURL != "https://vid/wide-21x9.m3u8" {
			t.Fatalf("unexpected cross-contamination between wide and square video URLs: %+v", wideOnly)
		}
	})
}

func TestReplayPrivatePlaylistArtworkEnrichment(t *testing.T) {
	t.Parallel()

	const signedBlobURL = "https://store-039.blobstore.apple.com/itms2-assets-massilia-039001/Purple221/v4/aa/bb/cc/image?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=cred%2F20261227&X-Amz-Signature=deadbeef01"
	const signedPriorURL = "https://store-040.blobstore.apple.com/itms2-assets-massilia-040001/Purple221/v4/dd/ee/ff/image?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=cafebabe02"

	t.Run("ReplayYear batch enriches TopPlaylists and YearComparison preserving signed URLs and skipping existing art", func(t *testing.T) {
		t.Parallel()
		var (
			batchCalls  atomic.Int32
			singleCalls atomic.Int32
			gotBatchIDs string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/storefronts/us":
				io.WriteString(w, `{"data":[{"id":"us","attributes":{"name":"United States","defaultLanguageTag":"en-US","supportedLanguageTags":["en-US"]}}]}`)
			case "/v1/me/music-summaries/year-2026":
				if r.URL.Query().Get("format[resources]") == "map" {
					io.WriteString(w, `{
						"data": [{"id":"year-2026","type":"music-summaries"}],
						"resources": {
							"music-summaries": {
								"year-2026": {
									"id":"year-2026","type":"music-summaries",
									"attributes":{"period":"year","year":2026,"name":"2026","listenTimeInMinutes":9000},
									"views": {
										"top-playlists": {
											"attributes":{"title":"Top Playlists"},
											"meta":{"count":4},
											"data":[
												{"id":"sum-pl-blob","type":"playlist-period-summaries"},
												{"id":"sum-pl-cat","type":"playlist-period-summaries"},
												{"id":"sum-pl-existing","type":"playlist-period-summaries"},
												{"id":"sum-pl-rp","type":"playlist-period-summaries"}
											]
										},
										"year-summary-comparison": {
											"attributes":{"title":"Compare","year":"2026","priorYear":"2025"},
											"meta":{"comparisonOrder":[{"type":"playlist-period-summaries","title":"Top Playlist"}]},
											"data":[
												{"id":"sum-pl-blob","type":"playlist-period-summaries"},
												{"id":"sum-pl-prior","type":"playlist-period-summaries"}
											]
										}
									}
								}
							},
							"playlist-period-summaries": {
								"sum-pl-blob":     {"id":"sum-pl-blob","type":"playlist-period-summaries","attributes":{"year":"2026","listenTimeInMinutes":600},"relationships":{"playlist":{"data":[{"id":"pl.u-blob","type":"playlists"}]}}},
								"sum-pl-cat":      {"id":"sum-pl-cat","type":"playlist-period-summaries","attributes":{"year":"2026","listenTimeInMinutes":400},"relationships":{"playlist":{"data":[{"id":"pl.u-catfallback","type":"playlists"}]}}},
								"sum-pl-existing": {"id":"sum-pl-existing","type":"playlist-period-summaries","attributes":{"year":"2026","listenTimeInMinutes":300},"relationships":{"playlist":{"data":[{"id":"pl.u-existing","type":"playlists"}]}}},
								"sum-pl-rp":       {"id":"sum-pl-rp","type":"playlist-period-summaries","attributes":{"year":"2026","listenTimeInMinutes":200},"relationships":{"playlist":{"data":[{"id":"pl.rp-2026","type":"playlists"}]}}},
								"sum-pl-prior":    {"id":"sum-pl-prior","type":"playlist-period-summaries","attributes":{"year":"2025","listenTimeInMinutes":500},"relationships":{"playlist":{"data":[{"id":"pl.u-prior","type":"playlists"}]}}}
							},
							"playlists": {
								"pl.u-blob":        {"id":"pl.u-blob","type":"playlists","attributes":{"name":"My Blob Mix","playlistType":"user-shared"}},
								"pl.u-catfallback": {"id":"pl.u-catfallback","type":"playlists","attributes":{"name":"Catalog Fallback Mix","playlistType":"user-shared"}},
								"pl.u-existing":    {"id":"pl.u-existing","type":"playlists","attributes":{"name":"Already Covered","playlistType":"user-shared","artwork":{"url":"https://img/existing","bgColor":"aaaaaa"}}},
								"pl.rp-2026":       {"id":"pl.rp-2026","type":"playlists","attributes":{"name":"Replay 2026","playlistType":"replay"}},
								"pl.u-prior":       {"id":"pl.u-prior","type":"playlists","attributes":{"name":"Prior Year Mix","playlistType":"user-shared"}}
							}
						}
					}`)
					return
				}
				// Highlights payload omits top-playlists artwork too.
				io.WriteString(w, `{"data":[{"id":"year-2026","type":"music-summaries","attributes":{"period":"year","year":2026,"name":"2026"}}]}`)
			case "/v1/catalog/us/playlists":
				batchCalls.Add(1)
				if r.Header.Get("Media-User-Token") != "mut-token" {
					t.Errorf("missing Media-User-Token on batch playlist lookup: %q", r.Header.Get("Media-User-Token"))
				}
				q := r.URL.Query()
				if q.Get("include") != "library" || q.Get("l") != "en-US" {
					t.Errorf("unexpected batch playlist query: %s", r.URL.RawQuery)
				}
				gotBatchIDs = q.Get("ids")
				fmt.Fprintf(w, `{
					"data": [
						{
							"id": "pl.u-blob",
							"attributes": {"artwork": {"url": "https://img/catalog-should-not-win/{w}x{h}{c}.{f}", "bgColor": "999999"}},
							"relationships": {"library": {"data": [{"attributes": {"artwork": {"url": %q, "bgColor": "112233", "textColor1": "ffffff"}}}]}}
						},
						{
							"id": "pl.u-catfallback",
							"attributes": {"artwork": {"url": "https://is1-ssl.mzstatic.com/image/thumb/Music221/{w}x{h}{c}.{f}", "bgColor": "445566"}},
							"relationships": {"library": {"data": []}}
						},
						{
							"id": "pl.u-prior",
							"relationships": {"library": {"data": [{"attributes": {"artwork": {"url": %q, "bgColor": "223344"}}}]}}
						}
					]
				}`, signedBlobURL, signedPriorURL)
			default:
				if strings.HasPrefix(r.URL.Path, "/v1/catalog/us/playlists/") {
					singleCalls.Add(1)
				}
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		c := newTestLibraryClient(t, srv.URL)
		got, err := c.ReplayYear(t.Context(), "mut-token", 2026, ReplayOptions{Storefront: "US", Language: "en-US"})
		if err != nil {
			t.Fatal(err)
		}
		if batchCalls.Load() != 1 || singleCalls.Load() != 0 {
			t.Fatalf("expected 1 batch call and 0 single calls, got batch=%d single=%d", batchCalls.Load(), singleCalls.Load())
		}
		if gotBatchIDs != "pl.u-blob,pl.u-catfallback,pl.u-prior" {
			t.Fatalf("batch ids = %q, want deduplicated missing pl.u-* IDs only", gotBatchIDs)
		}
		if got.TopPlaylists == nil || len(got.TopPlaylists.Items) != 4 {
			t.Fatalf("unexpected TopPlaylists: %+v", got.TopPlaylists)
		}
		// pl.u-blob: signed URL verbatim + library colors win over catalog fallback.
		blobItem := got.TopPlaylists.Items[0].Item
		if blobItem.ArtworkURL != signedBlobURL || blobItem.ArtworkColors.BgColor != "112233" || blobItem.ArtworkColors.TextColor1 != "ffffff" {
			t.Fatalf("unexpected pl.u-blob item: %+v", blobItem)
		}
		// pl.u-catfallback: catalog attributes.artwork normalized + colors.
		catItem := got.TopPlaylists.Items[1].Item
		if catItem.ArtworkURL != "https://is1-ssl.mzstatic.com/image/thumb/Music221/{w}x{h}bb.jpg" || catItem.ArtworkColors.BgColor != "445566" {
			t.Fatalf("unexpected pl.u-catfallback item: %+v", catItem)
		}
		// pl.u-existing: untouched.
		existingItem := got.TopPlaylists.Items[2].Item
		if existingItem.ArtworkURL != "https://img/existing" || existingItem.ArtworkColors.BgColor != "aaaaaa" {
			t.Fatalf("pl.u-existing should remain untouched: %+v", existingItem)
		}
		// pl.rp-2026: skipped.
		if got.TopPlaylists.Items[3].Item.ArtworkURL != "" {
			t.Fatalf("pl.rp-2026 should not be enriched: %+v", got.TopPlaylists.Items[3].Item)
		}
		// YearComparison cards (Current=pl.u-blob deduplicated, Prior=pl.u-prior).
		if got.YearComparison == nil || len(got.YearComparison.Cards) != 1 {
			t.Fatalf("unexpected YearComparison: %+v", got.YearComparison)
		}
		card := got.YearComparison.Cards[0]
		if card.Current == nil || card.Current.Item.ArtworkURL != signedBlobURL || card.Current.Item.ArtworkColors.BgColor != "112233" {
			t.Fatalf("unexpected YearComparison Current: %+v", card.Current)
		}
		if card.Prior == nil || card.Prior.Item.ArtworkURL != signedPriorURL || card.Prior.Item.ArtworkColors.BgColor != "223344" {
			t.Fatalf("unexpected YearComparison Prior: %+v", card.Prior)
		}
	})

	t.Run("ReplayViewPage top-playlists falls back to bounded per-ID lookup when batch fails", func(t *testing.T) {
		t.Parallel()
		var (
			batchCalls  atomic.Int32
			inFlight    atomic.Int32
			maxInFlight atomic.Int32
			mu          sync.Mutex
			singleHits  []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/storefronts/jp":
				io.WriteString(w, `{"data":[{"id":"jp","attributes":{"name":"Japan","defaultLanguageTag":"ja-JP","supportedLanguageTags":["ja-JP"]}}]}`)
			case "/v1/me/music-summaries/year-2026/view/top-playlists":
				io.WriteString(w, `{
					"data": [
						{"id":"p1","type":"playlist-period-summaries","attributes":{"playCount":50},"relationships":{"playlist":{"data":[{"id":"pl.u-1","type":"playlists","attributes":{"name":"P1"}}]}} },
						{"id":"p2","type":"playlist-period-summaries","attributes":{"playCount":40},"relationships":{"playlist":{"data":[{"id":"pl.u-2","type":"playlists","attributes":{"name":"P2"}}]}} },
						{"id":"p3","type":"playlist-period-summaries","attributes":{"playCount":30},"relationships":{"playlist":{"data":[{"id":"pl.u-3","type":"playlists","attributes":{"name":"P3"}}]}} },
						{"id":"p4","type":"playlist-period-summaries","attributes":{"playCount":20},"relationships":{"playlist":{"data":[{"id":"pl.u-4","type":"playlists","attributes":{"name":"P4"}}]}} },
						{"id":"p5","type":"playlist-period-summaries","attributes":{"playCount":10},"relationships":{"playlist":{"data":[{"id":"pl.u-5","type":"playlists","attributes":{"name":"P5"}}]}} },
						{"id":"p6","type":"playlist-period-summaries","attributes":{"playCount":5}, "relationships":{"playlist":{"data":[{"id":"pl.u-deleted","type":"playlists","attributes":{"name":"Deleted"}}]}} }
					]
				}`)
			case "/v1/catalog/jp/playlists":
				batchCalls.Add(1)
				// Whole batch rejected because pl.u-deleted no longer exists.
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{"errors":[{"status":"404","title":"Resource Not Found"}]}`)
			default:
				if id, ok := strings.CutPrefix(r.URL.Path, "/v1/catalog/jp/playlists/"); ok {
					cur := inFlight.Add(1)
					for {
						prev := maxInFlight.Load()
						if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
							break
						}
					}
					time.Sleep(15 * time.Millisecond)
					inFlight.Add(-1)

					if r.URL.Query().Get("include") != "library" || r.Header.Get("Media-User-Token") != "mut-token" {
						t.Errorf("unexpected per-ID request: path=%s query=%s token=%q", r.URL.Path, r.URL.RawQuery, r.Header.Get("Media-User-Token"))
					}
					mu.Lock()
					singleHits = append(singleHits, id)
					mu.Unlock()

					if id == "pl.u-deleted" {
						w.WriteHeader(http.StatusNotFound)
						io.WriteString(w, `{"errors":[{"status":"404"}]}`)
						return
					}
					artURL := fmt.Sprintf("https://store-039.blobstore.apple.com/assets/%s/image?X-Amz-Signature=sig-%s", id, id)
					fmt.Fprintf(w, `{"data":[{"id":%q,"relationships":{"library":{"data":[{"attributes":{"artwork":{"url":%q,"bgColor":"102030"}}}]}}}]}`, id, artURL)
					return
				}
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		c := newTestLibraryClient(t, srv.URL)
		view, err := c.ReplayViewPage(t.Context(), "mut-token", "year-2026", "top-playlists", ReplayViewOptions{
			Storefront: "jp",
			Language:   "ja-JP",
		})
		if err != nil {
			t.Fatal(err)
		}
		if batchCalls.Load() != 1 {
			t.Fatalf("expected 1 failed batch call, got %d", batchCalls.Load())
		}
		if maxInFlight.Load() > replayPrivatePlaylistFallbackWorkers {
			t.Fatalf("per-ID fallback concurrency %d exceeded cap %d", maxInFlight.Load(), replayPrivatePlaylistFallbackWorkers)
		}
		if len(singleHits) != 6 {
			t.Fatalf("expected 6 per-ID fallback calls, got %d (%v)", len(singleHits), singleHits)
		}
		if len(view.Items) != 6 {
			t.Fatalf("expected 6 items, got %d", len(view.Items))
		}
		for i := range 5 {
			wantID := fmt.Sprintf("pl.u-%d", i+1)
			wantURL := fmt.Sprintf("https://store-039.blobstore.apple.com/assets/%s/image?X-Amz-Signature=sig-%s", wantID, wantID)
			if view.Items[i].Item.ArtworkURL != wantURL || view.Items[i].Item.ArtworkColors.BgColor != "102030" {
				t.Errorf("item[%d] (%s) = %+v, want URL %q", i, wantID, view.Items[i].Item, wantURL)
			}
		}
		if view.Items[5].Item.ArtworkURL != "" {
			t.Errorf("deleted playlist should retain empty artwork URL, got %q", view.Items[5].Item.ArtworkURL)
		}
	})

	t.Run("partial batch resolves only remaining missing IDs via per-ID fallback and chunks >25 IDs", func(t *testing.T) {
		t.Parallel()
		var (
			mu         sync.Mutex
			batchSizes []int
			singleIDs  []string
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/me/music-summaries/year-2026/view/top-playlists":
				var items []string
				for i := 1; i <= 27; i++ {
					items = append(items, fmt.Sprintf(`{"id":"s%d","type":"playlist-period-summaries","attributes":{"playCount":%d},"relationships":{"playlist":{"data":[{"id":"pl.u-%02d","type":"playlists","attributes":{"name":"Mix %d"}}]}}}`, i, 100-i, i, i))
				}
				fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(items, ","))
			case "/v1/catalog/us/playlists":
				ids := strings.Split(r.URL.Query().Get("ids"), ",")
				mu.Lock()
				batchSizes = append(batchSizes, len(ids))
				mu.Unlock()
				var data []string
				for _, id := range ids {
					// Leave pl.u-03 without library/catalog artwork so only it falls back.
					if id == "pl.u-03" {
						data = append(data, fmt.Sprintf(`{"id":%q,"relationships":{"library":{"data":[]}}}`, id))
						continue
					}
					data = append(data, fmt.Sprintf(`{"id":%q,"relationships":{"library":{"data":[{"attributes":{"artwork":{"url":"https://img/batch/%s"}}}]}}}`, id, id))
				}
				fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(data, ","))
			default:
				if id, ok := strings.CutPrefix(r.URL.Path, "/v1/catalog/us/playlists/"); ok {
					mu.Lock()
					singleIDs = append(singleIDs, id)
					mu.Unlock()
					fmt.Fprintf(w, `{"data":[{"id":%q,"relationships":{"library":{"data":[{"attributes":{"artwork":{"url":"https://img/single/%s"}}}]}}}]}`, id, id)
					return
				}
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		c := newTestLibraryClient(t, srv.URL)
		view, err := c.ReplayViewPage(t.Context(), "mut-token", "year-2026", "top-playlists", ReplayViewOptions{
			Storefront: "us",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(batchSizes, []int{25, 2}) {
			t.Fatalf("batch chunk sizes = %v, want [25 2]", batchSizes)
		}
		if !slices.Equal(singleIDs, []string{"pl.u-03"}) {
			t.Fatalf("single fallback IDs = %v, want [pl.u-03]", singleIDs)
		}
		if view.Items[2].Item.ArtworkURL != "https://img/single/pl.u-03" {
			t.Fatalf("pl.u-03 artwork = %q, want single fallback URL", view.Items[2].Item.ArtworkURL)
		}
		if view.Items[26].Item.ArtworkURL != "https://img/batch/pl.u-27" {
			t.Fatalf("pl.u-27 artwork = %q, want batch URL", view.Items[26].Item.ArtworkURL)
		}
	})

	t.Run("enrichment errors never fail Replay calls and empty storefront skips extra calls", func(t *testing.T) {
		t.Parallel()
		var catalogCalls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.URL.Path == "/v1/me/music-summaries/month-2026-11":
				io.WriteString(w, `{
					"data":[{"id":"month-2026-11","type":"music-summaries"}],
					"resources":{
						"music-summaries":{"month-2026-11":{
							"id":"month-2026-11","type":"music-summaries",
							"attributes":{"period":"month","year":2026,"month":11,"name":"November","listenTimeInMinutes":1200},
							"views":{"top-playlists":{"data":[{"id":"mp1","type":"playlist-period-summaries"}]}}
						}},
						"playlist-period-summaries":{"mp1":{"id":"mp1","type":"playlist-period-summaries","attributes":{"playCount":12},"relationships":{"playlist":{"data":[{"id":"pl.u-err","type":"playlists"}]}}}},
						"playlists":{"pl.u-err":{"id":"pl.u-err","type":"playlists","attributes":{"name":"Err Mix","playlistType":"user-shared"}}}
					}
				}`)
			case strings.HasPrefix(r.URL.Path, "/v1/catalog/"):
				catalogCalls.Add(1)
				w.WriteHeader(http.StatusInternalServerError)
				io.WriteString(w, `{"errors":[{"status":"500"}]}`)
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)

		c := newTestLibraryClient(t, srv.URL)

		// Empty storefront: zero extra network calls.
		mNoSF, err := c.ReplayMonth(t.Context(), "mut-token", 2026, 11, ReplayOptions{})
		if err != nil {
			t.Fatalf("ReplayMonth without storefront failed: %v", err)
		}
		if catalogCalls.Load() != 0 {
			t.Fatalf("expected 0 catalog calls with empty storefront, got %d", catalogCalls.Load())
		}
		if mNoSF.TopPlaylists == nil || len(mNoSF.TopPlaylists.Items) != 1 || mNoSF.TopPlaylists.Items[0].Item.Name != "Err Mix" {
			t.Fatalf("unexpected ReplayMonth without storefront: %+v", mNoSF)
		}

		// Storefront present, catalog returns 500 on batch and per-ID: ReplayMonth still succeeds.
		mErr, err := c.ReplayMonth(t.Context(), "mut-token", 2026, 11, ReplayOptions{Storefront: "us"})
		if err != nil {
			t.Fatalf("ReplayMonth must not fail when enrichment errors, got: %v", err)
		}
		if catalogCalls.Load() != 2 {
			t.Fatalf("expected 1 batch + 1 per-ID attempt on 500, got %d", catalogCalls.Load())
		}
		if mErr.TopPlaylists == nil || len(mErr.TopPlaylists.Items) != 1 || mErr.TopPlaylists.Items[0].Item.ArtworkURL != "" {
			t.Fatalf("unexpected ReplayMonth after failed enrichment: %+v", mErr)
		}
	})
}
