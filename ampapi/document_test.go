package ampapi

import "testing"

func TestResolveSongID(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		res  *Resource
		want string
	}{
		{
			name: "nil resource",
			res:  nil,
			want: "",
		},
		{
			name: "library-music-videos with catalog globalId",
			res: &Resource{
				ID:   "v.1234567",
				Type: "library-music-videos",
				Attributes: &Attributes{
					PlayParams: &PlayParams{
						ID:       "v.1234567",
						Kind:     "musicVideo",
						GlobalID: "1579611772",
					},
				},
			},
			want: "1579611772",
		},
		{
			name: "library-music-videos with relationships.catalog music-videos",
			res: &Resource{
				ID:   "v.1234567",
				Type: "library-music-videos",
				Relationships: map[string]*Relationship{
					"catalog": {
						Data: []*Resource{
							{ID: "1579611772", Type: "music-videos"},
						},
					},
				},
			},
			want: "1579611772",
		},
		{
			name: "library-music-videos ignores non-music-videos catalog ref",
			res: &Resource{
				ID:   "v.1234567",
				Type: "library-music-videos",
				Relationships: map[string]*Relationship{
					"catalog": {
						Data: []*Resource{
							{ID: "1579611772", Type: "songs"},
						},
					},
				},
			},
			want: "v.1234567",
		},
		{
			name: "library-music-videos ignores non-catalog globalId and falls back to catalog relationship",
			res: &Resource{
				ID:   "v.1234567",
				Type: "library-music-videos",
				Attributes: &Attributes{
					PlayParams: &PlayParams{
						ID:       "v.1234567",
						GlobalID: "v.notcatalog",
					},
				},
				Relationships: map[string]*Relationship{
					"catalog": {
						Data: []*Resource{
							{ID: "1579611772", Type: "music-videos"},
						},
					},
				},
			},
			want: "1579611772",
		},
		{
			name: "library-songs with catalogId",
			res: &Resource{
				ID:   "i.song1",
				Type: "library-songs",
				Attributes: &Attributes{
					PlayParams: &PlayParams{
						ID:        "i.song1",
						CatalogID: "1440721398",
					},
				},
			},
			want: "1440721398",
		},
		{
			name: "library-songs with catalog globalId",
			res: &Resource{
				ID:   "i.song2",
				Type: "library-songs",
				Attributes: &Attributes{
					PlayParams: &PlayParams{
						ID:       "i.song2",
						GlobalID: "1440736288",
					},
				},
			},
			want: "1440736288",
		},
		{
			name: "library-songs with numeric reportingId",
			res: &Resource{
				ID:   "i.song3",
				Type: "library-songs",
				Attributes: &Attributes{
					PlayParams: &PlayParams{
						ID:          "i.song3",
						ReportingID: "1555813962",
					},
				},
			},
			want: "1555813962",
		},
		{
			name: "library-songs with relationships.catalog songs",
			res: &Resource{
				ID:   "i.song4",
				Type: "library-songs",
				Relationships: map[string]*Relationship{
					"catalog": {
						Data: []*Resource{
							{ID: "1783644604", Type: "songs"},
						},
					},
				},
			},
			want: "1783644604",
		},
		{
			name: "library-songs ignores music-videos catalog ref",
			res: &Resource{
				ID:   "i.song5",
				Type: "library-songs",
				Relationships: map[string]*Relationship{
					"catalog": {
						Data: []*Resource{
							{ID: "1579611772", Type: "music-videos"},
						},
					},
				},
			},
			want: "i.song5",
		},
		{
			name: "uploaded library-songs falls back to res.ID",
			res: &Resource{
				ID:   "i.upload1",
				Type: "library-songs",
				Attributes: &Attributes{
					PlayParams: &PlayParams{
						ID:   "i.upload1",
						Kind: "song",
					},
				},
			},
			want: "i.upload1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := ResolveSongID(tc.res); got != tc.want {
				t.Fatalf("ResolveSongID() = %q, want %q", got, tc.want)
			}
		})
	}
}
