package amcore

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type testZipEntry struct {
	name string
	body []byte
	mode os.FileMode
}

func makeTestAccountBundleZip(t *testing.T, entries []testZipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if len(e.body) > 0 {
			if _, err := w.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAccountBundleRoundTripDeterministicAndSIDS(t *testing.T) {
	t.Parallel()
	in := AccountFiles{
		DeviceJSON:   []byte(`{"guid":"AABBCCDDEEFF","state":{"profile":1}}`),
		SessionJSON:  []byte(`{"dsid":"1001","passwordToken":"PT_ZIP"}`),
		IdentityJSON: []byte(`{"username":"alice@example.com"}`),
		SIDS:         []byte{0x00, 0x0a, 0x00, 0x02, 0x01, 0xde, 0xad, 0xbe, 0xef},
	}

	raw1, err := MarshalAccountBundle(in)
	if err != nil {
		t.Fatalf("MarshalAccountBundle: %v", err)
	}
	raw2, err := MarshalAccountBundle(in)
	if err != nil {
		t.Fatalf("MarshalAccountBundle(second): %v", err)
	}
	if !bytes.Equal(raw1, raw2) {
		t.Fatal("MarshalAccountBundle output is not deterministic")
	}

	got, err := UnmarshalAccountBundle(raw1)
	if err != nil {
		t.Fatalf("UnmarshalAccountBundle: %v", err)
	}
	if !bytes.Equal(got.DeviceJSON, in.DeviceJSON) ||
		!bytes.Equal(got.SessionJSON, in.SessionJSON) ||
		!bytes.Equal(got.IdentityJSON, in.IdentityJSON) ||
		!bytes.Equal(got.SIDS, in.SIDS) {
		t.Fatalf("round-trip mismatch: got=%+v", got)
	}

	// Minimal bundle without optional identity.json or IC-Info.sids.
	minimal := AccountFiles{
		DeviceJSON:  in.DeviceJSON,
		SessionJSON: in.SessionJSON,
	}
	minZip, err := MarshalAccountBundle(minimal)
	if err != nil {
		t.Fatalf("MarshalAccountBundle(minimal): %v", err)
	}
	gotMin, err := UnmarshalAccountBundle(minZip)
	if err != nil {
		t.Fatalf("UnmarshalAccountBundle(minimal): %v", err)
	}
	if !bytes.Equal(gotMin.DeviceJSON, minimal.DeviceJSON) ||
		!bytes.Equal(gotMin.SessionJSON, minimal.SessionJSON) ||
		len(gotMin.IdentityJSON) != 0 ||
		len(gotMin.SIDS) != 0 {
		t.Fatalf("minimal round-trip mismatch: got=%+v", gotMin)
	}
}

func TestUnmarshalAccountBundleLegacyStoreAliasAndSingleFolder(t *testing.T) {
	t.Parallel()
	dev := []byte(`{"guid":"G1"}`)
	sess := []byte(`{"dsid":"42"}`)
	sids := []byte("sids-payload")

	// Flat legacy store.json + IC-Info.sids.
	flatZip := makeTestAccountBundleZip(t, []testZipEntry{
		{name: "device.json", body: dev, mode: 0o600},
		{name: "store.json", body: sess, mode: 0o600},
		{name: "IC-Info.sids", body: sids, mode: 0o600},
	})
	gotFlat, err := UnmarshalAccountBundle(flatZip)
	if err != nil {
		t.Fatalf("UnmarshalAccountBundle(flat store.json): %v", err)
	}
	if !bytes.Equal(gotFlat.DeviceJSON, dev) || !bytes.Equal(gotFlat.SessionJSON, sess) || !bytes.Equal(gotFlat.SIDS, sids) {
		t.Fatalf("flat store.json mismatch: %+v", gotFlat)
	}

	// Single top-level folder with directory entry and store.json alias.
	nestedZip := makeTestAccountBundleZip(t, []testZipEntry{
		{name: "my-account/", mode: os.ModeDir | 0o700},
		{name: "my-account/device.json", body: dev, mode: 0o600},
		{name: "my-account/store.json", body: sess, mode: 0o600},
	})
	gotNested, err := UnmarshalAccountBundle(nestedZip)
	if err != nil {
		t.Fatalf("UnmarshalAccountBundle(nested store.json): %v", err)
	}
	if !bytes.Equal(gotNested.DeviceJSON, dev) || !bytes.Equal(gotNested.SessionJSON, sess) {
		t.Fatalf("nested store.json mismatch: %+v", gotNested)
	}
}

func TestAccountBundleSecurityRejections(t *testing.T) {
	t.Parallel()
	dev := []byte(`{"guid":"AA"}`)
	sess := []byte(`{"dsid":"1"}`)
	enc := []byte(`{"$amdl_enc":1,"alg":"aes-256-gcm","kid":"abc","nonce":"AAAAAAAAAAAAAAAA","ct":"AAAAAAAAAAAAAAAAAAAAAA=="}`)

	// Marshal rejects missing required files, encrypted envelopes, and oversize payloads.
	if _, err := MarshalAccountBundle(AccountFiles{DeviceJSON: dev}); err == nil {
		t.Error("MarshalAccountBundle accepted missing session.json")
	}
	if _, err := MarshalAccountBundle(AccountFiles{SessionJSON: sess}); err == nil {
		t.Error("MarshalAccountBundle accepted missing device.json")
	}
	if _, err := MarshalAccountBundle(AccountFiles{DeviceJSON: []byte("   "), SessionJSON: sess}); err == nil {
		t.Error("MarshalAccountBundle accepted whitespace-only device.json")
	}
	if _, err := MarshalAccountBundle(AccountFiles{DeviceJSON: enc, SessionJSON: sess}); err == nil {
		t.Error("MarshalAccountBundle accepted encrypted device.json")
	}
	if _, err := MarshalAccountBundle(AccountFiles{DeviceJSON: dev, SessionJSON: enc}); err == nil {
		t.Error("MarshalAccountBundle accepted encrypted session.json")
	}
	if _, err := MarshalAccountBundle(AccountFiles{DeviceJSON: dev, SessionJSON: sess, IdentityJSON: enc}); err == nil {
		t.Error("MarshalAccountBundle accepted encrypted identity.json")
	}
	chunk800K := bytes.Repeat([]byte("a"), 800<<10)
	if _, err := MarshalAccountBundle(AccountFiles{
		DeviceJSON:   chunk800K,
		SessionJSON:  chunk800K,
		IdentityJSON: chunk800K,
	}); err == nil {
		t.Error("MarshalAccountBundle accepted combined uncompressed size > limit")
	}

	// Empty, invalid, and oversized raw inputs.
	if _, err := UnmarshalAccountBundle(nil); err == nil {
		t.Error("UnmarshalAccountBundle accepted nil input")
	}
	if _, err := UnmarshalAccountBundle([]byte("not a zip")); err == nil {
		t.Error("UnmarshalAccountBundle accepted invalid zip")
	}
	if _, err := UnmarshalAccountBundle(make([]byte, maxAccountBundleZipBytes+1)); err == nil {
		t.Error("UnmarshalAccountBundle accepted oversized zip input")
	}

	// Zip-Slip, traversal, absolute paths, drive letters, backslashes, NUL, deep nesting.
	badPaths := map[string]string{
		"parent":      "../device.json",
		"inner_dot":   "a/../device.json",
		"cur_dir":     "./device.json",
		"abs":         "/etc/passwd",
		"abs_dev":     "/device.json",
		"backslash":   `..\device.json`,
		"drive":       "C:/device.json",
		"drive_rel":   "a/C:device.json",
		"nul":         "device\x00.json",
		"nested_deep": "a/b/device.json",
	}
	for name, p := range badPaths {
		z := makeTestAccountBundleZip(t, []testZipEntry{
			{name: p, body: dev, mode: 0o600},
			{name: "session.json", body: sess, mode: 0o600},
		})
		if _, err := UnmarshalAccountBundle(z); err == nil {
			t.Errorf("UnmarshalAccountBundle accepted unsafe path %s (%q)", name, p)
		}
	}

	// Inconsistent directory layouts (mixed root + folder, or two folders).
	for name, entries := range map[string][]testZipEntry{
		"mixed_root_and_subdir": {
			{name: "sub/device.json", body: dev, mode: 0o600},
			{name: "session.json", body: sess, mode: 0o600},
		},
		"two_subdirs": {
			{name: "a/device.json", body: dev, mode: 0o600},
			{name: "b/session.json", body: sess, mode: 0o600},
		},
		"stray_dir_with_flat_files": {
			{name: "stray/", mode: os.ModeDir | 0o700},
			{name: "device.json", body: dev, mode: 0o600},
			{name: "session.json", body: sess, mode: 0o600},
		},
	} {
		if _, err := UnmarshalAccountBundle(makeTestAccountBundleZip(t, entries)); err == nil {
			t.Errorf("UnmarshalAccountBundle accepted %s", name)
		}
	}

	// Symlink and non-regular file modes rejected.
	for name, mode := range map[string]os.FileMode{
		"symlink":    os.ModeSymlink | 0o777,
		"named_pipe": os.ModeNamedPipe | 0o600,
		"socket":     os.ModeSocket | 0o600,
		"device":     os.ModeDevice | 0o600,
	} {
		z := makeTestAccountBundleZip(t, []testZipEntry{
			{name: "device.json", body: dev, mode: mode},
			{name: "session.json", body: sess, mode: 0o600},
		})
		if _, err := UnmarshalAccountBundle(z); err == nil {
			t.Errorf("UnmarshalAccountBundle accepted non-regular mode %s", name)
		}
	}

	// Duplicate entries rejected.
	for name, entries := range map[string][]testZipEntry{
		"dup_device": {
			{name: "device.json", body: dev, mode: 0o600},
			{name: "device.json", body: dev, mode: 0o600},
			{name: "session.json", body: sess, mode: 0o600},
		},
		"dup_sids": {
			{name: "device.json", body: dev, mode: 0o600},
			{name: "session.json", body: sess, mode: 0o600},
			{name: "IC-Info.sids", body: []byte("a"), mode: 0o600},
			{name: "IC-Info.sids", body: []byte("b"), mode: 0o600},
		},
		"both_session_and_store": {
			{name: "device.json", body: dev, mode: 0o600},
			{name: "session.json", body: sess, mode: 0o600},
			{name: "store.json", body: sess, mode: 0o600},
		},
	} {
		if _, err := UnmarshalAccountBundle(makeTestAccountBundleZip(t, entries)); err == nil {
			t.Errorf("UnmarshalAccountBundle accepted %s", name)
		}
	}

	// Unexpected file rejected.
	unexpectedZip := makeTestAccountBundleZip(t, []testZipEntry{
		{name: "device.json", body: dev, mode: 0o600},
		{name: "session.json", body: sess, mode: 0o600},
		{name: "extra.txt", body: []byte("nope"), mode: 0o600},
	})
	if _, err := UnmarshalAccountBundle(unexpectedZip); err == nil {
		t.Error("UnmarshalAccountBundle accepted unexpected file")
	}

	// Encrypted payload inside ZIP rejected.
	encZip := makeTestAccountBundleZip(t, []testZipEntry{
		{name: "device.json", body: dev, mode: 0o600},
		{name: "session.json", body: enc, mode: 0o600},
	})
	if _, err := UnmarshalAccountBundle(encZip); err == nil {
		t.Error("UnmarshalAccountBundle accepted encrypted envelope")
	}

	// Oversize zip bomb: single entry > per-file limit (tiny compressed size).
	bombZip := makeTestAccountBundleZip(t, []testZipEntry{
		{name: "device.json", body: bytes.Repeat([]byte(" "), maxAccountBundleFileBytes+1), mode: 0o600},
		{name: "session.json", body: sess, mode: 0o600},
	})
	if len(bombZip) >= maxAccountBundleFileBytes {
		t.Fatalf("expected compressed bomb zip to be small, got %d bytes", len(bombZip))
	}
	if _, err := UnmarshalAccountBundle(bombZip); err == nil {
		t.Error("UnmarshalAccountBundle accepted per-entry zip bomb")
	}

	// Oversize zip bomb: combined decompressed size > total limit across valid per-entry sizes.
	totalBombZip := makeTestAccountBundleZip(t, []testZipEntry{
		{name: "device.json", body: bytes.Repeat([]byte("a"), 800<<10), mode: 0o600},
		{name: "session.json", body: bytes.Repeat([]byte("b"), 800<<10), mode: 0o600},
		{name: "identity.json", body: bytes.Repeat([]byte("c"), 800<<10), mode: 0o600},
	})
	if _, err := UnmarshalAccountBundle(totalBombZip); err == nil {
		t.Error("UnmarshalAccountBundle accepted total decompressed zip bomb")
	}

	// Too many entries rejected.
	many := make([]testZipEntry, 0, maxAccountBundleEntries+1)
	for i := range maxAccountBundleEntries + 1 {
		many = append(many, testZipEntry{
			name: "f" + strings.Repeat("x", i) + ".json",
			body: dev,
			mode: 0o600,
		})
	}
	if _, err := UnmarshalAccountBundle(makeTestAccountBundleZip(t, many)); err == nil {
		t.Error("UnmarshalAccountBundle accepted > maxAccountBundleEntries")
	}
}

func TestReadAccountBundleFiles(t *testing.T) {
	t.Parallel()

	dev := []byte(`{"guid":"AABBCCDDEEFF","state":{"profile":1}}`)
	sess := []byte(`{"dsid":"1001","passwordToken":"PT_FILES"}`)
	ident := []byte(`{"username":"alice@example.com"}`)
	sids := []byte{0x00, 0x0a, 0x00, 0x02, 0x01, 0xde, 0xad, 0xbe, 0xef}
	enc := []byte(`{"$amdl_enc":1,"alg":"aes-256-gcm","kid":"abc","nonce":"AAAAAAAAAAAAAAAA","ct":"AAAAAAAAAAAAAAAAAAAAAA=="}`)

	dir := t.TempDir()
	write := func(name string, body []byte) string {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, body, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	devP := write("device.json", dev)
	sessP := write("session.json", sess)
	storeP := write("store.json", sess)
	identP := write("identity.json", ident)
	sidsP := write("IC-Info.sids", sids)
	extraP := write("extra.txt", []byte("nope"))

	// Empty paths rejected.
	if _, err := ReadAccountBundleFiles(nil); err == nil {
		t.Error("ReadAccountBundleFiles(nil) accepted empty paths")
	}
	if _, err := ReadAccountBundleFiles([]string{}); err == nil {
		t.Error("ReadAccountBundleFiles([]) accepted empty paths")
	}

	// Single .zip (and uppercase .ZIP) succeeds.
	zipRaw, err := MarshalAccountBundle(AccountFiles{
		DeviceJSON:   dev,
		SessionJSON:  sess,
		IdentityJSON: ident,
		SIDS:         sids,
	})
	if err != nil {
		t.Fatalf("MarshalAccountBundle: %v", err)
	}
	for _, zipName := range []string{"bundle.zip", "BUNDLE.ZIP"} {
		zp := write(zipName, zipRaw)
		got, err := ReadAccountBundleFiles([]string{zp})
		if err != nil {
			t.Fatalf("ReadAccountBundleFiles(%s): %v", zipName, err)
		}
		if !bytes.Equal(got.DeviceJSON, dev) ||
			!bytes.Equal(got.SessionJSON, sess) ||
			!bytes.Equal(got.IdentityJSON, ident) ||
			!bytes.Equal(got.SIDS, sids) {
			t.Fatalf("ReadAccountBundleFiles(%s) mismatch: %+v", zipName, got)
		}
	}

	// Single non-zip rejected.
	if _, err := ReadAccountBundleFiles([]string{devP}); err == nil {
		t.Error("ReadAccountBundleFiles accepted single non-zip file")
	}

	// >4 paths rejected.
	if _, err := ReadAccountBundleFiles([]string{devP, sessP, identP, sidsP, extraP}); err == nil {
		t.Error("ReadAccountBundleFiles accepted >4 paths")
	}

	// Loose 2 files (device.json + session.json).
	got2, err := ReadAccountBundleFiles([]string{devP, sessP})
	if err != nil {
		t.Fatalf("ReadAccountBundleFiles(2 files): %v", err)
	}
	if !bytes.Equal(got2.DeviceJSON, dev) || !bytes.Equal(got2.SessionJSON, sess) || len(got2.IdentityJSON) != 0 || len(got2.SIDS) != 0 {
		t.Fatalf("2-file mismatch: %+v", got2)
	}

	// Loose 3 files with legacy store.json alias + IC-Info.sids.
	got3, err := ReadAccountBundleFiles([]string{devP, storeP, sidsP})
	if err != nil {
		t.Fatalf("ReadAccountBundleFiles(3 files with store.json): %v", err)
	}
	if !bytes.Equal(got3.DeviceJSON, dev) || !bytes.Equal(got3.SessionJSON, sess) || !bytes.Equal(got3.SIDS, sids) {
		t.Fatalf("3-file store.json mismatch: %+v", got3)
	}

	// Loose 4 files (device.json, session.json, identity.json, IC-Info.sids).
	got4, err := ReadAccountBundleFiles([]string{devP, sessP, identP, sidsP})
	if err != nil {
		t.Fatalf("ReadAccountBundleFiles(4 files): %v", err)
	}
	if !bytes.Equal(got4.DeviceJSON, dev) ||
		!bytes.Equal(got4.SessionJSON, sess) ||
		!bytes.Equal(got4.IdentityJSON, ident) ||
		!bytes.Equal(got4.SIDS, sids) {
		t.Fatalf("4-file mismatch: %+v", got4)
	}

	// Duplicate loose files rejected.
	for name, paths := range map[string][]string{
		"dup_device":   {devP, devP, sessP},
		"dup_session":  {devP, sessP, sessP},
		"dup_store":    {devP, storeP, storeP},
		"dup_identity": {devP, sessP, identP, identP},
		"dup_sids":     {devP, sessP, sidsP, sidsP},
	} {
		if _, err := ReadAccountBundleFiles(paths); err == nil {
			t.Errorf("ReadAccountBundleFiles accepted %s", name)
		}
	}

	// Conflict: both session.json and store.json rejected.
	if _, err := ReadAccountBundleFiles([]string{devP, sessP, storeP}); err == nil {
		t.Error("ReadAccountBundleFiles accepted both session.json and store.json")
	}

	// Unexpected filename rejected.
	if _, err := ReadAccountBundleFiles([]string{devP, sessP, extraP}); err == nil {
		t.Error("ReadAccountBundleFiles accepted unexpected filename")
	}

	// Missing required file (e.g. device.json + identity.json without session.json).
	if _, err := ReadAccountBundleFiles([]string{devP, identP}); err == nil {
		t.Error("ReadAccountBundleFiles accepted missing session.json")
	}

	// Oversized loose file (>1 MiB) rejected.
	bigDir := t.TempDir()
	bigDevP := filepath.Join(bigDir, "device.json")
	if err := os.WriteFile(bigDevP, bytes.Repeat([]byte("a"), maxAccountBundleFileBytes+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAccountBundleFiles([]string{bigDevP, sessP}); err == nil {
		t.Error("ReadAccountBundleFiles accepted oversized loose file")
	}

	// Combined loose files exceeding 2 MiB total uncompressed limit rejected.
	totDir := t.TempDir()
	chunk800K := bytes.Repeat([]byte("a"), 800<<10)
	totDev := filepath.Join(totDir, "device.json")
	totSess := filepath.Join(totDir, "session.json")
	totIdent := filepath.Join(totDir, "identity.json")
	for p, b := range map[string][]byte{totDev: chunk800K, totSess: chunk800K, totIdent: chunk800K} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ReadAccountBundleFiles([]string{totDev, totSess, totIdent}); err == nil {
		t.Error("ReadAccountBundleFiles accepted combined loose files exceeding total limit")
	}

	// Oversized zip (>2 MiB) rejected.
	bigZipP := write("oversized.zip", make([]byte, maxAccountBundleZipBytes+1))
	if _, err := ReadAccountBundleFiles([]string{bigZipP}); err == nil {
		t.Error("ReadAccountBundleFiles accepted oversized zip file")
	}

	// Directory paths rejected (both loose directory named device.json and .zip directory).
	dirSub := t.TempDir()
	dirAsDev := filepath.Join(dirSub, "device.json")
	if err := os.Mkdir(dirAsDev, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAccountBundleFiles([]string{dirAsDev, sessP}); err == nil {
		t.Error("ReadAccountBundleFiles accepted directory named device.json")
	}
	dirAsZip := filepath.Join(dirSub, "bundle.zip")
	if err := os.Mkdir(dirAsZip, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAccountBundleFiles([]string{dirAsZip}); err == nil {
		t.Error("ReadAccountBundleFiles accepted directory named bundle.zip")
	}

	// Encrypted envelope in loose file rejected.
	encDir := t.TempDir()
	encSessP := filepath.Join(encDir, "session.json")
	if err := os.WriteFile(encSessP, enc, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadAccountBundleFiles([]string{devP, encSessP}); err == nil {
		t.Error("ReadAccountBundleFiles accepted encrypted session.json")
	}
}
