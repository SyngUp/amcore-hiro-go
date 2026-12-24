package ampapi

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

// URLType identifies the Apple Music resource type parsed from a URL.
type URLType string

const (
	TypeSong     URLType = "song"
	TypeAlbum    URLType = "album"
	TypePlaylist URLType = "playlist"
	TypeArtist   URLType = "artist"
	TypeVideo    URLType = "music-video"
	TypeStation  URLType = "station"
)

// ParsedURL holds the storefront, resource type, and identifier extracted from
// an Apple Music web URL.
type ParsedURL struct {
	Raw        string  `json:"raw"`
	Storefront string  `json:"storefront"`
	Type       URLType `json:"type"`
	ID         string  `json:"id"`
	// TrackID is the ?i= song ID of an album link, regardless of albumTrackURLMode.
	TrackID string `json:"track_id,omitempty"`
}

var (
	storefrontPattern = regexp.MustCompile(`^[a-z]{2}$`)
	catalogIDPattern  = regexp.MustCompile(`^[0-9]{1,20}$`)
	isrcPattern       = regexp.MustCompile(`^[A-Z]{2}[A-Z0-9]{3}[0-9]{7}$`)
)

// IsCatalogID reports whether id is a numeric Apple Music catalog identifier.
func IsCatalogID(id string) bool {
	return catalogIDPattern.MatchString(id)
}

// IsLibrarySongID reports whether id is a personal Apple Music library song
// identifier ("i.<...>").
func IsLibrarySongID(id string) bool {
	return strings.HasPrefix(id, "i.") && len(id) > 2
}

// IsLibraryAlbumID reports whether id is a personal Apple Music library album
// identifier ("l.<...>").
func IsLibraryAlbumID(id string) bool {
	return strings.HasPrefix(id, "l.") && len(id) > 2
}

// IsLibraryPlaylistID reports whether id is a personal Apple Music library
// playlist identifier ("p.<...>").
func IsLibraryPlaylistID(id string) bool {
	return strings.HasPrefix(id, "p.") && len(id) > 2
}

// ArtistIDFromURL returns the numeric Apple Music catalog artist ID carried by
// an artist page URL (https://music.apple.com/{sf}/artist/{slug}/{id}), or "".
func ArtistIDFromURL(raw string) string {
	if strings.TrimSpace(raw) == "" {
		return ""
	}
	u, err := ParseURL(raw, "album")
	if err != nil || u.Type != TypeArtist || !catalogIDPattern.MatchString(u.ID) {
		return ""
	}
	return u.ID
}

// ParseISRC parses an "isrc:<CODE>" or "isrc:<storefront>:<CODE>" expression
// (case-insensitive prefix, optional hyphens in CODE) and validates the 12-char
// ISO 3901 code (2 letters + 3 alphanumeric + 7 digits). Returns
// (storefront, normalizedISRC, true) on a valid match, or ("", "", false).
func ParseISRC(raw string) (storefront, isrc string, ok bool) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) < len("isrc:") || !strings.EqualFold(trimmed[:len("isrc:")], "isrc:") {
		return "", "", false
	}
	body := strings.TrimSpace(trimmed[len("isrc:"):])
	if body == "" {
		return "", "", false
	}
	var sf, code string
	switch parts := strings.Split(body, ":"); len(parts) {
	case 1:
		code = parts[0]
	case 2:
		sf = strings.ToLower(strings.TrimSpace(parts[0]))
		if !storefrontPattern.MatchString(sf) {
			return "", "", false
		}
		code = parts[1]
	default:
		return "", "", false
	}
	normalized := strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(code), "-", ""))
	if !isrcPattern.MatchString(normalized) {
		return "", "", false
	}
	return sf, normalized, true
}

const (
	appleMusicHost          = "music.apple.com"
	betaAppleMusicHost      = "beta.music.apple.com"
	classicalAppleMusicHost = "classical.music.apple.com"
	linkShape               = "expected https://music.apple.com/{storefront}/{album|song|playlist|artist|station|music-video}/..."
)

// ParseURL parses an Apple Music web link (music.apple.com, beta.music.apple.com,
// or classical.music.apple.com). albumTrackURLMode must be "song" (default when
// empty) or "album", controlling whether /album/...?i=<songID> resolves as
// TypeSong or TypeAlbum.
func ParseURL(raw, albumTrackURLMode string) (ParsedURL, error) {
	if albumTrackURLMode == "" {
		albumTrackURLMode = "song"
	}
	if albumTrackURLMode != "song" && albumTrackURLMode != "album" {
		return ParsedURL{}, fmt.Errorf("invalid album_track_url_mode %q (expected song or album)", albumTrackURLMode)
	}
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ParsedURL{}, err
	}
	if u.Host == "" {
		return ParsedURL{}, fmt.Errorf("not an http(s) URL; %s", linkShape)
	}
	host := strings.ToLower(u.Host)
	if host != appleMusicHost && host != betaAppleMusicHost && host != classicalAppleMusicHost {
		return ParsedURL{}, fmt.Errorf("unsupported host %q; %s", u.Host, linkShape)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 3 {
		return ParsedURL{}, fmt.Errorf("invalid Apple Music URL")
	}
	storefront := strings.ToLower(parts[0])
	if !storefrontPattern.MatchString(storefront) {
		return ParsedURL{}, fmt.Errorf("invalid storefront %q", storefront)
	}
	kind := URLType(parts[1])
	if host == classicalAppleMusicHost && (kind == TypeVideo || kind == TypeStation) {
		return ParsedURL{}, fmt.Errorf("unsupported Apple Music Classical URL type %q", kind)
	}
	id := parts[len(parts)-1]
	switch kind {
	case TypeAlbum:
		songID := u.Query().Get("i")
		if songID != "" && albumTrackURLMode == "song" {
			return ParsedURL{Raw: raw, Storefront: storefront, Type: TypeSong, ID: songID, TrackID: songID}, nil
		}
		return ParsedURL{Raw: raw, Storefront: storefront, Type: TypeAlbum, ID: id, TrackID: songID}, nil
	case TypeSong, TypePlaylist, TypeArtist, TypeStation, TypeVideo:
		return ParsedURL{Raw: raw, Storefront: storefront, Type: kind, ID: id}, nil
	default:
		return ParsedURL{}, fmt.Errorf("unsupported Apple Music URL type %q", kind)
	}
}
