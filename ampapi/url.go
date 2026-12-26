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
	storefrontPattern    = regexp.MustCompile(`^[a-z]{2}$`)
	catalogIDPattern     = regexp.MustCompile(`^[0-9]{1,20}$`)
	prefixedIDPattern    = regexp.MustCompile(`^[a-zA-Z]{1,4}\.[A-Za-z0-9._-]+$`)
	isrcPattern          = regexp.MustCompile(`^[A-Z]{2}[A-Z0-9]{3}[0-9]{7}$`)
	artistSectionPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	artistSubpaths       = map[string]struct{}{
		"see-all":            {},
		"albums":             {},
		"full-albums":        {},
		"singles":            {},
		"live-albums":        {},
		"compilations":       {},
		"essential-albums":   {},
		"essentials":         {},
		"featured-albums":    {},
		"featured-playlists": {},
		"appears-on":         {},
		"top-songs":          {},
		"songs":              {},
		"music-videos":       {},
		"videos":             {},
		"playlists":          {},
		"similar-artists":    {},
		"interviews":         {},
		"radio-episodes":     {},
		"eps":                {},
		"latest-release":     {},
		"dj-mixes":           {},
	}
)

func isArtistSubpath(seg string) bool {
	_, ok := artistSubpaths[strings.ToLower(seg)]
	return ok
}

// isArtistID reports whether seg is a valid Apple Music artist identifier:
// either a numeric catalog ID ("1490256993") or a prefixed library/collection
// artist ID (such as "r.<...>" or "ar.<...>"). It is strictly disjoint from
// Apple Music Web display subpaths like "see-all" or "singles".
func isArtistID(seg string) bool {
	return IsCatalogID(seg) || prefixedIDPattern.MatchString(seg)
}

func parseArtistID(tail []string) (string, error) {
	for _, seg := range tail {
		if seg == "" {
			return "", fmt.Errorf("invalid Apple Music artist URL")
		}
	}
	switch len(tail) {
	case 1:
		// /{sf}/artist/{id}
		if isArtistID(tail[0]) {
			return tail[0], nil
		}
		return "", fmt.Errorf("invalid Apple Music artist ID %q", tail[0])
	case 2:
		// /{sf}/artist/{slug}/{id} takes precedence so numeric slugs (e.g. "1975")
		// keep the real artist ID.
		if isArtistID(tail[1]) {
			return tail[1], nil
		}
		// /{sf}/artist/{id}/{subpath} (e.g. /us/artist/1490256993/see-all)
		if isArtistSubpath(tail[1]) && isArtistID(tail[0]) {
			return tail[0], nil
		}
		return "", fmt.Errorf("invalid Apple Music artist ID %q", tail[1])
	case 3:
		// /{sf}/artist/{slug}/{id}/{subpath}
		if isArtistSubpath(tail[2]) && isArtistID(tail[1]) {
			return tail[1], nil
		}
		// /{sf}/artist/{id}/see-all/{section}
		if strings.EqualFold(tail[1], "see-all") && artistSectionPattern.MatchString(strings.ToLower(tail[2])) && isArtistID(tail[0]) {
			return tail[0], nil
		}
		return "", fmt.Errorf("invalid Apple Music artist URL")
	case 4:
		// /{sf}/artist/{slug}/{id}/see-all/{section}
		if strings.EqualFold(tail[2], "see-all") && artistSectionPattern.MatchString(strings.ToLower(tail[3])) && isArtistID(tail[1]) {
			return tail[1], nil
		}
		return "", fmt.Errorf("invalid Apple Music artist URL")
	default:
		return "", fmt.Errorf("invalid Apple Music artist URL")
	}
}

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
	rawParts := strings.Split(strings.Trim(u.EscapedPath(), "/"), "/")
	if len(rawParts) < 3 {
		return ParsedURL{}, fmt.Errorf("invalid Apple Music URL")
	}
	parts := make([]string, len(rawParts))
	for i, seg := range rawParts {
		unescaped, err := url.PathUnescape(seg)
		if err != nil {
			return ParsedURL{}, fmt.Errorf("invalid Apple Music URL path escape: %w", err)
		}
		parts[i] = unescaped
	}
	storefront := strings.ToLower(parts[0])
	if !storefrontPattern.MatchString(storefront) {
		return ParsedURL{}, fmt.Errorf("invalid storefront %q", storefront)
	}
	kind := URLType(parts[1])
	if host == classicalAppleMusicHost && (kind == TypeVideo || kind == TypeStation) {
		return ParsedURL{}, fmt.Errorf("unsupported Apple Music Classical URL type %q", kind)
	}
	if kind == TypeArtist {
		id, err := parseArtistID(parts[2:])
		if err != nil {
			return ParsedURL{}, err
		}
		return ParsedURL{Raw: raw, Storefront: storefront, Type: TypeArtist, ID: id}, nil
	}
	id := parts[len(parts)-1]
	switch kind {
	case TypeAlbum:
		songID := u.Query().Get("i")
		if songID != "" && albumTrackURLMode == "song" {
			return ParsedURL{Raw: raw, Storefront: storefront, Type: TypeSong, ID: songID, TrackID: songID}, nil
		}
		return ParsedURL{Raw: raw, Storefront: storefront, Type: TypeAlbum, ID: id, TrackID: songID}, nil
	case TypeSong, TypePlaylist, TypeStation, TypeVideo:
		return ParsedURL{Raw: raw, Storefront: storefront, Type: kind, ID: id}, nil
	default:
		return ParsedURL{}, fmt.Errorf("unsupported Apple Music URL type %q", kind)
	}
}
