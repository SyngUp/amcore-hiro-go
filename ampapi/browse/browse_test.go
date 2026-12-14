package browse

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/SyngUp/amcore-hiro-go/ampapi"
)

func newTestBrowseClient(t *testing.T, baseURL string) *Client {
	t.Helper()
	api := ampapi.NewClient(ampapi.Config{
		APIBase:           baseURL,
		AllowInsecureHTTP: true,
		RequestsPerSecond: 200,
		RequestBurst:      200,
		DeveloperTokenProvider: func(context.Context, bool) (string, time.Time, error) {
			return "dev-token", time.Now().Add(time.Hour), nil
		},
	})
	return New(api)
}

func TestParseStoreLink(t *testing.T) {
	cases := []struct {
		raw  string
		kind StoreTargetKind
		id   string
		gen  string
		ok   bool
	}{
		{"https://itunes.apple.com/WebObjects/MZStore.woa/wa/viewGrouping?id=130", TargetGrouping, "130", "", true},
		{"https://itunes.apple.com/WebObjects/MZStore.woa/wa/viewRoom?fcId=991", TargetRoom, "991", "", true},
		{"https://itunes.apple.com/WebObjects/MZStore.woa/wa/viewMultiRoom?fcId=882", TargetMultiRoom, "882", "", true},
		{"https://itunes.apple.com/WebObjects/MZStore.woa/wa/viewTop?genreId=34", TargetCharts, "", "", true},
		{"https://itunes.apple.com/WebObjects/MZStore.woa/wa/viewTop?genreId=14", TargetCharts, "", "14", true},
		{"https://itunes.apple.com/WebObjects/MZStore.woa/wa/viewCurator?id=777", TargetCurator, "777", "", true},
		{"https://music.apple.com/us/room/661", TargetRoom, "661", "", true},
		{"https://music.apple.com/us/multi-room/featured/662", TargetMultiRoom, "662", "", true},
		{"https://music.apple.com/us/curator/apple-music-pop/663", TargetCurator, "663", "", true},
		{"https://music.apple.com/us/grouping/664", TargetGrouping, "664", "", true},
		{"https://example.com/unrelated", "", "", "", false},
	}
	for _, tc := range cases {
		got, ok := ParseStoreLink(tc.raw)
		if ok != tc.ok || got.Kind != tc.kind || got.ID != tc.id || got.GenreID != tc.gen {
			t.Fatalf("ParseStoreLink(%q) = (%+v, %v), want (%v, %q, %q, %v)", tc.raw, got, ok, tc.kind, tc.id, tc.gen, tc.ok)
		}
	}
}

func TestSearchChartsAndListenNow(t *testing.T) {
	var seenTZ string
	var searchAttempts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/catalog/us/search":
			searchAttempts++
			if r.Header.Get("Media-User-Token") != "" {
				// Simulate expired user token -> must degrade to anonymous search!
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte(`{
				"meta":{"results":{"order":["top","song"]}},
				"results":{
					"top":{"name":"Top Results","data":[{"id":"10","type":"songs"}]},
					"song":{"name":"Songs","next":"/v1/catalog/us/search?term=test&offset=21","data":[{"id":"10","type":"songs"}]}
				},
				"resources":{
					"songs":{"10":{"id":"10","type":"songs","attributes":{"name":"Hello","artistName":"Adele"}}}
				}
			}`))
		case "/v1/catalog/us/search/suggestions":
			_, _ = w.Write([]byte(`{"results":{"suggestions":[{"displayTerm":"taylor swift","searchTerm":"taylor"}]}}`))
		case "/v1/recommendations/us":
			_, _ = w.Write([]byte(`{"data":[{"id":"rec-land","type":"personal-recommendation"}],"resources":{"personal-recommendation":{"rec-land":{"id":"rec-land","type":"personal-recommendation","attributes":{"title":{"stringForDisplay":"Browse Categories"},"display":{"kind":"MusicNamedBrickShelf"}},"relationships":{"contents":{"data":[{"id":"ed1","type":"editorial-items"}]}}}},"editorial-items":{"ed1":{"id":"ed1","type":"editorial-items","attributes":{"name":"Pop","link":{"url":"https://music.apple.com/us/grouping/14"}}}}}}`))
		case "/v1/catalog/us/charts":
			_, _ = w.Write([]byte(`{
				"meta":{"results":{"order":["most-played:songs","city-top:cityCharts"]}},
				"results":{
					"songs":[{"chart":"most-played","name":"Top Songs","href":"/v1/catalog/us/charts?chart=most-played&types=songs","data":[{"id":"s1","type":"songs"}]}],
					"cityCharts":[{"chart":"city-top","name":"City Charts","data":[{"id":"pl.city","type":"playlists"}]}],
					"dailyGlobalTopCharts":[{"chart":"daily-global","name":"Daily Top 100","data":[{"id":"pl.global","type":"playlists"}]}]
				},
				"resources":{
					"songs":{"s1":{"id":"s1","type":"songs","attributes":{"name":"Hit 1"}}},
					"playlists":{
						"pl.city":{"id":"pl.city","type":"playlists","attributes":{"name":"Top 25 Tokyo"}},
						"pl.global":{"id":"pl.global","type":"playlists","attributes":{"name":"Top 100 Global"}}
					}
				}
			}`))
		case "/v1/me/recommendations":
			seenTZ = r.URL.Query().Get("timezone")
			_, _ = w.Write([]byte(`{
				"data":[
					{"id":"rec-social","type":"personal-recommendation"},
					{"id":"rec-upsell","type":"personal-recommendation"},
					{"id":"rec-morelike","type":"personal-recommendation"}
				],
				"resources":{
					"personal-recommendation":{
						"rec-social":{"id":"rec-social","type":"personal-recommendation","attributes":{"display":{"kind":"MusicSocialCardShelf"}},"relationships":{"contents":{"data":[{"id":"a1","type":"albums"}]}}},
						"rec-upsell":{"id":"rec-upsell","type":"personal-recommendation","attributes":{"display":{"kind":"MusicUpsellShelf"}},"relationships":{"contents":{"data":[{"id":"a1","type":"albums"}]}}},
						"rec-morelike":{"id":"rec-morelike","type":"personal-recommendation","attributes":{"title":{"stringForDisplay":"More Like Album X"},"titleWithoutName":{"stringForDisplay":"More Like"},"hasSeeAll":true,"display":{"kind":"MusicCoverShelf"}},"relationships":{"primary-content":{"data":[{"id":"seed1","type":"albums"}]},"contents":{"data":[{"id":"a1","type":"albums","meta":{"reason":{"stringForDisplay":"Because you listen to Indie"}}}]}}}
					},
					"albums":{
						"seed1":{"id":"seed1","type":"albums","attributes":{"name":"Album X"}},
						"a1":{"id":"a1","type":"albums","attributes":{"name":"Album Y"}}
					}
				}
			}`))
		case "/v1/me/recommendations/rec-morelike/view/see-all":
			_, _ = w.Write([]byte(`{"data":[{"id":"rec-morelike","type":"personal-recommendation"}],"resources":{"personal-recommendation":{"rec-morelike":{"id":"rec-morelike","type":"personal-recommendation","attributes":{"title":{"stringForDisplay":"More Like Album X"}},"relationships":{"contents":{"data":[{"id":"a1","type":"albums"}]}}}},"albums":{"a1":{"id":"a1","type":"albums","attributes":{"name":"Album Y"}}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestBrowseClient(t, srv.URL)

	// Search degrades gracefully from 403 user token to anonymous search.
	sr, err := c.Search(context.Background(), "us", "hello", SearchOptions{ServerBubbles: true, MediaUserToken: "expired-mut"})
	if err != nil || searchAttempts != 2 || len(sr.Groups) != 2 || sr.NextOffset["song"] != 21 {
		t.Fatalf("Search = %+v, attempts=%d err=%v", sr, searchAttempts, err)
	}
	sugg, err := c.SearchSuggestions(context.Background(), "us", "tay", SearchOptions{})
	if err != nil || len(sugg) != 1 || sugg[0] != "taylor swift" {
		t.Fatalf("SearchSuggestions = %v, %v", sugg, err)
	}
	land, err := c.SearchLanding(context.Background(), "us", SearchOptions{})
	if err != nil || len(land.Sections) != 1 || land.Sections[0].Items[0].Target == nil || land.Sections[0].Items[0].Target.Kind != TargetGrouping {
		t.Fatalf("SearchLanding = %+v, %v", land, err)
	}

	// Charts orders by meta.results.order first, then appends remaining groups (dailyGlobalTopCharts).
	ch, err := c.Charts(context.Background(), "us", ChartsOptions{})
	if err != nil || len(ch.Sections) != 3 || ch.Sections[0].Title != "Top Songs" || ch.Sections[1].Title != "City Charts" || ch.Sections[2].Title != "Daily Top 100" {
		t.Fatalf("Charts = %+v, %v", ch, err)
	}

	// ListenNow sends timezone, suppresses social/upsell shelves, extracts Seed/Kicker/Reason.
	ln, err := c.ListenNow(context.Background(), "mut", ListenNowOptions{})
	if err != nil || seenTZ == "" || len(ln.Sections) != 1 {
		t.Fatalf("ListenNow = %+v, tz=%q err=%v", ln, seenTZ, err)
	}
	sec := ln.Sections[0]
	if sec.Seed == nil || sec.Seed.ID != "seed1" || sec.Kicker != "More Like" || sec.Items[0].Badge != "Because you listen to Indie" || sec.MoreTarget == nil || sec.MoreTarget.Kind != TargetRecommendation {
		t.Fatalf("ListenNow section = %+v", sec)
	}
	seeAll, err := c.RecommendationSeeAll(context.Background(), "mut", "rec-morelike", ListenNowOptions{Timezone: "+08:00"})
	if err != nil || len(seeAll.Sections) != 1 || len(seeAll.Sections[0].Items) != 1 {
		t.Fatalf("RecommendationSeeAll = %+v, %v", seeAll, err)
	}
}

func TestEditorialTreeAndCuratorFallback(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/editorial/us/groupings":
			_, _ = w.Write([]byte(`{
				"data":[{"id":"g1","type":"groupings"}],
				"resources":{
					"groupings":{"g1":{"id":"g1","type":"groupings","attributes":{"name":"New"},"relationships":{"tabs":{"data":[{"id":"tab1","type":"editorial-elements"}]}}}},
					"editorial-elements":{
						"tab1":{"id":"tab1","type":"editorial-elements","attributes":{"editorialElementKind":"382"},"relationships":{"children":{"data":[
							{"id":"hl","type":"editorial-elements"},
							{"id":"sw","type":"editorial-elements"},
							{"id":"tsw","type":"editorial-elements"},
							{"id":"ll","type":"editorial-elements"},
							{"id":"para","type":"editorial-elements"},
							{"id":"live","type":"editorial-elements"},
							{"id":"rr","type":"editorial-elements"}
						]}}},
						"hl":{"id":"hl","type":"editorial-elements","attributes":{"editorialElementKind":"316","name":"Featured"},"relationships":{"children":{"data":[{"id":"h1","type":"editorial-elements"}]}}},
						"h1":{"id":"h1","type":"editorial-elements","attributes":{"editorialElementKind":"317","designBadge":"NEW ALBUM","designTag":"Out now"},"relationships":{"contents":{"data":[{"id":"a1","type":"albums"}]}}},
						"sw":{"id":"sw","type":"editorial-elements","attributes":{"editorialElementKind":"326","name":"Hot Albums"},"relationships":{"contents":{"data":[{"id":"a1","type":"albums"}]},"room":{"data":[{"id":"rm1","type":"rooms"}]}}},
						"tsw":{"id":"tsw","type":"editorial-elements","attributes":{"editorialElementKind":"327","name":"Hot Tracks"},"relationships":{"contents":{"data":[{"id":"s1","type":"songs"}]}}},
						"ll":{"id":"ll","type":"editorial-elements","attributes":{"editorialElementKind":"391","name":"Explore","links":[{"label":"Charts","url":"https://itunes.apple.com/WebObjects/MZStore.woa/wa/viewTop?genreId=34"}]}},
						"para":{"id":"para","type":"editorial-elements","attributes":{"editorialElementKind":"404","name":"Editor Note","description":"Hello<br/>World"}},
						"live":{"id":"live","type":"editorial-elements","attributes":{"editorialElementKind":"488","name":"Live Radio"},"relationships":{"children":{"data":[{"id":"live1","type":"editorial-elements"}]}}},
						"live1":{"id":"live1","type":"editorial-elements","attributes":{"editorialElementKind":"489"},"relationships":{"contents":{"data":[{"id":"st1","type":"stations"}]}}},
						"rr":{"id":"rr","type":"editorial-elements","attributes":{"editorialElementKind":"332"}}
					},
					"albums":{"a1":{"id":"a1","type":"albums","attributes":{"name":"Album 1"}}},
					"songs":{"s1":{"id":"s1","type":"songs","attributes":{"name":"Song 1"}}},
					"stations":{"st1":{"id":"st1","type":"stations","attributes":{"name":"Apple Music 1","isLive":true}}}
				}
			}`))
		case "/v1/editorial/us/multirooms/m1":
			_, _ = w.Write([]byte(`{"data":[{"id":"m1","type":"multirooms"}],"resources":{"multirooms":{"m1":{"id":"m1","type":"multirooms","attributes":{"title":"Feature","uber":{"masterArt":{"url":"https://img/uber.jpg","bgColor":"000000"},"titleTextColor":"ffffff"}},"relationships":{"children":{"data":[{"id":"p1","type":"editorial-elements"}]}}}},"editorial-elements":{"p1":{"id":"p1","type":"editorial-elements","attributes":{"editorialElementKind":"404","description":"Feature body"}}}}}`))
		case "/v1/catalog/us":
			if r.URL.Query().Get("ids[apple-curators]") != "" {
				// Empty -> forces fallback to ids[curators]
				_, _ = w.Write([]byte(`{"data":[]}`))
				return
			}
			_, _ = w.Write([]byte(`{"data":[{"id":"c9","type":"curators"}],"resources":{"curators":{"c9":{"id":"c9","type":"curators","attributes":{"name":"Indie Curator"},"relationships":{"playlists":{"data":[{"id":"pl.9","type":"playlists"}]}}}},"playlists":{"pl.9":{"id":"pl.9","type":"playlists","attributes":{"name":"Curator Mix"}}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestBrowseClient(t, srv.URL)
	g, err := c.Grouping(context.Background(), "us", "music", EditorialOptions{Subscriber: true})
	if err != nil || len(g.Sections) != 6 {
		t.Fatalf("Grouping sections=%d err=%v", len(g.Sections), err)
	}
	if g.Sections[0].Style != ShelfHero || g.Sections[0].Items[0].Badge != "NEW ALBUM" {
		t.Fatalf("hero section = %+v", g.Sections[0])
	}
	if g.Sections[1].MoreTarget == nil || g.Sections[1].MoreTarget.Kind != TargetRoom || g.Sections[1].MoreTarget.ID != "rm1" {
		t.Fatalf("swoosh room target = %+v", g.Sections[1])
	}
	if g.Sections[2].Style != ShelfTracks || g.Sections[3].Style != ShelfLinks || g.Sections[4].Subtitle != "Hello\nWorld" || g.Sections[5].Style != ShelfLive {
		t.Fatalf("editorial sections = %+v", g.Sections)
	}

	mr, err := c.MultiRoom(context.Background(), "us", "m1", EditorialOptions{})
	if err != nil || mr.WideURL != "https://img/uber.jpg" || mr.Colors.TextColor1 != "ffffff" {
		t.Fatalf("MultiRoom = %+v, %v", mr, err)
	}

	cur, err := c.Curator(context.Background(), "us", "c9", EditorialOptions{})
	if err != nil || cur.Title != "Indie Curator" || len(cur.Sections) != 1 || cur.Sections[0].Items[0].ID != "pl.9" {
		t.Fatalf("Curator fallback = %+v, %v", cur, err)
	}
}

func TestRichAlbumArtistLabelAndPlaylist(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/catalog/us/albums/100":
			_, _ = w.Write([]byte(`{
				"data":[{"id":"100","type":"albums"}],
				"resources":{
					"albums":{
						"100":{
							"id":"100","type":"albums",
							"attributes":{"name":"1989","artistName":"Taylor Swift","trackCount":3,"recordLabel":"Big Machine"},
							"relationships":{
								"tracks":{"data":[
									{"id":"t1","type":"songs","meta":{"popularity":1.0}},
									{"id":"t2","type":"songs","meta":{"popularity":0.86}},
									{"id":"t3","type":"songs","meta":{"popularity":0.40}}
								]},
								"record-labels":{"data":[{"id":"rl1","type":"record-labels"}]}
							},
							"views":{
								"more-by-artist":{"attributes":{"title":"More By Artist"},"data":[{"id":"101","type":"albums"}],"next":"/v1/catalog/us/albums/100/view/more-by-artist?offset=1"}
							}
						},
						"101":{"id":"101","type":"albums","attributes":{"name":"Red"}}
					},
					"songs":{
						"t1":{"id":"t1","type":"songs","attributes":{"name":"Blank Space"}},
						"t2":{"id":"t2","type":"songs","attributes":{"name":"Style"}},
						"t3":{"id":"t3","type":"songs","attributes":{"name":"Deep Cut"}}
					},
					"record-labels":{"rl1":{"id":"rl1","type":"record-labels","attributes":{"name":"Localized Label"}}}
				}
			}`))
		case "/v1/me/library/albums/l.partial":
			// Missing relationships.catalog -> must recover catalog album 100 via song t1!
			_, _ = w.Write([]byte(`{"data":[{"id":"l.partial","type":"library-albums","attributes":{"name":"1989 (My Copy)","trackCount":1},"relationships":{"tracks":{"data":[{"id":"i.1","type":"library-songs","attributes":{"name":"Blank Space","playParams":{"id":"i.1","catalogId":1001}}}]}}}]}`))
		case "/v1/me/library/albums/l.partial/tracks":
			_, _ = w.Write([]byte(`{"data":[{"id":"i.1","type":"library-songs","attributes":{"name":"Blank Space","playParams":{"id":"i.1","catalogId":1001}}}]}`))
		case "/v1/catalog/us/songs/1001":
			_, _ = w.Write([]byte(`{"data":[{"id":"1001","type":"songs","relationships":{"albums":{"data":[{"id":"100","type":"albums"}]}}}]}`))
		case "/v1/catalog/us/artists/55":
			_, _ = w.Write([]byte(`{
				"data":[{"id":"55","type":"artists"}],
				"resources":{
					"artists":{"55":{"id":"55","type":"artists","attributes":{"name":"LiSA","artistBio":"Rock<br/>Vocalist","origin":"Japan"},"views":{
						"canvas":{"data":[{"id":"grp","type":"canvas-shelves-group"}]},
						"top-songs":{"data":[{"id":"t1","type":"songs"}]}
					}}},
					"canvas-shelves-group":{"grp":{"id":"grp","type":"canvas-shelves-group","relationships":{"children":{"data":[
						{"id":"s.marker.Albums","type":"canvas-shelves-collection"},
						{"id":"s.concerts","type":"canvas-shelves-collection"}
					]}}}},
					"canvas-shelves-collection":{
						"s.marker.Albums":{"id":"s.marker.Albums","type":"canvas-shelves-collection","attributes":{"title":"Albums","display":{"style":"square-lockup"}},"relationships":{"contents":{"data":[{"id":"100","type":"albums"}]}}},
						"s.concerts":{"id":"s.concerts","type":"canvas-shelves-collection","attributes":{"title":"Concerts","display":{"style":"calendar-event-lockup"}},"relationships":{"contents":{"data":[{"id":"100","type":"albums"}]}}}
					},
					"albums":{"100":{"id":"100","type":"albums","attributes":{"name":"LEO-NiNE"}}},
					"songs":{"t1":{"id":"t1","type":"songs","attributes":{"name":"Gurenge"}}}
				}
			}`))
		case "/v1/catalog/us/record-labels/rl1":
			_, _ = w.Write([]byte(`{"data":[{"id":"rl1","type":"record-labels"}],"resources":{"record-labels":{"rl1":{"id":"rl1","type":"record-labels","attributes":{"name":"Localized Label","editorialArtwork":{"bannerUber":{"url":"https://img/rl.jpg"}}},"views":{"top-releases":{"attributes":{"title":"Top Releases"},"data":[{"id":"100","type":"albums"}]}}}},"albums":{"100":{"id":"100","type":"albums","attributes":{"name":"1989"}}}}}`))
		case "/v1/catalog/us/playlists/pl.10":
			_, _ = w.Write([]byte(`{"data":[{"id":"pl.10","type":"playlists"}],"resources":{"playlists":{"pl.10":{"id":"pl.10","type":"playlists","attributes":{"name":"Today's Hits","curatorName":"Apple Music"},"relationships":{"tracks":{"data":[{"id":"t1","type":"songs"}]},"curator":{"data":[{"id":"c1","type":"apple-curators"}]}},"views":{"featured-artists":{"attributes":{"title":"Featured Artists"},"data":[{"id":"55","type":"artists"}]}}}},"songs":{"t1":{"id":"t1","type":"songs","attributes":{"name":"Hit"}}},"artists":{"55":{"id":"55","type":"artists","attributes":{"name":"LiSA"}}},"apple-curators":{"c1":{"id":"c1","type":"apple-curators","attributes":{"name":"Apple Music"}}}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestBrowseClient(t, srv.URL)

	// Catalog RichAlbum: popularity threshold >=0.7 && >=most*0.85, localized record-label, view section.
	alb, err := c.RichAlbum(context.Background(), "us", "100", DetailOptions{})
	if err != nil || alb.RecordLabel != "Localized Label" || alb.RecordLabelID != "rl1" || len(alb.Tracks) != 3 {
		t.Fatalf("RichAlbum(catalog) = %+v, %v", alb, err)
	}
	if !alb.Tracks[0].Popular || !alb.Tracks[1].Popular || alb.Tracks[2].Popular {
		t.Fatalf("popularity badges wrong: %v, %v, %v", alb.Tracks[0].Popular, alb.Tracks[1].Popular, alb.Tracks[2].Popular)
	}
	if len(alb.Sections) != 1 || alb.Sections[0].MoreTarget == nil || alb.Sections[0].MoreTarget.View != "more-by-artist" {
		t.Fatalf("album sections = %+v", alb.Sections)
	}

	// Library RichAlbum missing relationships.catalog recovers catalog album 100 + sets CompleteAlbumID!
	libAlb, err := c.RichAlbum(context.Background(), "us", "l.partial", DetailOptions{MediaUserToken: "mut"})
	if err != nil || libAlb.Album.CatalogID != "100" || libAlb.CompleteAlbumID != "100" || libAlb.RecordLabel != "Localized Label" || len(libAlb.Sections) != 1 {
		t.Fatalf("RichAlbum(library fallback) = %+v, %v", libAlb, err)
	}

	// RichArtist filters calendar-event-lockup and maps .marker.Albums -> full-albums.
	art, err := c.RichArtist(context.Background(), "us", "55", DetailOptions{})
	if err != nil || art.Bio != "Rock\nVocalist" || len(art.TopSongs) != 1 || len(art.Sections) != 1 {
		t.Fatalf("RichArtist = %+v, %v", art, err)
	}
	if art.Sections[0].MoreTarget == nil || art.Sections[0].MoreTarget.Kind != TargetArtistView || art.Sections[0].MoreTarget.View != "full-albums" {
		t.Fatalf("artist marker target = %+v", art.Sections[0].MoreTarget)
	}

	// MatchArtistByName prefers exact case ("LiSA" over "LISA").
	cands := []*ampapi.Resource{
		{ID: "1", Attributes: &ampapi.Attributes{Name: "LISA"}},
		{ID: "2", Attributes: &ampapi.Attributes{Name: "LiSA"}},
	}
	if matched := MatchArtistByName(cands, "LiSA"); matched == nil || matched.ID != "2" {
		t.Fatalf("MatchArtistByName = %+v, want ID 2", matched)
	}

	// RecordLabel.
	rl, err := c.RecordLabel(context.Background(), "us", "rl1", DetailOptions{})
	if err != nil || rl.WideURL != "https://img/rl.jpg" || len(rl.Sections) != 1 {
		t.Fatalf("RecordLabel = %+v, %v", rl, err)
	}

	// RichPlaylist.
	pl, err := c.RichPlaylist(context.Background(), "us", "pl.10", DetailOptions{})
	if err != nil || pl.CuratorID != "c1" || len(pl.Tracks) != 1 || len(pl.Sections) != 1 || !strings.EqualFold(pl.Sections[0].Title, "Featured Artists") {
		t.Fatalf("RichPlaylist = %+v, %v", pl, err)
	}
}

func TestBrowseSongEnhancedHLSAndLibraryCatalogInheritance(t *testing.T) {
	const hlsURL = "https://aod-ssl.itunes.apple.com/itunes-assets/HLSMusic/v4/test/master.m3u8"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/catalog/us/albums/200":
			_, _ = w.Write([]byte(`{
				"data":[{"id":"200","type":"albums"}],
				"resources":{
					"albums":{"200":{"id":"200","type":"albums","attributes":{"name":"Test"},"relationships":{"tracks":{"data":[{"id":"s1","type":"songs"}]}}}},
					"songs":{"s1":{"id":"s1","type":"songs","attributes":{"name":"Track 1","audioTraits":["lossless"],"extendedAssetUrls":{"enhancedHls":"` + hlsURL + `"}}}}
				}
			}`))
		case "/v1/me/library/albums/l.200":
			_, _ = w.Write([]byte(`{
				"data":[{
					"id":"l.200","type":"library-albums",
					"attributes":{"name":"Lib Test","trackCount":1},
					"relationships":{
						"tracks":{"data":[{
							"id":"i.1","type":"library-songs",
							"attributes":{"name":"Track 1","playParams":{"id":"i.1","catalogId":"s1"}},
							"relationships":{"catalog":{"data":[{"id":"s1","type":"songs","attributes":{"name":"Track 1","audioTraits":["lossless","hi-res-lossless"],"extendedAssetUrls":{"enhancedHls":"` + hlsURL + `"}}}]}}
						}]}
					}
				}]
			}`))
		case "/v1/me/library/albums/l.200/tracks":
			_, _ = w.Write([]byte(`{
				"data":[{
					"id":"i.1","type":"library-songs",
					"attributes":{"name":"Track 1","playParams":{"id":"i.1","catalogId":"s1"}},
					"relationships":{"catalog":{"data":[{"id":"s1","type":"songs","attributes":{"name":"Track 1","audioTraits":["lossless","hi-res-lossless"],"extendedAssetUrls":{"enhancedHls":"` + hlsURL + `"}}}]}}
				}]
			}`))
		case "/v1/catalog/us/songs/s1":
			_, _ = w.Write([]byte(`{"data":[{"id":"s1","type":"songs"}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := newTestBrowseClient(t, srv.URL)
	alb, err := c.RichAlbum(context.Background(), "us", "200", DetailOptions{})
	if err != nil || len(alb.Tracks) != 1 || alb.Tracks[0].EnhancedHLS != hlsURL {
		t.Fatalf("catalog EnhancedHLS = %+v, %v", alb, err)
	}
	lib, err := c.RichAlbum(context.Background(), "us", "l.200", DetailOptions{MediaUserToken: "mut"})
	if err != nil || len(lib.Tracks) != 1 || lib.Tracks[0].EnhancedHLS != hlsURL || len(lib.Tracks[0].AudioTraits) != 2 {
		t.Fatalf("library inherited EnhancedHLS/traits = %+v, %v", lib.Tracks, err)
	}
}
