package fairplay

import (
	"encoding/base64"
	"errors"

	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

// BuildDispatchBody builds the XML plist body for subPlaybackDispatch.
func BuildDispatchBody(guid, adamID string, sbsyncPkt, kbsyncPkt []byte) ([]byte, error) {
	doc := map[string]any{
		"guid":              guid,
		"salableAdamId":     adamID,
		"productType":       "S",
		"pricingParameters": "SUBS",
		"price":             "0",
	}
	if len(kbsyncPkt) > 0 {
		doc["kbsync"] = kbsyncPkt
	}
	if len(sbsyncPkt) > 0 {
		doc["sbsync"] = base64.StdEncoding.EncodeToString(sbsyncPkt)
	}
	return plist.MarshalXML(doc)
}

// DispatchPlaylistURL extracts the master HLS playlist URL from a decoded
// subPlaybackDispatch plist dictionary.
func DispatchPlaylistURL(doc map[string]any) (string, error) {
	item := firstSongItem(doc)
	if item == nil {
		return "", errors.New("subPlaybackDispatch returned no items")
	}
	for _, key := range []string{"mp-hls-playlist-url", "hls-playlist-url"} {
		if s, ok := item[key].(string); ok && s != "" {
			return s, nil
		}
	}
	if assets, ok := item["assets"].([]any); ok {
		for _, a := range assets {
			if m, ok := a.(map[string]any); ok {
				if u, ok := m["URL"].(string); ok && u != "" {
					return u, nil
				}
			}
		}
	}
	return "", errors.New("subPlaybackDispatch returned no playlist URL")
}

// DispatchCKC extracts an optional inline base64 CKC blob from a decoded
// subPlaybackDispatch plist dictionary.
func DispatchCKC(doc map[string]any) ([]byte, error) {
	item := firstSongItem(doc)
	if item == nil {
		return nil, nil
	}
	enc, ok := item["ckc"].(string)
	if !ok || enc == "" {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(enc)
}

func firstSongItem(doc map[string]any) map[string]any {
	if doc == nil {
		return nil
	}
	list, ok := doc["songList"].([]any)
	if !ok || len(list) == 0 {
		return nil
	}
	m, _ := list[0].(map[string]any)
	return m
}
