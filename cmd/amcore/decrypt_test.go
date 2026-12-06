package main

import "testing"

func TestParseAdamID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"1440857786", "1440857786"},
		{"https://music.apple.com/us/album/example/1440857781?i=1440857786", "1440857786"},
		{"https://music.apple.com/jp/song/test/1720704575", "1720704575"},
	}
	for _, tc := range cases {
		got, err := parseAdamID(tc.in)
		if err != nil || got != tc.want {
			t.Fatalf("parseAdamID(%q) = (%q, %v), want %q", tc.in, got, err, tc.want)
		}
	}
	if _, err := parseAdamID(""); err == nil {
		t.Fatal("expected error for empty input")
	}
}
