package ampapi

import "testing"

func TestParseURLArtistSubpaths(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name           string
		raw            string
		wantStorefront string
		wantID         string
		wantErr        bool
	}{
		{
			name:           "standard artist with slug",
			raw:            "https://music.apple.com/us/artist/yoasobi/1490256993",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "standard artist trailing slash",
			raw:            "https://music.apple.com/us/artist/yoasobi/1490256993/",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "artist without slug",
			raw:            "https://music.apple.com/us/artist/1490256993",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "see-all with full-albums query",
			raw:            "https://music.apple.com/us/artist/yoasobi/1490256993/see-all?section=full-albums",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "see-all with trailing slash and query",
			raw:            "https://music.apple.com/us/artist/yoasobi/1490256993/see-all/?section=singles#top",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "see-all without slug",
			raw:            "https://music.apple.com/us/artist/1490256993/see-all?section=live-albums",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "see-all without slug trailing slash",
			raw:            "https://music.apple.com/us/artist/1490256993/see-all/",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "see-all with section path segment",
			raw:            "https://music.apple.com/jp/artist/yoasobi/1490256993/see-all/full-albums",
			wantStorefront: "jp",
			wantID:         "1490256993",
		},
		{
			name:           "see-all without slug with section path segment",
			raw:            "https://music.apple.com/jp/artist/1490256993/see-all/music-videos",
			wantStorefront: "jp",
			wantID:         "1490256993",
		},
		{
			name:           "direct singles subpath",
			raw:            "https://music.apple.com/us/artist/yoasobi/1490256993/singles",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "direct live-albums subpath",
			raw:            "https://music.apple.com/us/artist/yoasobi/1490256993/live-albums/",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "direct music-videos subpath",
			raw:            "https://music.apple.com/us/artist/yoasobi/1490256993/music-videos",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "direct subpath without slug",
			raw:            "https://music.apple.com/us/artist/1490256993/singles",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "uppercase SEE-ALL",
			raw:            "https://music.apple.com/US/artist/yoasobi/1490256993/SEE-ALL?section=full-albums",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "numeric artist slug preserves real catalog ID",
			raw:            "https://music.apple.com/us/artist/1975/542640016",
			wantStorefront: "us",
			wantID:         "542640016",
		},
		{
			name:           "numeric artist slug with see-all preserves real catalog ID",
			raw:            "https://music.apple.com/us/artist/1975/542640016/see-all?section=full-albums",
			wantStorefront: "us",
			wantID:         "542640016",
		},
		{
			name:           "artist literally named see-all",
			raw:            "https://music.apple.com/us/artist/see-all/1490256993",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "percent-encoded slash in slug with see-all",
			raw:            "https://music.apple.com/us/artist/ac%2Fdc/5040714/see-all?section=full-albums",
			wantStorefront: "us",
			wantID:         "5040714",
		},
		{
			name:           "percent-encoded artist ID",
			raw:            "https://music.apple.com/us/artist/a/%31%32%33",
			wantStorefront: "us",
			wantID:         "123",
		},
		{
			name:           "prefixed library/collection artist ID ar.1",
			raw:            "https://music.apple.com/us/artist/yoasobi/ar.1",
			wantStorefront: "us",
			wantID:         "ar.1",
		},
		{
			name:           "prefixed artist ID without slug",
			raw:            "https://music.apple.com/us/artist/r.abc123",
			wantStorefront: "us",
			wantID:         "r.abc123",
		},
		{
			name:           "prefixed artist ID with see-all",
			raw:            "https://music.apple.com/us/artist/yoasobi/ar.1/see-all?section=full-albums",
			wantStorefront: "us",
			wantID:         "ar.1",
		},
		{
			name:           "unicode slug with see-all",
			raw:            "https://music.apple.com/jp/artist/%E3%82%88%E3%81%82%E3%81%9D%E3%81%B3/1490256993/see-all?section=full-albums",
			wantStorefront: "jp",
			wantID:         "1490256993",
		},
		{
			name:           "beta and classical hosts supported",
			raw:            "https://beta.music.apple.com/us/artist/yoasobi/1490256993/see-all?section=full-albums",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:           "classical host artist see-all",
			raw:            "https://classical.music.apple.com/us/artist/1490256993/see-all",
			wantStorefront: "us",
			wantID:         "1490256993",
		},
		{
			name:    "missing ID before see-all",
			raw:     "https://music.apple.com/us/artist/yoasobi/see-all?section=full-albums",
			wantErr: true,
		},
		{
			name:    "bare see-all without ID",
			raw:     "https://music.apple.com/us/artist/see-all",
			wantErr: true,
		},
		{
			name:    "non-numeric artist ID",
			raw:     "https://music.apple.com/us/artist/yoasobi/not-an-id",
			wantErr: true,
		},
		{
			name:    "numeric slug with invalid trailing ID rejected",
			raw:     "https://music.apple.com/us/artist/1975/not-an-id",
			wantErr: true,
		},
		{
			name:    "unknown trailing subpath rejected",
			raw:     "https://music.apple.com/us/artist/yoasobi/1490256993/unknown-tab",
			wantErr: true,
		},
		{
			name:    "double slash malformed path rejected",
			raw:     "https://music.apple.com/us/artist/yoasobi//1490256993",
			wantErr: true,
		},
		{
			name:    "too many segments rejected",
			raw:     "https://music.apple.com/us/artist/yoasobi/1490256993/see-all/full-albums/extra",
			wantErr: true,
		},
		{
			name:    "overlong numeric ID rejected",
			raw:     "https://music.apple.com/us/artist/yoasobi/123456789012345678901",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseURL(tc.raw, "song")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseURL(%q) = %+v, want error", tc.raw, got)
				}
				if id := ArtistIDFromURL(tc.raw); id != "" {
					t.Fatalf("ArtistIDFromURL(%q) = %q, want empty", tc.raw, id)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseURL(%q) unexpected error: %v", tc.raw, err)
			}
			if got.Storefront != tc.wantStorefront || got.Type != TypeArtist || got.ID != tc.wantID || got.Raw != tc.raw {
				t.Fatalf("ParseURL(%q) = %+v, want storefront=%q type=%q id=%q", tc.raw, got, tc.wantStorefront, TypeArtist, tc.wantID)
			}
			wantCatalogID := ""
			if IsCatalogID(tc.wantID) {
				wantCatalogID = tc.wantID
			}
			if id := ArtistIDFromURL(tc.raw); id != wantCatalogID {
				t.Fatalf("ArtistIDFromURL(%q) = %q, want %q", tc.raw, id, wantCatalogID)
			}
		})
	}
}

func TestParseURLNonArtistPreserved(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		raw         string
		mode        string
		wantType    URLType
		wantID      string
		wantTrackID string
		wantSF      string
		wantErr     bool
	}{
		{
			name:        "album track song mode",
			raw:         "https://music.apple.com/jp/album/my-album/100?i=200",
			mode:        "song",
			wantType:    TypeSong,
			wantID:      "200",
			wantTrackID: "200",
			wantSF:      "jp",
		},
		{
			name:        "album track album mode",
			raw:         "https://music.apple.com/jp/album/my-album/100?i=200",
			mode:        "album",
			wantType:    TypeAlbum,
			wantID:      "100",
			wantTrackID: "200",
			wantSF:      "jp",
		},
		{
			name:     "playlist id",
			raw:      "https://music.apple.com/us/playlist/todays-hits/pl.f4d106fed2bd41149aaacabb233eb5eb",
			mode:     "",
			wantType: TypePlaylist,
			wantID:   "pl.f4d106fed2bd41149aaacabb233eb5eb",
			wantSF:   "us",
		},
		{
			name:     "station id",
			raw:      "https://music.apple.com/us/station/apple-music-1/ra.978194965",
			mode:     "song",
			wantType: TypeStation,
			wantID:   "ra.978194965",
			wantSF:   "us",
		},
		{
			name:     "music video",
			raw:      "https://music.apple.com/us/music-video/idol/1682032123",
			mode:     "song",
			wantType: TypeVideo,
			wantID:   "1682032123",
			wantSF:   "us",
		},
		{
			name:     "percent-encoded storefront in album URL",
			raw:      "https://music.apple.com/%75s/album/a/123",
			mode:     "song",
			wantType: TypeAlbum,
			wantID:   "123",
			wantSF:   "us",
		},
		{
			name:     "percent-encoded type in song URL",
			raw:      "https://music.apple.com/us/%73ong/a/123",
			mode:     "song",
			wantType: TypeSong,
			wantID:   "123",
			wantSF:   "us",
		},
		{
			name:    "classical music video rejected",
			raw:     "https://classical.music.apple.com/us/music-video/foo/123",
			mode:    "song",
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := ParseURL(tc.raw, tc.mode)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseURL(%q) = %+v, want error", tc.raw, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseURL(%q) error = %v", tc.raw, err)
			}
			if got.Storefront != tc.wantSF || got.Type != tc.wantType || got.ID != tc.wantID || got.TrackID != tc.wantTrackID {
				t.Fatalf("ParseURL(%q) = %+v, want sf=%q type=%q id=%q track=%q", tc.raw, got, tc.wantSF, tc.wantType, tc.wantID, tc.wantTrackID)
			}
		})
	}
}
