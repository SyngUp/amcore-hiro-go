package amcore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/account"
)

const commitPendingFile = "commit.pending"

type stagedFile struct {
	name string
	data []byte
}

type commitPendingRecord struct {
	Files []commitPendingEntry `json:"files"`
}

type commitPendingEntry struct {
	Target string `json:"target"`
	Stage  string `json:"stage"`
}

func isLockedOrCorrupt(err error) bool {
	return errors.Is(err, ErrCredentialLocked) || errors.Is(err, ErrCredentialCorrupt)
}

func openWithCodec(purpose string, raw []byte, codec StorageCodec) ([]byte, error) {
	if codec == nil {
		if account.IsEncryptedEnvelope(raw) {
			return nil, ErrCredentialLocked
		}
		return raw, nil
	}
	return codec.Open(purpose, raw)
}

func sealWithCodec(purpose string, plaintext []byte, codec StorageCodec) ([]byte, error) {
	if codec == nil {
		return plaintext, nil
	}
	return codec.Seal(purpose, plaintext)
}

func isSafeCredentialTarget(name string) bool {
	switch name {
	case "device.json", "session.json", "store.json", "identity.json", "IC-Info.sids":
		return true
	default:
		return false
	}
}

func isSafeStageName(name string) bool {
	if name == "" || name == "." || name == ".." || filepath.Base(name) != name {
		return false
	}
	if strings.ContainsAny(name, `/\`) {
		return false
	}
	return strings.HasPrefix(name, ".") && (strings.HasSuffix(name, ".stage") || strings.HasSuffix(name, ".staged"))
}

func isCredentialMarkerTemp(name string) bool {
	if !strings.HasSuffix(name, ".stage") && !strings.HasSuffix(name, ".staged") && !strings.HasSuffix(name, ".tmp") {
		return false
	}
	for _, prefix := range []string{
		".device.json.",
		".session.json.",
		".store.json.",
		".identity.json.",
		".IC-Info.sids.",
		".commit.pending.",
	} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// commitAccountFiles writes all pre-serialized/sealed files to unique staging
// files, records a durable commit.pending marker, renames each staged file into
// place, and removes the marker. Any failure before commit.pending cleans up
// all staging files without modifying target files.
//
// Callers must hold account.WithSessionWriteLock when committing session files
// so token updates cannot race with multi-file replacement.
func commitAccountFiles(dir string, files []stagedFile) error {
	if len(files) == 0 {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	entries := make([]commitPendingEntry, 0, len(files))
	cleanupStages := func() {
		for _, e := range entries {
			_ = os.Remove(filepath.Join(dir, e.Stage))
		}
	}
	for _, f := range files {
		if !isSafeCredentialTarget(f.name) {
			cleanupStages()
			return fmt.Errorf("amcore: invalid credential commit target %q", f.name)
		}
		tmp, err := os.CreateTemp(dir, "."+f.name+".*.stage")
		if err != nil {
			cleanupStages()
			return err
		}
		stagePath := tmp.Name()
		stageBase := filepath.Base(stagePath)
		entries = append(entries, commitPendingEntry{Target: f.name, Stage: stageBase})
		if _, err := tmp.Write(f.data); err != nil {
			_ = tmp.Close()
			cleanupStages()
			return err
		}
		if err := tmp.Chmod(0o600); err != nil {
			_ = tmp.Close()
			cleanupStages()
			return err
		}
		if err := tmp.Sync(); err != nil {
			_ = tmp.Close()
			cleanupStages()
			return err
		}
		if err := tmp.Close(); err != nil {
			cleanupStages()
			return err
		}
	}
	syncDir(dir)

	markerRaw, err := json.Marshal(commitPendingRecord{Files: entries})
	if err != nil {
		cleanupStages()
		return err
	}
	markerPath := filepath.Join(dir, commitPendingFile)
	if err := writeAtomic(markerPath, markerRaw, 0o600); err != nil {
		cleanupStages()
		return err
	}
	for _, e := range entries {
		if err := os.Rename(filepath.Join(dir, e.Stage), filepath.Join(dir, e.Target)); err != nil {
			// Leave commit.pending in place so Open can complete recovery.
			return err
		}
	}
	syncDir(dir)
	if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	syncDir(dir)
	return nil
}

// recoverPendingCommit replays any interrupted multi-file commit recorded by
// commit.pending in dir before reading credential files. Returns a non-nil
// error if commit.pending could not be recovered and remains on disk.
func recoverPendingCommit(dir string) error {
	markerPath := filepath.Join(dir, commitPendingFile)
	raw, err := os.ReadFile(markerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("amcore: read %s: %w", commitPendingFile, err)
	}
	var rec commitPendingRecord
	if err := json.Unmarshal(raw, &rec); err != nil || len(rec.Files) == 0 {
		slog.Warn("amcore: removing malformed commit.pending marker", "dir", dir)
		if rerr := os.Remove(markerPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("amcore: remove malformed %s: %w", commitPendingFile, rerr)
		}
		syncDir(dir)
		return nil
	}
	for _, e := range rec.Files {
		if !isSafeCredentialTarget(e.Target) || !isSafeStageName(e.Stage) {
			slog.Warn("amcore: removing invalid commit.pending marker", "dir", dir)
			if rerr := os.Remove(markerPath); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return fmt.Errorf("amcore: remove invalid %s: %w", commitPendingFile, rerr)
			}
			syncDir(dir)
			return nil
		}
	}
	var firstErr error
	for _, e := range rec.Files {
		stagePath := filepath.Join(dir, e.Stage)
		targetPath := filepath.Join(dir, e.Target)
		if _, err := os.Stat(stagePath); err == nil {
			if err := os.Rename(stagePath, targetPath); err != nil {
				slog.Warn("amcore: recover pending commit rename failed", "target", e.Target, "error", err)
				if firstErr == nil {
					firstErr = err
				}
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			if firstErr == nil {
				firstErr = err
			}
		}
	}
	if firstErr != nil {
		return fmt.Errorf("amcore: recover pending commit: %w", firstErr)
	}
	syncDir(dir)
	if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("amcore: remove %s: %w", commitPendingFile, err)
	}
	syncDir(dir)
	return nil
}

type accountDirPreflight struct {
	recoverErr error

	devPath      string
	devRaw       []byte
	devExists    bool
	devEncrypted bool
	profile      *account.DeviceProfile
	devErr       error

	sessPath          string
	sessRaw           []byte
	sessExists        bool
	sessEncrypted     bool
	usedStoreFallback bool
	session           *account.StoreSession
	sessErr           error
}

// preflightAccountDir recovers any interrupted commit and reads & validates
// both device.json and the active session file strictly in memory (zero writes
// to credential files). Falls back from session.json to store.json ONLY when
// session.json returns os.ErrNotExist.
func preflightAccountDir(dir string, codec StorageCodec) accountDirPreflight {
	if err := recoverPendingCommit(dir); err != nil {
		return accountDirPreflight{
			recoverErr: err,
			devPath:    filepath.Join(dir, "device.json"),
			sessPath:   filepath.Join(dir, "session.json"),
		}
	}
	return preflightAccountDirReadOnly(dir, codec)
}

func preflightAccountDirReadOnly(dir string, codec StorageCodec) accountDirPreflight {
	pf := accountDirPreflight{
		devPath:  filepath.Join(dir, "device.json"),
		sessPath: filepath.Join(dir, "session.json"),
	}

	devRaw, devReadErr := os.ReadFile(pf.devPath)
	if devReadErr != nil {
		pf.devErr = devReadErr
		if !errors.Is(devReadErr, os.ErrNotExist) {
			pf.devExists = true
		}
	} else {
		pf.devExists = true
		pf.devRaw = devRaw
		pf.devEncrypted = account.IsEncryptedEnvelope(devRaw)
		devPlain, err := openWithCodec(account.PurposeDevice, devRaw, codec)
		if err != nil {
			pf.devErr = err
		} else {
			prof, err := account.UnmarshalDeviceProfile(devPlain)
			if err != nil {
				pf.devErr = err
			} else {
				pf.profile = prof
			}
		}
	}

	sessRaw, sessReadErr := os.ReadFile(pf.sessPath)
	if errors.Is(sessReadErr, os.ErrNotExist) {
		storePath := filepath.Join(dir, "store.json")
		storeRaw, storeReadErr := os.ReadFile(storePath)
		if storeReadErr != nil {
			pf.sessPath = storePath
			pf.sessErr = storeReadErr
			sessReadErr = storeReadErr
			if !errors.Is(storeReadErr, os.ErrNotExist) {
				pf.sessExists = true
				pf.usedStoreFallback = true
			}
		} else {
			pf.sessPath = storePath
			pf.sessRaw = storeRaw
			pf.sessExists = true
			pf.usedStoreFallback = true
			sessReadErr = nil
		}
	} else {
		pf.sessExists = true
		pf.sessRaw = sessRaw
	}

	if pf.sessExists && sessReadErr != nil {
		pf.sessErr = sessReadErr
	} else if pf.sessExists {
		pf.sessEncrypted = account.IsEncryptedEnvelope(pf.sessRaw)
		sessPlain, err := openWithCodec(account.PurposeSession, pf.sessRaw, codec)
		if err != nil {
			pf.sessErr = err
		} else {
			sess, err := account.UnmarshalStoreSession(sessPlain)
			if err != nil {
				pf.sessErr = err
			} else {
				pf.session = sess
			}
		}
	}

	return pf
}

// migratePlaintextAccountDir seals validated plaintext credential files on disk
// using codec, preserving original plaintext bytes (unknown fields, nested
// store.json, and large integers). Also seals any plaintext shadow store.json
// when session.json is active so no unencrypted shadow file remains.
func migratePlaintextAccountDir(dir string, pf accountDirPreflight, codec StorageCodec) error {
	if codec == nil {
		return nil
	}
	var toCommit []stagedFile
	if pf.devExists && !pf.devEncrypted && len(pf.devRaw) > 0 {
		sealed, err := codec.Seal(account.PurposeDevice, pf.devRaw)
		if err != nil {
			return err
		}
		toCommit = append(toCommit, stagedFile{name: "device.json", data: sealed})
	}
	if pf.sessExists && !pf.sessEncrypted && len(pf.sessRaw) > 0 {
		sealed, err := codec.Seal(account.PurposeSession, pf.sessRaw)
		if err != nil {
			return err
		}
		toCommit = append(toCommit, stagedFile{name: filepath.Base(pf.sessPath), data: sealed})
	}
	if pf.sessExists && !pf.usedStoreFallback {
		shadowPath := filepath.Join(dir, "store.json")
		if shadowRaw, err := os.ReadFile(shadowPath); err == nil && !account.IsEncryptedEnvelope(shadowRaw) {
			sealed, err := codec.Seal(account.PurposeSession, shadowRaw)
			if err != nil {
				return err
			}
			toCommit = append(toCommit, stagedFile{name: "store.json", data: sealed})
		}
	}
	if len(toCommit) == 0 {
		return nil
	}
	return account.WithSessionWriteLock(func() error {
		return commitAccountFiles(dir, toCommit)
	})
}

func (m *Manager) recordLockedAccount(dir, id string) {
	name := identityUsername(dir)
	if id == "" {
		if name != "" {
			id = AccountID(name)
		} else {
			name = filepath.Base(dir)
			id = AccountID(name)
		}
	} else if name == "" {
		name = id
	}
	for _, a := range m.accounts {
		if a.dir == dir || slices.Contains(a.duplicateDirs, dir) {
			return
		}
		if a.locked && (a.id == id ||
			(name != "" && name != id && strings.EqualFold(a.name, name) &&
				(matchesLoginID(id, a.name) || matchesLoginID(a.id, name))) ||
			(a.name != "" && matchesLoginID(id, a.name)) ||
			(name != "" && matchesLoginID(a.id, name))) {
			a.duplicateDirs = append(a.duplicateDirs, dir)
			if a.name == a.id && name != "" && name != id {
				a.name = name
			}
			return
		}
		if a.id == id {
			return
		}
	}
	m.accounts = append(m.accounts, &managedAccount{
		id:     id,
		name:   name,
		dir:    dir,
		locked: true,
	})
}

// removeSessionAndCommitMarkers removes commit.pending, any staged/temp commit
// markers, store.json, and session.json from dir while preserving device.json,
// identity.json, and unrelated files.
func removeSessionAndCommitMarkers(dir string) error {
	if dir == "" {
		return nil
	}
	markerPath := filepath.Join(dir, commitPendingFile)
	if raw, err := os.ReadFile(markerPath); err == nil {
		var rec commitPendingRecord
		if json.Unmarshal(raw, &rec) == nil {
			for _, e := range rec.Files {
				if isSafeStageName(e.Stage) {
					if rerr := os.Remove(filepath.Join(dir, e.Stage)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
						return rerr
					}
				}
			}
		}
	}
	if err := os.Remove(markerPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if isCredentialMarkerTemp(e.Name()) {
				if rerr := os.Remove(filepath.Join(dir, e.Name())); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
					return rerr
				}
			}
		}
	}
	for _, name := range []string{"store.json", "session.json"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	syncDir(dir)
	return nil
}

func removeCredentialFiles(dir string, isStateRoot bool) error {
	if dir == "" {
		return nil
	}
	// Collect any staged files referenced by commit.pending first.
	markerPath := filepath.Join(dir, commitPendingFile)
	if raw, err := os.ReadFile(markerPath); err == nil {
		var rec commitPendingRecord
		if json.Unmarshal(raw, &rec) == nil {
			for _, e := range rec.Files {
				if isSafeStageName(e.Stage) {
					if rerr := os.Remove(filepath.Join(dir, e.Stage)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
						return rerr
					}
				}
			}
		}
	}
	for _, name := range []string{"device.json", "session.json", "store.json", "identity.json", commitPendingFile} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			if isCredentialMarkerTemp(e.Name()) {
				if rerr := os.Remove(filepath.Join(dir, e.Name())); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
					return rerr
				}
			}
		}
		syncDir(dir)
		if !isStateRoot {
			if rem, err := os.ReadDir(dir); err == nil && len(rem) == 0 {
				if os.Remove(dir) == nil {
					syncDir(filepath.Dir(dir))
				}
			}
		}
	}
	return nil
}

// ExportAccountFiles returns validated plaintext device.json, session.json, and
// optional identity.json bytes for an unlocked account matching selector.
func (m *Manager) ExportAccountFiles(selector string) (AccountFiles, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.bindingsClosed {
		return AccountFiles{}, os.ErrClosed
	}
	a, err := m.pickLocked(selector)
	if err != nil {
		return AccountFiles{}, err
	}
	if a.client == nil {
		return AccountFiles{}, ErrCredentialLocked
	}
	a.client.tokMu.Lock()
	defer a.client.tokMu.Unlock()
	if a.client.tokRetired {
		return AccountFiles{}, os.ErrClosed
	}

	devRaw, err := os.ReadFile(filepath.Join(a.dir, "device.json"))
	if err != nil {
		return AccountFiles{}, fmt.Errorf("amcore: export device.json: %w", err)
	}
	devPlain, err := openWithCodec(account.PurposeDevice, devRaw, m.storageCodec)
	if err != nil {
		return AccountFiles{}, fmt.Errorf("amcore: export device.json: %w", err)
	}
	if account.IsEncryptedEnvelope(devPlain) {
		return AccountFiles{}, ErrCredentialLocked
	}
	prof, err := account.UnmarshalDeviceProfile(devPlain)
	if err != nil {
		return AccountFiles{}, fmt.Errorf("amcore: export validate device.json: %w", err)
	}
	if err := prof.State.Validate(); err != nil {
		return AccountFiles{}, fmt.Errorf("amcore: export validate device.json: %w", err)
	}

	sessPath := a.client.sessionPath
	if sessPath == "" {
		sessPath = filepath.Join(a.dir, "session.json")
	}
	sessRaw, err := os.ReadFile(sessPath)
	if errors.Is(err, os.ErrNotExist) && filepath.Base(sessPath) == "session.json" {
		sessPath = filepath.Join(a.dir, "store.json")
		sessRaw, err = os.ReadFile(sessPath)
	}
	if err != nil {
		return AccountFiles{}, fmt.Errorf("amcore: export session: %w", err)
	}
	sessPlain, err := openWithCodec(account.PurposeSession, sessRaw, m.storageCodec)
	if err != nil {
		return AccountFiles{}, fmt.Errorf("amcore: export session: %w", err)
	}
	if account.IsEncryptedEnvelope(sessPlain) {
		return AccountFiles{}, ErrCredentialLocked
	}
	sess, err := account.UnmarshalStoreSession(sessPlain)
	if err != nil {
		return AccountFiles{}, fmt.Errorf("amcore: export validate session: %w", err)
	}
	if strings.TrimSpace(sess.DSID) == "" || strings.TrimSpace(sess.PasswordToken) == "" {
		return AccountFiles{}, errors.New("amcore: export session missing dsid or passwordToken")
	}

	var idBytes []byte
	if rawID, err := os.ReadFile(filepath.Join(a.dir, "identity.json")); err == nil {
		if account.IsEncryptedEnvelope(rawID) || !json.Valid(rawID) {
			return AccountFiles{}, errors.New("amcore: export invalid identity.json")
		}
		idBytes = bytes.Clone(rawID)
	} else if !errors.Is(err, os.ErrNotExist) {
		return AccountFiles{}, fmt.Errorf("amcore: export identity.json: %w", err)
	}

	var sidsBytes []byte
	if rawSIDS, err := os.ReadFile(filepath.Join(a.dir, "IC-Info.sids")); err == nil {
		sidsBytes = bytes.Clone(rawSIDS)
	} else if !errors.Is(err, os.ErrNotExist) {
		return AccountFiles{}, fmt.Errorf("amcore: export IC-Info.sids: %w", err)
	}

	return AccountFiles{
		DeviceJSON:   bytes.Clone(devPlain),
		SessionJSON:  bytes.Clone(sessPlain),
		IdentityJSON: idBytes,
		SIDS:         sidsBytes,
	}, nil
}

func (m *Manager) checkDirLockedOnDisk(dir string) error {
	if dir == "" {
		return nil
	}
	pf := preflightAccountDirReadOnly(dir, m.storageCodec)
	if (pf.devExists && isLockedOrCorrupt(pf.devErr)) || (pf.sessExists && isLockedOrCorrupt(pf.sessErr)) {
		return ErrCredentialLocked
	}
	return nil
}

func (m *Manager) isDirLockedInMemoryLocked(dir string) bool {
	if dir == "" {
		return false
	}
	for _, a := range m.accounts {
		if !a.locked {
			continue
		}
		if a.dir == dir || slices.Contains(a.duplicateDirs, dir) {
			return true
		}
	}
	return false
}

// ImportAccountFiles validates plaintext device.json and session.json payloads,
// seals them with the active StorageCodec, commits them transactionally, and
// hot-loads the account into Manager without requiring a restart.
func (m *Manager) ImportAccountFiles(ctx context.Context, files AccountFiles, overwrite bool) (AccountInfo, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return AccountInfo{}, err
		}
	}
	if len(bytes.TrimSpace(files.DeviceJSON)) == 0 || len(bytes.TrimSpace(files.SessionJSON)) == 0 {
		return AccountInfo{}, fmt.Errorf("%w: device.json and session.json are required", ErrCredentialsUnusable)
	}
	if account.IsEncryptedEnvelope(files.DeviceJSON) || account.IsEncryptedEnvelope(files.SessionJSON) ||
		(len(files.IdentityJSON) > 0 && account.IsEncryptedEnvelope(files.IdentityJSON)) {
		return AccountInfo{}, fmt.Errorf("%w: import requires plaintext account files", ErrCredentialsUnusable)
	}
	if !json.Valid(files.DeviceJSON) {
		return AccountInfo{}, fmt.Errorf("%w: invalid device.json", ErrCredentialsUnusable)
	}
	profile, err := account.UnmarshalDeviceProfile(files.DeviceJSON)
	if err != nil {
		return AccountInfo{}, fmt.Errorf("%w: invalid device.json: %v", ErrCredentialsUnusable, err)
	}
	if err := profile.State.Validate(); err != nil {
		return AccountInfo{}, fmt.Errorf("%w: invalid device state: %v", ErrCredentialsUnusable, err)
	}
	if !json.Valid(files.SessionJSON) {
		return AccountInfo{}, fmt.Errorf("%w: invalid session.json", ErrCredentialsUnusable)
	}
	sess, err := account.UnmarshalStoreSession(files.SessionJSON)
	if err != nil {
		return AccountInfo{}, fmt.Errorf("%w: invalid session.json: %v", ErrCredentialsUnusable, err)
	}
	if strings.TrimSpace(sess.DSID) == "" || strings.TrimSpace(sess.PasswordToken) == "" {
		return AccountInfo{}, fmt.Errorf("%w: session missing dsid or passwordToken", ErrCredentialsUnusable)
	}

	var importUser string
	var importIDDoc map[string]any
	hasIdentity := len(bytes.TrimSpace(files.IdentityJSON)) > 0
	if hasIdentity {
		if err := json.Unmarshal(files.IdentityJSON, &importIDDoc); err != nil || importIDDoc == nil {
			return AccountInfo{}, fmt.Errorf("%w: invalid identity.json", ErrCredentialsUnusable)
		}
		if u, ok := importIDDoc["username"].(string); ok {
			importUser = strings.TrimSpace(u)
		}
	}

	name := importUser
	if name == "" {
		name = sess.DSID
	}
	canonicalID := AccountID(name)
	canonicalDir := filepath.Join(m.stateDir, "accounts", canonicalID)

	// Build Client and discover region before acquiring m.mu.
	cl, err := NewClient(profile, sess, m.clientOptions(""))
	if err != nil {
		return AccountInfo{}, err
	}
	reg := cl.lookupRegion(ctx)

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bindingsClosed {
		return AccountInfo{}, os.ErrClosed
	}

	// Refuse any collision with a locked account or locked orphan device.json
	// even when overwrite=true.
	for _, a := range m.accounts {
		if !a.locked {
			continue
		}
		if a.id == canonicalID || a.dir == canonicalDir || a.matches(canonicalID) ||
			(importUser != "" && (strings.EqualFold(a.name, importUser) || matchesLoginID(a.id, importUser) || a.matches(importUser))) {
			return AccountInfo{}, ErrCredentialLocked
		}
		if a.dir == m.stateDir && importUser != "" && identityUsername(a.dir) == "" {
			if rootProf, rerr := account.LoadProfileWithCodec(filepath.Join(a.dir, "device.json"), m.storageCodec); rerr == nil && matchesLoginDevice(rootProf, importUser) {
				return AccountInfo{}, ErrCredentialLocked
			}
		}
	}
	checkDirs := []string{canonicalDir}
	if importUser != "" {
		checkDirs = append(checkDirs, filepath.Join(m.stateDir, "instances", legacyInstanceUUID(importUser)))
		if lower := strings.ToLower(importUser); lower != importUser {
			checkDirs = append(checkDirs, filepath.Join(m.stateDir, "instances", legacyInstanceUUID(lower)))
		}
		if rootUser := identityUsername(m.stateDir); rootUser != "" && strings.EqualFold(rootUser, importUser) {
			checkDirs = append(checkDirs, m.stateDir)
		}
	}
	for _, d := range checkDirs {
		if err := m.checkDirLockedOnDisk(d); err != nil {
			return AccountInfo{}, err
		}
	}

	var old *managedAccount
	for _, a := range m.accounts {
		if a.locked {
			continue
		}
		if a.dsid == sess.DSID {
			old = a
			break
		}
	}

	id := canonicalID
	dir := canonicalDir
	identityData := files.IdentityJSON
	if old != nil {
		if !overwrite {
			return AccountInfo{}, fmt.Errorf("%w: dsid %s", ErrAccountExists, sess.DSID)
		}
		if importUser != "" {
			for _, a := range m.accounts {
				if a == old {
					continue
				}
				if strings.EqualFold(a.name, importUser) || matchesLoginID(a.id, importUser) || a.matches(importUser) {
					if a.locked {
						return AccountInfo{}, ErrCredentialLocked
					}
					return AccountInfo{}, fmt.Errorf("%w: username %q belongs to another account", ErrCredentialsUnusable, importUser)
				}
			}
		}
		id = old.id
		dir = old.dir
		if importUser == "" {
			preservedUser := identityUsername(old.dir)
			if preservedUser == "" && old.name != "" && old.name != old.dsid && old.name != old.id {
				preservedUser = old.name
			}
			if preservedUser != "" {
				name = preservedUser
				if hasIdentity {
					merged := make(map[string]any, len(importIDDoc)+1)
					for k, v := range importIDDoc {
						merged[k] = v
					}
					merged["username"] = preservedUser
					marshaled, merr := json.MarshalIndent(merged, "", "  ")
					if merr != nil {
						return AccountInfo{}, merr
					}
					identityData = marshaled
				}
			} else if old.name != "" {
				name = old.name
			}
		}
	} else {
		if len(m.accounts) >= maxManagedAccounts {
			return AccountInfo{}, ErrAccountLimit
		}
		for _, a := range m.accounts {
			collides := a.id == id || a.dir == dir ||
				(importUser != "" && (strings.EqualFold(a.name, importUser) || matchesLoginID(a.id, importUser) || a.matches(importUser)))
			if collides {
				if a.locked {
					return AccountInfo{}, ErrCredentialLocked
				}
				if !overwrite && (a.id == id || a.dir == dir) {
					return AccountInfo{}, fmt.Errorf("%w: %s", ErrAccountExists, id)
				}
				return AccountInfo{}, fmt.Errorf("%w: conflicting account directory or username", ErrCredentialsUnusable)
			}
		}
	}

	if old != nil && old.client != nil {
		old.client.tokMu.Lock()
		defer old.client.tokMu.Unlock()
	}

	// Seal all payloads in memory before touching disk.
	devSealed, err := sealWithCodec(account.PurposeDevice, files.DeviceJSON, m.storageCodec)
	if err != nil {
		return AccountInfo{}, err
	}
	sessSealed, err := sealWithCodec(account.PurposeSession, files.SessionJSON, m.storageCodec)
	if err != nil {
		return AccountInfo{}, err
	}
	staged := []stagedFile{
		{name: "device.json", data: devSealed},
		{name: "session.json", data: sessSealed},
	}
	if hasIdentity {
		staged = append(staged, stagedFile{name: "identity.json", data: identityData})
	}
	if len(files.SIDS) > 0 {
		staged = append(staged, stagedFile{name: "IC-Info.sids", data: bytes.Clone(files.SIDS)})
	}
	if err := account.WithSessionWriteLock(func() error {
		if err := commitAccountFiles(dir, staged); err != nil {
			return err
		}
		// Remove any obsolete store.json shadow file once session.json is committed.
		if err := os.Remove(filepath.Join(dir, "store.json")); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("amcore: cannot remove legacy store.json shadow", "error", err)
		}
		return nil
	}); err != nil {
		return AccountInfo{}, err
	}

	sessionPath := filepath.Join(dir, "session.json")
	cl.stateDir = dir
	if len(files.SIDS) > 0 {
		cl.classicSeed = loadClassicSeedContext(dir, profile, nil)
	}
	cl.tokMu.Lock()
	cl.sessionPath = sessionPath
	cl.tokMu.Unlock()

	ma := &managedAccount{
		id:     id,
		name:   name,
		dir:    dir,
		region: reg,
		dsid:   sess.DSID,
		client: cl,
	}
	if reg == "" {
		m.observeStorefront(ma)
	}
	m.clearPendingLoginLocked(id)
	m.clearPendingLoginLocked(canonicalID)
	for pid, p := range m.logins {
		if p == nil {
			continue
		}
		if (dir != "" && p.dir == dir) ||
			(canonicalDir != "" && p.dir == canonicalDir) ||
			(name != "" && strings.EqualFold(p.username, name)) ||
			(importUser != "" && strings.EqualFold(p.username, importUser)) ||
			(old != nil && old.name != "" && strings.EqualFold(p.username, old.name)) {
			m.clearPendingLoginLocked(pid)
		}
	}
	m.poolRevision++
	ma.loginRevision = m.poolRevision
	if old != nil {
		ma.duplicateDirs = old.duplicateDirs
		m.retireAccountLocked(old)
		m.accounts[slices.Index(m.accounts, old)] = ma
	} else {
		m.accounts = append(m.accounts, ma)
	}
	m.applyAccountOrderLocked()
	if m.defaultAccount == "" {
		m.defaultAccount = id
		_ = writeAtomic(m.defaultStatePath(), []byte(id+"\n"), 0o600)
	}
	return m.infoOf(ma, m.defaultAccount), nil
}

// ImportWrapperDir reads, authenticates, and converts a legacy wrapper data
// directory, imports its credentials through [Manager.ImportAccountFiles]
// (sealing them with the active StorageCodec and persisting IC-Info.sids for
// classic seed derivation), and hot-loads the account into Manager.
func (m *Manager) ImportWrapperDir(ctx context.Context, srcDir string, overwrite bool) (WrapperImportResult, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return WrapperImportResult{}, err
		}
	}
	bundle, err := account.ConvertWrapperDir(srcDir)
	if err != nil {
		return WrapperImportResult{}, err
	}
	info, err := m.ImportAccountFiles(ctx, AccountFiles{
		DeviceJSON:   bundle.DeviceJSON,
		SessionJSON:  bundle.SessionJSON,
		IdentityJSON: bundle.IdentityJSON,
		SIDS:         bundle.SIDS,
	}, overwrite)
	if err != nil {
		return WrapperImportResult{}, err
	}
	warnings := make([]string, len(bundle.Warnings))
	copy(warnings, bundle.Warnings)
	return WrapperImportResult{
		Account:     info,
		CookieCount: bundle.CookieCount,
		Warnings:    warnings,
	}, nil
}

// ResetLockedAccount explicitly removes confirmed credential files for a locked
// account (never deleting unrelated files or recursively deleting stateDir) so
// the user can sign in again.
func (m *Manager) ResetLockedAccount(selector string) error {
	sel := strings.TrimSpace(selector)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.bindingsClosed {
		return os.ErrClosed
	}
	i := m.accountIndexLocked(sel)
	if i < 0 {
		return fmt.Errorf("%w: %s", ErrAccountNotFound, selector)
	}
	a := m.accounts[i]
	if !a.locked {
		return fmt.Errorf("amcore: account %q is not locked", a.id)
	}
	if err := account.WithSessionWriteLock(func() error {
		for _, dir := range append(slices.Clone(a.duplicateDirs), a.dir) {
			if dir == "" {
				continue
			}
			if err := removeCredentialFiles(dir, dir == m.stateDir); err != nil {
				return fmt.Errorf("amcore: reset locked account: %w", err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	m.clearPendingLoginLocked(a.id)
	for pid, p := range m.logins {
		if p != nil && a.dir != "" && p.dir == a.dir {
			m.clearPendingLoginLocked(pid)
		}
	}
	m.accounts = append(m.accounts[:i], m.accounts[i+1:]...)
	m.poolRevision++
	return nil
}
