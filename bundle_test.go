package amcore

import (
	"archive/zip"
	"bytes"
	"os"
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
