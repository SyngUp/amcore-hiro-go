package cdnhttp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// ResumeStateVersion is the current on-disk JSON schema version for [ResumeState].
const ResumeStateVersion = 2

// ResumeState records crash-safe checkpoint metadata alongside a partial
// download file. Only bytes up to Synced are trusted after an unclean shutdown,
// and Complete is only committed after the media file has been fsynced and closed.
type ResumeState struct {
	Version      int    `json:"version"`
	SourceHash   string `json:"source_hash"`
	ETag         string `json:"etag,omitempty"`
	LastModified string `json:"last_modified,omitempty"`
	Total        int64  `json:"total,omitempty"`
	Complete     bool   `json:"complete,omitempty"`
	// Synced is how many leading bytes of the checkpoint were fsynced before
	// this metadata was written; a resume trusts no byte past it.
	Synced int64 `json:"synced,omitempty"`
}

// Validator returns the strong HTTP validator (strong ETag or Last-Modified)
// safe for If-Range checks, or "" if no strong validator is present.
func (s ResumeState) Validator() string {
	if s.ETag != "" && !strings.HasPrefix(strings.TrimSpace(s.ETag), "W/") {
		return s.ETag
	}
	return s.LastModified
}

// ObjectChanged reports whether header's ETag or Last-Modified conflicts with s.
func (s ResumeState) ObjectChanged(header http.Header) bool {
	if s.ETag != "" && header.Get("ETag") != "" && s.ETag != header.Get("ETag") {
		return true
	}
	return s.LastModified != "" && header.Get("Last-Modified") != "" && s.LastModified != header.Get("Last-Modified")
}

// SourceFingerprint returns a stable SHA-256 hex digest identifying the media
// object at rawURL independent of rotating query-string signatures (hashing
// scheme://host/path only when parseable with a host).
func SourceFingerprint(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil && u.Host != "" {
		rawURL = u.Scheme + "://" + u.Host + u.Path
	}
	sum := sha256.Sum256([]byte(rawURL))
	return hex.EncodeToString(sum[:])
}

func defaultMetaPath(dataPath, metaPath string) string {
	if metaPath != "" {
		return metaPath
	}
	if dataPath == "" {
		return ""
	}
	return dataPath + ".json"
}

// LoadResumeState validates an existing checkpoint at dataPath and its sidecar
// metadata at metaPath (defaulting to dataPath+".json") against rawURL.
//
// If the checkpoint is missing, corrupted, bound to a different source URL,
// lacks a strong validator, or reached Total without Complete=true, it is
// cleaned up and (0, ResumeState{}) is returned. If the file length exceeds
// state.Synced (for example after a crash left unwritten tail pages), dataPath
// is truncated back to state.Synced so resumption never leaves holes.
func LoadResumeState(dataPath, metaPath, rawURL string) (int64, ResumeState) {
	metaPath = defaultMetaPath(dataPath, metaPath)
	info, err := os.Stat(dataPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		CleanupResumeState(dataPath, metaPath)
		return 0, ResumeState{}
	}
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		CleanupResumeState(dataPath, metaPath)
		return 0, ResumeState{}
	}
	var state ResumeState
	if json.Unmarshal(raw, &state) != nil || state.Version != ResumeStateVersion {
		CleanupResumeState(dataPath, metaPath)
		return 0, ResumeState{}
	}
	if state.SourceHash != SourceFingerprint(rawURL) {
		CleanupResumeState(dataPath, metaPath)
		return 0, ResumeState{}
	}
	if state.Validator() == "" {
		CleanupResumeState(dataPath, metaPath)
		return 0, ResumeState{}
	}
	if state.Total > 0 && info.Size() > state.Total {
		CleanupResumeState(dataPath, metaPath)
		return 0, ResumeState{}
	}
	if state.Total > 0 && info.Size() == state.Total && !state.Complete {
		CleanupResumeState(dataPath, metaPath)
		return 0, ResumeState{}
	}
	if info.Size() > state.Synced {
		if state.Synced <= 0 || os.Truncate(dataPath, state.Synced) != nil {
			CleanupResumeState(dataPath, metaPath)
			return 0, ResumeState{}
		}
		return state.Synced, state
	}
	return info.Size(), state
}

// SaveResumeState atomically writes state to metaPath (via temporary file +
// rename with 0600 permissions).
func SaveResumeState(metaPath string, state ResumeState) error {
	if state.Version == 0 {
		state.Version = ResumeStateVersion
	}
	if dir := filepath.Dir(metaPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	tmp := metaPath + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, metaPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// CleanupResumeState removes dataPath, its sidecar metadata file, and any
// leftover temporary metadata file.
func CleanupResumeState(dataPath, metaPath string) {
	metaPath = defaultMetaPath(dataPath, metaPath)
	if dataPath != "" {
		_ = os.Remove(dataPath)
	}
	if metaPath != "" {
		_ = os.Remove(metaPath)
		_ = os.Remove(metaPath + ".tmp")
	}
}
