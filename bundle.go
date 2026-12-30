package amcore

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/account"
)

const (
	maxAccountBundleZipBytes  = 2 << 20
	maxAccountBundleFileBytes = 1 << 20
	maxAccountBundleEntries   = 16
)

type accountBundleBuilder struct {
	out          AccountFiles
	seenDevice   bool
	seenSession  bool
	seenStore    bool
	seenIdentity bool
	seenSIDS     bool
}

func isAccountBundleFileName(base string) bool {
	switch base {
	case "device.json", "session.json", "store.json", "identity.json", "IC-Info.sids":
		return true
	default:
		return false
	}
}

func (b *accountBundleBuilder) assign(base, displayName string, data []byte) error {
	switch base {
	case "device.json":
		if b.seenDevice {
			return errors.New("amcore: duplicate device.json in account bundle")
		}
		b.seenDevice = true
		b.out.DeviceJSON = data
	case "session.json":
		if b.seenSession {
			return errors.New("amcore: duplicate session.json in account bundle")
		}
		if b.seenStore {
			return errors.New("amcore: ambiguous account bundle contains both session.json and store.json")
		}
		b.seenSession = true
		b.out.SessionJSON = data
	case "store.json":
		if b.seenStore {
			return errors.New("amcore: duplicate store.json in account bundle")
		}
		if b.seenSession {
			return errors.New("amcore: ambiguous account bundle contains both session.json and store.json")
		}
		b.seenStore = true
		b.out.SessionJSON = data
	case "identity.json":
		if b.seenIdentity {
			return errors.New("amcore: duplicate identity.json in account bundle")
		}
		b.seenIdentity = true
		b.out.IdentityJSON = data
	case "IC-Info.sids":
		if b.seenSIDS {
			return errors.New("amcore: duplicate IC-Info.sids in account bundle")
		}
		b.seenSIDS = true
		b.out.SIDS = data
	default:
		return fmt.Errorf("amcore: unexpected file %q in account bundle", displayName)
	}
	return nil
}

func (b *accountBundleBuilder) finish() (AccountFiles, error) {
	if err := validatePlaintextAccountBundleFiles(b.out); err != nil {
		return AccountFiles{}, err
	}
	return b.out, nil
}

// MarshalAccountBundle encodes validated plaintext device.json, session.json,
// optional identity.json, and optional IC-Info.sids payloads into a
// deterministic ZIP archive.
func MarshalAccountBundle(files AccountFiles) ([]byte, error) {
	if err := validatePlaintextAccountBundleFiles(files); err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	entries := []struct {
		name string
		data []byte
	}{
		{name: "device.json", data: files.DeviceJSON},
		{name: "session.json", data: files.SessionJSON},
	}
	if len(bytes.TrimSpace(files.IdentityJSON)) > 0 {
		entries = append(entries, struct {
			name string
			data []byte
		}{name: "identity.json", data: files.IdentityJSON})
	}
	if len(files.SIDS) > 0 {
		entries = append(entries, struct {
			name string
			data []byte
		}{name: "IC-Info.sids", data: files.SIDS})
	}
	for _, e := range entries {
		hdr := &zip.FileHeader{
			Name:   e.name,
			Method: zip.Deflate,
		}
		hdr.SetMode(0o600)
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("amcore: pack %s: %w", e.name, err)
		}
		if _, err := w.Write(e.data); err != nil {
			_ = zw.Close()
			return nil, fmt.Errorf("amcore: write %s: %w", e.name, err)
		}
	}
	if err := zw.Close(); err != nil {
		return nil, fmt.Errorf("amcore: finalize account bundle zip: %w", err)
	}
	if buf.Len() > maxAccountBundleZipBytes {
		return nil, fmt.Errorf("amcore: packed account bundle exceeds %d bytes", maxAccountBundleZipBytes)
	}
	return buf.Bytes(), nil
}

// UnmarshalAccountBundle extracts validated plaintext device.json,
// session.json (or legacy store.json alias), optional identity.json, and
// optional IC-Info.sids from a ZIP archive with strict Zip Slip, symlink,
// file-mode, entry-count, and bounded decompression limits.
func UnmarshalAccountBundle(raw []byte) (AccountFiles, error) {
	if len(raw) == 0 {
		return AccountFiles{}, errors.New("amcore: account bundle zip is empty")
	}
	if len(raw) > maxAccountBundleZipBytes {
		return AccountFiles{}, fmt.Errorf("amcore: account bundle zip exceeds %d bytes", maxAccountBundleZipBytes)
	}
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return AccountFiles{}, fmt.Errorf("amcore: invalid account bundle zip: %w", err)
	}
	if len(zr.File) > maxAccountBundleEntries {
		return AccountFiles{}, fmt.Errorf("amcore: account bundle has too many entries (%d > %d)", len(zr.File), maxAccountBundleEntries)
	}

	var (
		builder         accountBundleBuilder
		havePrefix      bool
		commonPrefix    string
		totalDecompSize int64
	)

	for _, f := range zr.File {
		mode := f.Mode()
		if mode&os.ModeSymlink != 0 {
			return AccountFiles{}, fmt.Errorf("amcore: symlink entry %q is not allowed in account bundle", f.Name)
		}
		prefix, base, isDir, err := parseAccountBundleEntryPath(f.Name, f.FileInfo().IsDir())
		if err != nil {
			return AccountFiles{}, err
		}
		if isDir {
			if mode.Type() != 0 && mode.Type() != os.ModeDir {
				return AccountFiles{}, fmt.Errorf("amcore: non-directory mode on directory entry %q in account bundle", f.Name)
			}
			if !havePrefix {
				havePrefix = true
				commonPrefix = prefix
			} else if prefix != commonPrefix {
				return AccountFiles{}, fmt.Errorf("amcore: inconsistent directory layout in account bundle (%q)", f.Name)
			}
			continue
		}
		if !mode.IsRegular() {
			return AccountFiles{}, fmt.Errorf("amcore: non-regular entry %q is not allowed in account bundle", f.Name)
		}
		if !havePrefix {
			havePrefix = true
			commonPrefix = prefix
		} else if prefix != commonPrefix {
			return AccountFiles{}, fmt.Errorf("amcore: inconsistent directory layout in account bundle (%q)", f.Name)
		}
		if !isAccountBundleFileName(base) {
			return AccountFiles{}, fmt.Errorf("amcore: unexpected file %q in account bundle", f.Name)
		}

		data, err := readAccountBundleEntryBounded(f, &totalDecompSize)
		if err != nil {
			return AccountFiles{}, err
		}
		if err := builder.assign(base, f.Name, data); err != nil {
			return AccountFiles{}, err
		}
	}

	return builder.finish()
}

// ReadAccountBundleFiles reads either a single .zip archive (case-insensitive
// extension) or 2-4 loose plaintext credential files (device.json,
// session.json or store.json, optional identity.json, optional IC-Info.sids)
// with strict regular-file and bounded-size checks.
func ReadAccountBundleFiles(paths []string) (AccountFiles, error) {
	if len(paths) == 0 {
		return AccountFiles{}, errors.New("amcore: no account bundle files selected")
	}
	if len(paths) == 1 {
		p := paths[0]
		if !strings.EqualFold(filepath.Ext(p), ".zip") {
			return AccountFiles{}, errors.New("amcore: select a .zip account bundle or both device.json and session.json")
		}
		raw, err := readAccountBundleFileBounded(p, maxAccountBundleZipBytes)
		if err != nil {
			return AccountFiles{}, err
		}
		return UnmarshalAccountBundle(raw)
	}
	if len(paths) > 4 {
		return AccountFiles{}, fmt.Errorf("amcore: select 1 .zip bundle or 2-4 account files (got %d)", len(paths))
	}

	var builder accountBundleBuilder
	for _, p := range paths {
		base := filepath.Base(p)
		if !isAccountBundleFileName(base) {
			return AccountFiles{}, fmt.Errorf("amcore: unexpected file %q in account bundle", base)
		}
		data, err := readAccountBundleFileBounded(p, maxAccountBundleFileBytes)
		if err != nil {
			return AccountFiles{}, err
		}
		if err := builder.assign(base, base, data); err != nil {
			return AccountFiles{}, err
		}
	}
	return builder.finish()
}

func readAccountBundleFileBounded(path string, maxBytes int64) ([]byte, error) {
	// Stat before Open so special files such as FIFOs are rejected without blocking.
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("amcore: stat %s: %w", filepath.Base(path), err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("amcore: non-regular file %q is not allowed in account bundle", filepath.Base(path))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("amcore: open %s: %w", filepath.Base(path), err)
	}
	defer f.Close()

	finfo, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("amcore: stat %s: %w", filepath.Base(path), err)
	}
	if !finfo.Mode().IsRegular() {
		return nil, fmt.Errorf("amcore: non-regular file %q is not allowed in account bundle", filepath.Base(path))
	}

	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("amcore: read %s: %w", filepath.Base(path), err)
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("amcore: %s exceeds %d byte limit", filepath.Base(path), maxBytes)
	}
	return data, nil
}

func parseAccountBundleEntryPath(name string, infoIsDir bool) (prefix, base string, isDir bool, err error) {
	if name == "" {
		return "", "", false, errors.New("amcore: empty entry name in account bundle")
	}
	if strings.ContainsRune(name, '\\') || strings.ContainsRune(name, 0) {
		return "", "", false, fmt.Errorf("amcore: unsafe entry path %q in account bundle", name)
	}
	if strings.HasPrefix(name, "/") {
		return "", "", false, fmt.Errorf("amcore: absolute path %q is not allowed in account bundle", name)
	}
	if len(name) >= 2 && name[1] == ':' && ((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= 'A' && name[0] <= 'Z')) {
		return "", "", false, fmt.Errorf("amcore: drive-prefixed path %q is not allowed in account bundle", name)
	}

	trailingSlash := strings.HasSuffix(name, "/")
	trimmed := strings.TrimSuffix(name, "/")
	if trimmed == "" {
		return "", "", false, fmt.Errorf("amcore: unsafe entry path %q in account bundle", name)
	}
	parts := strings.Split(trimmed, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return "", "", false, fmt.Errorf("amcore: unsafe path traversal %q in account bundle", name)
		}
		if len(seg) >= 2 && seg[1] == ':' {
			return "", "", false, fmt.Errorf("amcore: unsafe path segment %q in account bundle", name)
		}
	}

	if infoIsDir || trailingSlash {
		if len(parts) > 1 {
			return "", "", false, fmt.Errorf("amcore: nested directory %q exceeds single folder depth", name)
		}
		return parts[0], "", true, nil
	}

	switch len(parts) {
	case 1:
		return "", parts[0], false, nil
	case 2:
		return parts[0], parts[1], false, nil
	default:
		return "", "", false, fmt.Errorf("amcore: entry %q exceeds single nested directory depth", name)
	}
}

func readAccountBundleEntryBounded(f *zip.File, totalDecompSize *int64) ([]byte, error) {
	rc, err := f.Open()
	if err != nil {
		return nil, fmt.Errorf("amcore: open %s: %w", f.Name, err)
	}
	defer rc.Close()

	remaining := int64(maxAccountBundleZipBytes) - *totalDecompSize
	if remaining < 0 {
		remaining = 0
	}
	limit := min(int64(maxAccountBundleFileBytes), remaining)
	data, err := io.ReadAll(io.LimitReader(rc, limit+1))
	if err != nil {
		return nil, fmt.Errorf("amcore: read %s: %w", f.Name, err)
	}
	if int64(len(data)) > int64(maxAccountBundleFileBytes) {
		return nil, fmt.Errorf("amcore: entry %q exceeds %d byte per-file limit", f.Name, maxAccountBundleFileBytes)
	}
	if *totalDecompSize+int64(len(data)) > int64(maxAccountBundleZipBytes) {
		return nil, fmt.Errorf("amcore: decompressed account bundle exceeds %d byte limit", maxAccountBundleZipBytes)
	}
	*totalDecompSize += int64(len(data))
	return data, nil
}

func validatePlaintextAccountBundleFiles(files AccountFiles) error {
	if len(bytes.TrimSpace(files.DeviceJSON)) == 0 {
		return errors.New("amcore: account bundle is missing device.json")
	}
	if len(bytes.TrimSpace(files.SessionJSON)) == 0 {
		return errors.New("amcore: account bundle is missing session.json")
	}
	if len(files.DeviceJSON) > maxAccountBundleFileBytes || len(files.SessionJSON) > maxAccountBundleFileBytes ||
		len(files.IdentityJSON) > maxAccountBundleFileBytes || len(files.SIDS) > maxAccountBundleFileBytes {
		return fmt.Errorf("amcore: account bundle file exceeds %d byte limit", maxAccountBundleFileBytes)
	}
	totalUncompressed := int64(len(files.DeviceJSON)) + int64(len(files.SessionJSON)) + int64(len(files.IdentityJSON)) + int64(len(files.SIDS))
	if totalUncompressed > maxAccountBundleZipBytes {
		return fmt.Errorf("amcore: account bundle uncompressed size exceeds %d byte limit", maxAccountBundleZipBytes)
	}
	if account.IsEncryptedEnvelope(files.DeviceJSON) || account.IsEncryptedEnvelope(files.SessionJSON) ||
		(len(files.IdentityJSON) > 0 && account.IsEncryptedEnvelope(files.IdentityJSON)) {
		return errors.New("amcore: account bundle must contain plaintext JSON, not encrypted envelopes")
	}
	return nil
}
