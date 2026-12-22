package account

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"sync"
)

const (
	// PurposeSession identifies encrypted session.json / store.json payloads.
	PurposeSession = "amcore:session"
	// PurposeDevice identifies encrypted device.json payloads.
	PurposeDevice = "amcore:device"
)

var (
	// ErrCredentialLocked reports that a credential file is encrypted with a key
	// that is currently unavailable or mismatched (distinct from corrupt JSON or
	// os.ErrNotExist). Callers must never silently overwrite or delete locked files.
	ErrCredentialLocked = errors.New("auth: credential file is locked")
	// ErrCredentialCorrupt reports that a credential file is truncated, malformed,
	// or failed AEAD authentication under the active key.
	ErrCredentialCorrupt = errors.New("auth: credential file is corrupt")

	profileWrites sync.Mutex
)

// StorageCodec seals and opens persisted account credential payloads
// (session.json / store.json and device.json). A nil StorageCodec preserves
// legacy plaintext JSON behavior while refusing to read or overwrite encrypted
// envelopes.
type StorageCodec interface {
	Seal(purpose string, plaintext []byte) ([]byte, error)
	Open(purpose string, raw []byte) ([]byte, error)
}

// WithSessionWriteLock runs fn while holding the package-level session write
// lock, serializing multi-file session commits and removals against concurrent
// token persistence in PersistAMPTokensWithCodec and UpdateSessionAMPTokensWithCodec.
func WithSessionWriteLock(fn func() error) error {
	sessionWrites.Lock()
	defer sessionWrites.Unlock()
	return fn()
}

// IsEncryptedEnvelope reports whether raw is a JSON-encoded encrypted
// credential envelope (carrying the top-level "$amdl_enc" marker).
func IsEncryptedEnvelope(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return false
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return false
	}
	_, ok := obj["$amdl_enc"]
	return ok
}

func openCredentialPayload(purpose string, raw []byte, codec StorageCodec) ([]byte, error) {
	if codec == nil {
		if IsEncryptedEnvelope(raw) {
			return nil, ErrCredentialLocked
		}
		return raw, nil
	}
	return codec.Open(purpose, raw)
}

func sealCredentialPayload(purpose string, plaintext []byte, codec StorageCodec) ([]byte, error) {
	if codec == nil {
		return plaintext, nil
	}
	return codec.Seal(purpose, plaintext)
}

func checkNilCodecOverwrite(path string) error {
	existing, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if IsEncryptedEnvelope(existing) {
		return ErrCredentialLocked
	}
	return nil
}

// LoadProfileWithCodec loads a Hiro-compatible device.json using codec (nil
// accepts plaintext only and returns ErrCredentialLocked for encrypted envelopes).
func LoadProfileWithCodec(path string, codec StorageCodec) (*DeviceProfile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	plain, err := openCredentialPayload(PurposeDevice, raw, codec)
	if err != nil {
		return nil, err
	}
	return UnmarshalDeviceProfile(plain)
}

// SaveProfileWithCodec atomically persists p to path using codec (nil writes
// plaintext JSON with 0600 permissions and refuses to overwrite an existing
// encrypted envelope).
func SaveProfileWithCodec(path string, p *DeviceProfile, codec StorageCodec) error {
	if p == nil {
		return errors.New("auth: nil device profile")
	}
	raw, err := p.MarshalJSON()
	if err != nil {
		return err
	}
	out, err := sealCredentialPayload(PurposeDevice, raw, codec)
	if err != nil {
		return err
	}
	profileWrites.Lock()
	defer profileWrites.Unlock()
	if codec == nil {
		if err := checkNilCodecOverwrite(path); err != nil {
			return err
		}
	}
	return writeFileAtomic(path, out, 0o600)
}

// LoadStoreSessionWithCodec loads flat session.json or nested store.json using
// codec (nil accepts plaintext only and returns ErrCredentialLocked for
// encrypted envelopes).
func LoadStoreSessionWithCodec(path string, codec StorageCodec) (*StoreSession, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	plain, err := openCredentialPayload(PurposeSession, raw, codec)
	if err != nil {
		return nil, err
	}
	return UnmarshalStoreSession(plain)
}

// SaveRunSessionWithCodec atomically persists s to path using codec (nil writes
// plaintext JSON with 0600 permissions and refuses to overwrite an existing
// encrypted envelope).
func SaveRunSessionWithCodec(path string, s *StoreSession, codec StorageCodec) error {
	raw, err := MarshalRunSession(s)
	if err != nil {
		return err
	}
	out, err := sealCredentialPayload(PurposeSession, raw, codec)
	if err != nil {
		return err
	}
	sessionWrites.Lock()
	defer sessionWrites.Unlock()
	if codec == nil {
		if err := checkNilCodecOverwrite(path); err != nil {
			return err
		}
	}
	return writeFileAtomic(path, out, 0o600)
}

// UpdateSessionAMPTokensWithCodec atomically caches AMP token fields into an
// existing session JSON file using codec while preserving all other fields.
func UpdateSessionAMPTokensWithCodec(path string, tokens AMPTokens, codec StorageCodec) error {
	return editSessionTokensWithCodec(path, nil, tokens, codec)
}

// PersistAMPTokensWithCodec updates only this login using codec, returning
// os.ErrClosed when replaced. An empty token set removes this session's
// rejected MUT.
func (s *StoreSession) PersistAMPTokensWithCodec(path string, tokens AMPTokens, codec StorageCodec) error {
	return editSessionTokensWithCodec(path, s, tokens, codec)
}
