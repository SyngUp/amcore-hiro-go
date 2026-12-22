package account

import (
	"errors"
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

	errCodecNotImplemented = errors.New("auth: storage codec not implemented")
)

// StorageCodec seals and opens persisted account credential payloads
// (session.json / store.json and device.json). A nil StorageCodec preserves
// legacy plaintext JSON behavior while refusing to read or overwrite encrypted
// envelopes.
type StorageCodec interface {
	Seal(purpose string, plaintext []byte) ([]byte, error)
	Open(purpose string, raw []byte) ([]byte, error)
}

// IsEncryptedEnvelope reports whether raw is a JSON-encoded encrypted
// credential envelope (carrying the top-level "$amdl_enc" marker).
func IsEncryptedEnvelope(raw []byte) bool {
	return false
}

// LoadProfileWithCodec loads a Hiro-compatible device.json using codec (nil
// accepts plaintext only and returns ErrCredentialLocked for encrypted envelopes).
func LoadProfileWithCodec(path string, codec StorageCodec) (*DeviceProfile, error) {
	return nil, errCodecNotImplemented
}

// SaveProfileWithCodec atomically persists p to path using codec (nil writes
// plaintext JSON with 0600 permissions).
func SaveProfileWithCodec(path string, p *DeviceProfile, codec StorageCodec) error {
	return errCodecNotImplemented
}

// LoadStoreSessionWithCodec loads flat session.json or nested store.json using
// codec (nil accepts plaintext only and returns ErrCredentialLocked for
// encrypted envelopes).
func LoadStoreSessionWithCodec(path string, codec StorageCodec) (*StoreSession, error) {
	return nil, errCodecNotImplemented
}

// SaveRunSessionWithCodec atomically persists s to path using codec (nil writes
// plaintext JSON with 0600 permissions).
func SaveRunSessionWithCodec(path string, s *StoreSession, codec StorageCodec) error {
	return errCodecNotImplemented
}

// UpdateSessionAMPTokensWithCodec atomically caches AMP token fields into an
// existing session JSON file using codec while preserving all other fields.
func UpdateSessionAMPTokensWithCodec(path string, tokens AMPTokens, codec StorageCodec) error {
	return errCodecNotImplemented
}

// PersistAMPTokensWithCodec updates only this login using codec, returning
// os.ErrClosed when replaced. An empty token set removes this session's
// rejected MUT.
func (s *StoreSession) PersistAMPTokensWithCodec(path string, tokens AMPTokens, codec StorageCodec) error {
	return errCodecNotImplemented
}
