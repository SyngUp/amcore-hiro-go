package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/SyngUp/amcore-hiro-go/account"
)

const cliTestSyntheticContainerHex = "0000000100000021000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f200f1e2d3c4b5a69788796a5b4c3d2e1f0695928aef10819470385470c4662fcde18202f045e459132951c26952de44b534f682beeed38bf7b2b3f7a89f609f2068def53856dc60b4dcdac7fb2ae9643576dbd547b4109e033a9e85ec2bfbaf3f1a96485329121768f76a43ba67104739e4ded6882a7fee61a4682762d293a6764a611c47916324cc27ddbae33bb1f471c82e4a73396a62a8a36e063a0dd41cb339be1e1792b4a0ef21931351fa36ae183a34a20dd94fcd77f06639948c16ded3a9ea2f33a49a480cb4f55ec018c3367a1a7eda7ca2b6418a4fc7c37e91cb8b898d4969ffc10853d5fa742787354942384754f585ec2bbb13ad3f1f16246ad1555aac84fb9fa2f33676b2608cc2836474e3a5d6eacd054e0267d8875a2d2ba32b2ba7796328d4827b99332da3bd677fde16e48779711600b2d42402bc9a2cd1190c7f9814e03912e72239002dc60437f013e023939642a34f66f2c4cf5d35303a7d5a0718434bda95b981d860dcf18394166dd0762a1e20ee12e54d35e98cf29580780bde90b06164b8a99f5618c921c37a9c049281e8a4dc9d0fbae7e0aec65927aaef2b282cbf87287355f2b61702acee53138efc530643faeff882990e41d94c292e9c1b596b9cda4c2fb2776e0b9b5132557b3"

func buildCLITestSQLite(tableName, ddl string, vals []any) []byte {
	const pageSize = 4096
	appendVarint := func(dst []byte, v uint64) []byte {
		var tmp [9]byte
		n := 0
		tmp[n] = byte(v & 0x7f)
		n++
		v >>= 7
		for v > 0 {
			tmp[n] = byte(v&0x7f) | 0x80
			n++
			v >>= 7
		}
		for i := n - 1; i >= 0; i-- {
			dst = append(dst, tmp[i])
		}
		return dst
	}
	encodeRec := func(cols []any) []byte {
		var hdr, body []byte
		for _, c := range cols {
			switch x := c.(type) {
			case int64:
				switch x {
				case 0:
					hdr = appendVarint(hdr, 8)
				case 1:
					hdr = appendVarint(hdr, 9)
				default:
					hdr = appendVarint(hdr, 6)
					var b [8]byte
					binary.BigEndian.PutUint64(b[:], uint64(x))
					body = append(body, b[:]...)
				}
			case float64:
				hdr = appendVarint(hdr, 7)
				var b [8]byte
				binary.BigEndian.PutUint64(b[:], math.Float64bits(x))
				body = append(body, b[:]...)
			case string:
				raw := []byte(x)
				hdr = appendVarint(hdr, uint64(len(raw)*2+13))
				body = append(body, raw...)
			}
		}
		hdrLen := uint64(len(hdr) + 1)
		for {
			lb := appendVarint(nil, hdrLen)
			if uint64(len(lb)+len(hdr)) == hdrLen {
				return append(append(lb, hdr...), body...)
			}
			hdrLen = uint64(len(lb) + len(hdr))
		}
	}
	makeLeaf := func(hdrOff int, rec []byte) []byte {
		pg := make([]byte, pageSize)
		var cell []byte
		cell = appendVarint(cell, uint64(len(rec)))
		cell = appendVarint(cell, 1)
		cell = append(cell, rec...)
		pg[hdrOff] = 0x0d
		binary.BigEndian.PutUint16(pg[hdrOff+3:hdrOff+5], 1)
		off := pageSize - len(cell)
		copy(pg[off:], cell)
		binary.BigEndian.PutUint16(pg[hdrOff+5:hdrOff+7], uint16(off))
		binary.BigEndian.PutUint16(pg[hdrOff+8:hdrOff+10], uint16(off))
		return pg
	}
	p1 := makeLeaf(100, encodeRec([]any{"table", tableName, tableName, int64(2), ddl}))
	copy(p1[0:16], "SQLite format 3\x00")
	binary.BigEndian.PutUint16(p1[16:18], pageSize)
	p1[18] = 1
	p1[19] = 1
	p1[21] = 64
	p1[22] = 32
	p1[23] = 32
	binary.BigEndian.PutUint32(p1[28:32], 2)
	binary.BigEndian.PutUint32(p1[40:44], 1)
	binary.BigEndian.PutUint32(p1[44:48], 4)
	binary.BigEndian.PutUint32(p1[56:60], 1)
	return append(p1, makeLeaf(0, encodeRec(vals))...)
}

func TestCmdDeviceMigrateWrapper(t *testing.T) {
	if cliTestSyntheticContainerHex == "" {
		t.Skip("container hex populated in next edit")
	}
	base := t.TempDir()
	src := filepath.Join(base, "source")
	dst := filepath.Join(base, "state")
	if err := os.MkdirAll(filepath.Join(src, "mpl_db"), 0o700); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	payloadRaw, _ := json.Marshal(map[string]any{"dsid": "12345", "iat": 1, "exp": 1})
	jwt := "e30." + base64.RawURLEncoding.EncodeToString(payloadRaw) + ".synthetic"
	for name, val := range map[string]string{
		"ANDROID_ID":    "0123456789abcdef",
		"STOREFRONT_ID": "143462",
		"DEV_TOKEN":     jwt,
		"MEDIA_TOKEN":   "synthetic-media-token",
	} {
		if err := os.WriteFile(filepath.Join(src, name), []byte(val), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	containerBytes, err := hex.DecodeString(cliTestSyntheticContainerHex)
	if err != nil {
		t.Fatalf("decode hex: %v", err)
	}
	_ = os.WriteFile(filepath.Join(src, "adi.pb"), containerBytes, 0o600)
	_ = os.WriteFile(filepath.Join(src, "IC-Info.sids"), []byte("synthetic-sids"), 0o600)
	_ = os.WriteFile(filepath.Join(src, "mpl_db", "accounts.sqlitedb"),
		buildCLITestSQLite("account", "CREATE TABLE account (dsid INTEGER, storeFront TEXT, accountFlags TEXT, id TEXT, active INTEGER)",
			[]any{int64(12345), "143462", "{}", "a@example.invalid", int64(1)}), 0o600)
	_ = os.WriteFile(filepath.Join(src, "mpl_db", "kvs.sqlitedb"),
		buildCLITestSQLite("value", "CREATE TABLE value (key TEXT, value TEXT)",
			[]any{"Account.XToken:12345", strings.Repeat("x", 52)}), 0o600)
	_ = os.WriteFile(filepath.Join(src, "mpl_db", "cookies.sqlitedb"),
		buildCLITestSQLite("cookies", "CREATE TABLE cookies (name TEXT, value TEXT, domain TEXT, path TEXT, expire_time REAL)",
			[]any{"c0", "v0", ".apple.com", "/", float64(100)}), 0o600)

	// 1. JSON mode with expired DEV_TOKEN -> pure JSON on stdout, warning on stderr.
	var stdout, stderr bytes.Buffer
	if err := cmdDeviceMigrateWrapper([]string{src, "--state", dst, "--json"}, &stdout, &stderr); err != nil {
		t.Fatalf("cmdDeviceMigrateWrapper(--json): %v", err)
	}
	var res account.WrapperMigrateResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("unmarshal stdout JSON: %v\nraw: %s", err, stdout.String())
	}
	if !res.Verified || res.Precheck.State != "active" || res.CookieCount != 1 {
		t.Fatalf("unexpected CLI JSON result: %+v", res)
	}
	if !strings.Contains(stderr.String(), "expired") {
		t.Fatalf("expected expiry warning on stderr, got %q", stderr.String())
	}

	// 2. Existing dir rejected without --overwrite.
	stdout.Reset()
	stderr.Reset()
	if err := cmdDeviceMigrateWrapper([]string{src, "--state", dst}, &stdout, &stderr); err == nil {
		t.Fatal("expected error when overwriting without --overwrite")
	}

	// 3. Text mode with --overwrite succeeds.
	stdout.Reset()
	stderr.Reset()
	if err := cmdDeviceMigrateWrapper([]string{src, "--state", dst, "--overwrite"}, &stdout, &stderr); err != nil {
		t.Fatalf("cmdDeviceMigrateWrapper(--overwrite): %v", err)
	}
	wantLine := "device migrate-wrapper: verified=yes | precheck=active (source=session) | subscriptionStatus=inferred\n"
	if stdout.String() != wantLine {
		t.Fatalf("stdout = %q, want %q", stdout.String(), wantLine)
	}
}
