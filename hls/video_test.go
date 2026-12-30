package hls

import "testing"

func TestVideoVariantVideoCodec(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		codecs string
		want   string
	}{
		{name: "avc1 with audio", codecs: "avc1.640028,mp4a.40.2", want: "avc1.640028"},
		{name: "audio before avc3", codecs: "mp4a.40.2, avc3.640028", want: "avc3.640028"},
		{name: "hvc1", codecs: "hvc1.2.4.L150.B0,ec-3", want: "hvc1.2.4.L150.B0"},
		{name: "hev1", codecs: "hev1.1.6.L120.90,ac-3", want: "hev1.1.6.L120.90"},
		{name: "dvh1", codecs: "dvh1.05.06,ec-3", want: "dvh1.05.06"},
		{name: "dvhe", codecs: "dvhe.05.07,mp4a.40.2", want: "dvhe.05.07"},
		{name: "exact family bare tokens", codecs: "alac, hvc1", want: "hvc1"},
		{name: "mixed case and whitespace", codecs: "  ,  AVC1.64001F , HVC1.2.4.L150.B0 ", want: "AVC1.64001F"},
		{name: "audio only", codecs: "mp4a.40.2,ec-3", want: ""},
		{name: "prefix near-miss rejected", codecs: "avc10.1,hvc1x.2,xavc1.640028,dvh12.01", want: ""},
		{name: "empty", codecs: "", want: ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := VideoVariant{Codecs: tc.codecs}
			if got := v.VideoCodec(); got != tc.want {
				t.Fatalf("VideoVariant{Codecs: %q}.VideoCodec() = %q, want %q", tc.codecs, got, tc.want)
			}
		})
	}
}

func TestMasterPlaylistAudioCodecForGroup(t *testing.T) {
	t.Parallel()

	var nilMaster *MasterPlaylist
	if got := nilMaster.AudioCodecForGroup("audio-aac"); got != "" {
		t.Fatalf("nil MasterPlaylist.AudioCodecForGroup = %q, want empty", got)
	}

	master := &MasterPlaylist{
		Variants: []VideoVariant{
			{Audio: "audio-aac", Codecs: "avc1.640028, mp4a.40.2"},
			{Audio: "audio-atmos", Codecs: "hvc1.2.4.L150.B0, ec-3"},
			{Audio: "audio-atmos-dot", Codecs: "dvh1.05.06, ec-3.joc"},
			{Audio: "audio-ecplus", Codecs: "hvc1.2.4.L150.B0, ec+3"},
			{Audio: "audio-ecplus-dot", Codecs: "hvc1.2.4.L150.B0, ec+3.1"},
			{Audio: "audio-ac3", Codecs: "avc1.640028, ac-3"},
			{Audio: "audio-ac3-dot", Codecs: "avc1.640028, ac-3.1"},
			{Audio: "audio-alac", Codecs: "alac"},
			{Audio: "audio-flac", Codecs: "flac"},
			{Audio: "audio-mixed", Codecs: "  AVC1.640028 ,  MP4A.40.5  "},
			{Audio: "audio-alac-upper", Codecs: "  ALAC  "},
			{Audio: "audio-flac-mixed", Codecs: " fLaC "},
			{Audio: "audio-fallback-second", Codecs: "avc1.640028"},
			{Audio: "audio-fallback-second", Codecs: "avc1.640028, ec+3"},
			{Audio: "audio-unknown", Codecs: "avc1.640028, opus, ec-30, ac-30, alac2, flac2"},
		},
	}

	cases := []struct {
		group string
		want  string
	}{
		{group: "audio-aac", want: "mp4a.40.2"},
		{group: "audio-atmos", want: "ec-3"},
		{group: "audio-atmos-dot", want: "ec-3.joc"},
		{group: "audio-ecplus", want: "ec+3"},
		{group: "audio-ecplus-dot", want: "ec+3.1"},
		{group: "audio-ac3", want: "ac-3"},
		{group: "audio-ac3-dot", want: "ac-3.1"},
		{group: "audio-alac", want: "alac"},
		{group: "audio-flac", want: "flac"},
		{group: "audio-mixed", want: "MP4A.40.5"},
		{group: "audio-alac-upper", want: "ALAC"},
		{group: "audio-flac-mixed", want: "fLaC"},
		{group: "audio-fallback-second", want: "ec+3"},
		{group: "audio-unknown", want: ""},
		{group: "nonexistent-group", want: ""},
		{group: "", want: ""},
	}

	for _, tc := range cases {
		t.Run("group="+tc.group, func(t *testing.T) {
			t.Parallel()
			if got := master.AudioCodecForGroup(tc.group); got != tc.want {
				t.Fatalf("AudioCodecForGroup(%q) = %q, want %q", tc.group, got, tc.want)
			}
		})
	}
}
