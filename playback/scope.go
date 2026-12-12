package playback

import (
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"strings"
)

// Scope identifies one immutable playback identity. AccountID should be a
// stable local identifier, never a credential. Create a new resolver on account
// or storefront changes. The zero scope retains the single-user layout.
type Scope struct {
	AccountID  string
	Storefront string
}

// Key returns a path-safe opaque namespace, or "" for the zero scope.
func (s Scope) Key() string {
	id := strings.TrimSpace(s.AccountID)
	sf := strings.ToLower(strings.TrimSpace(s.Storefront))
	if id == "" && sf == "" {
		return ""
	}
	h := sha256.Sum256([]byte(id + "\x00" + sf))
	return hex.EncodeToString(h[:16])
}

// Dir places a cache under this identity. An empty base disables disk caching.
func (s Scope) Dir(base string) string {
	if base == "" || s.Key() == "" {
		return base
	}
	return filepath.Join(base, s.Key())
}

// ScopedID separates cached audio and speculative work in a shared player.
func ScopedID(scope, id string) string {
	if scope == "" || id == "" {
		return id
	}
	return scope + "/" + id
}

// AudioKey includes rendition constraints when probing a player's disk
// cache before resolution. A policy-constrained open must use the same
// namespace as the resolved stream.
func (s Scope) AudioKey(policy QualityPolicy, quality string) string {
	if policy == (QualityPolicy{}) {
		return s.Key()
	}
	// A normal cache may serve a higher tier for a lower request. Under a
	// policy, the higher tier may violate an exact or bandwidth preference.
	req := Request{Quality: quality}
	normalizeRequest(&req)
	return s.Key() + policy.key() + "|" + req.Quality
}
