package account

import (
	"bytes"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// ---- Pure-Go minimal SQLite 3 fixture builder (standard, overflow, interior, WAL) ----

type testSQLiteTable struct {
	name string
	ddl  string
	rows []testSQLiteRow
}

type testSQLiteRow struct {
	rowid int64
	vals  []any
}

func appendSQLiteVarint(dst []byte, v uint64) []byte {
	if v > 0x00ffffffffffffff {
		var buf [9]byte
		buf[8] = byte(v)
		v >>= 8
		for i := 7; i >= 0; i-- {
			buf[i] = byte(v&0x7f) | 0x80
			v >>= 7
		}
		return append(dst, buf[:]...)
	}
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

func encodeSQLiteRecord(vals []any) []byte {
	var hdr, body []byte
	for _, v := range vals {
		switch x := v.(type) {
		case nil:
			hdr = appendSQLiteVarint(hdr, 0)
		case int:
			hdr, body = encodeSQLiteInt(hdr, body, int64(x))
		case int64:
			hdr, body = encodeSQLiteInt(hdr, body, x)
		case float64:
			hdr = appendSQLiteVarint(hdr, 7)
			var b [8]byte
			binary.BigEndian.PutUint64(b[:], math.Float64bits(x))
			body = append(body, b[:]...)
		case string:
			raw := []byte(x)
			hdr = appendSQLiteVarint(hdr, uint64(len(raw)*2+13))
			body = append(body, raw...)
		case []byte:
			hdr = appendSQLiteVarint(hdr, uint64(len(x)*2+12))
			body = append(body, x...)
		default:
			panic("unsupported test sqlite type")
		}
	}
	// Header length includes the header-length varint itself.
	hdrLen := uint64(len(hdr) + 1)
	for {
		var lenBuf []byte
		lenBuf = appendSQLiteVarint(lenBuf, hdrLen)
		if uint64(len(lenBuf)+len(hdr)) == hdrLen {
			return append(append(lenBuf, hdr...), body...)
		}
		hdrLen = uint64(len(lenBuf) + len(hdr))
	}
}

func encodeSQLiteInt(hdr, body []byte, v int64) ([]byte, []byte) {
	switch {
	case v == 0:
		return appendSQLiteVarint(hdr, 8), body
	case v == 1:
		return appendSQLiteVarint(hdr, 9), body
	case v >= -128 && v <= 127:
		return appendSQLiteVarint(hdr, 1), append(body, byte(v))
	case v >= -32768 && v <= 32767:
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(v))
		return appendSQLiteVarint(hdr, 2), append(body, b[:]...)
	case v >= -8388608 && v <= 8388607:
		return appendSQLiteVarint(hdr, 3), append(body, byte(v>>16), byte(v>>8), byte(v))
	case v >= math.MinInt32 && v <= math.MaxInt32:
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(v))
		return appendSQLiteVarint(hdr, 4), append(body, b[:]...)
	default:
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(v))
		return appendSQLiteVarint(hdr, 6), append(body, b[:]...)
	}
}

type testSQLiteBuilder struct {
	pageSize int
	pages    [][]byte
}

func newTestSQLiteBuilder(pageSize int) *testSQLiteBuilder {
	b := &testSQLiteBuilder{pageSize: pageSize}
	b.allocPage() // page 1 = sqlite_master
	return b
}

func (b *testSQLiteBuilder) allocPage() uint32 {
	b.pages = append(b.pages, make([]byte, b.pageSize))
	return uint32(len(b.pages))
}

func (b *testSQLiteBuilder) makeLeafCell(rowid int64, payload []byte) []byte {
	u := b.pageSize
	x := u - 35
	m := ((u - 12) * 32 / 255) - 23
	local := len(payload)
	var ovfFirst uint32
	if len(payload) > x {
		k := m + ((len(payload) - m) % (u - 4))
		if k <= x {
			local = k
		} else {
			local = m
		}
		rem := payload[local:]
		var prevPg uint32
		for len(rem) > 0 {
			pgNum := b.allocPage()
			if ovfFirst == 0 {
				ovfFirst = pgNum
			}
			if prevPg != 0 {
				binary.BigEndian.PutUint32(b.pages[prevPg-1][0:4], pgNum)
			}
			chunk := u - 4
			if len(rem) < chunk {
				chunk = len(rem)
			}
			copy(b.pages[pgNum-1][4:4+chunk], rem[:chunk])
			rem = rem[chunk:]
			prevPg = pgNum
		}
	}
	var cell []byte
	cell = appendSQLiteVarint(cell, uint64(len(payload)))
	cell = appendSQLiteVarint(cell, uint64(rowid))
	cell = append(cell, payload[:local]...)
	if ovfFirst != 0 {
		var p [4]byte
		binary.BigEndian.PutUint32(p[:], ovfFirst)
		cell = append(cell, p[:]...)
	}
	return cell
}

func (b *testSQLiteBuilder) writeLeafPage(pgNum uint32, hdrOff int, cells [][]byte) {
	pg := b.pages[pgNum-1]
	pg[hdrOff] = 0x0d
	binary.BigEndian.PutUint16(pg[hdrOff+3:hdrOff+5], uint16(len(cells)))
	contentOff := b.pageSize
	for i, cell := range cells {
		contentOff -= len(cell)
		copy(pg[contentOff:contentOff+len(cell)], cell)
		binary.BigEndian.PutUint16(pg[hdrOff+8+i*2:hdrOff+8+i*2+2], uint16(contentOff))
	}
	if contentOff == 65536 {
		contentOff = 0
	}
	binary.BigEndian.PutUint16(pg[hdrOff+5:hdrOff+7], uint16(contentOff))
}

func (b *testSQLiteBuilder) buildTable(rows []testSQLiteRow) uint32 {
	// Partition cells across one or more leaf pages.
	type leaf struct {
		pgNum  uint32
		maxKey int64
	}
	var leaves []leaf
	var curCells [][]byte
	curUsed := 8
	var lastKey int64

	flush := func() {
		pgNum := b.allocPage()
		b.writeLeafPage(pgNum, 0, curCells)
		leaves = append(leaves, leaf{pgNum: pgNum, maxKey: lastKey})
		curCells = nil
		curUsed = 8
	}

	for i, r := range rows {
		rid := r.rowid
		if rid == 0 {
			rid = int64(i + 1)
		}
		cell := b.makeLeafCell(rid, encodeSQLiteRecord(r.vals))
		if len(curCells) > 0 && curUsed+2+len(cell) > b.pageSize {
			flush()
		}
		curCells = append(curCells, cell)
		curUsed += 2 + len(cell)
		lastKey = rid
	}
	if len(leaves) == 0 || len(curCells) > 0 {
		flush()
	}
	if len(leaves) == 1 {
		return leaves[0].pgNum
	}
	// Build interior root page pointing to all leaves.
	root := b.allocPage()
	pg := b.pages[root-1]
	pg[0] = 0x05
	childCount := len(leaves) - 1
	binary.BigEndian.PutUint16(pg[3:5], uint16(childCount))
	binary.BigEndian.PutUint32(pg[8:12], leaves[len(leaves)-1].pgNum)
	contentOff := b.pageSize
	for i := 0; i < childCount; i++ {
		var cell []byte
		var lp [4]byte
		binary.BigEndian.PutUint32(lp[:], leaves[i].pgNum)
		cell = append(cell, lp[:]...)
		cell = appendSQLiteVarint(cell, uint64(leaves[i].maxKey))
		contentOff -= len(cell)
		copy(pg[contentOff:contentOff+len(cell)], cell)
		binary.BigEndian.PutUint16(pg[12+i*2:12+i*2+2], uint16(contentOff))
	}
	binary.BigEndian.PutUint16(pg[5:7], uint16(contentOff))
	return root
}

func buildTestSQLiteDB(pageSize int, tables []testSQLiteTable) []byte {
	b := newTestSQLiteBuilder(pageSize)
	var masterCells [][]byte
	for i, tbl := range tables {
		root := b.buildTable(tbl.rows)
		rec := encodeSQLiteRecord([]any{"table", tbl.name, tbl.name, int64(root), tbl.ddl})
		masterCells = append(masterCells, b.makeLeafCell(int64(i+1), rec))
	}
	b.writeLeafPage(1, 100, masterCells)
	// Write 100-byte SQLite header on page 1.
	p1 := b.pages[0]
	copy(p1[0:16], sqliteHeaderMagic)
	if pageSize == 65536 {
		binary.BigEndian.PutUint16(p1[16:18], 1)
	} else {
		binary.BigEndian.PutUint16(p1[16:18], uint16(pageSize))
	}
	p1[18] = 1
	p1[19] = 1
	p1[21] = 64
	p1[22] = 32
	p1[23] = 32
	binary.BigEndian.PutUint32(p1[28:32], uint32(len(b.pages)))
	binary.BigEndian.PutUint32(p1[40:44], 1)
	binary.BigEndian.PutUint32(p1[44:48], 4)
	binary.BigEndian.PutUint32(p1[56:60], 1) // UTF-8

	out := make([]byte, 0, len(b.pages)*pageSize)
	for _, p := range b.pages {
		out = append(out, p...)
	}
	return out
}

type testWALFrame struct {
	pageNum uint32
	dbSize  uint32
	data    []byte
	salt1   uint32
	salt2   uint32
}

func buildTestWAL(pageSize int, bigEndian bool, salt1, salt2 uint32, frames []testWALFrame) []byte {
	hdr := make([]byte, 32)
	if bigEndian {
		binary.BigEndian.PutUint32(hdr[0:4], 0x377f0683)
	} else {
		binary.BigEndian.PutUint32(hdr[0:4], 0x377f0682)
	}
	binary.BigEndian.PutUint32(hdr[4:8], 3007000)
	binary.BigEndian.PutUint32(hdr[8:12], uint32(pageSize))
	binary.BigEndian.PutUint32(hdr[12:16], 1)
	binary.BigEndian.PutUint32(hdr[16:20], salt1)
	binary.BigEndian.PutUint32(hdr[20:24], salt2)
	s0, s1 := walChecksumBytes(hdr[0:24], 0, 0, bigEndian)
	binary.BigEndian.PutUint32(hdr[24:28], s0)
	binary.BigEndian.PutUint32(hdr[28:32], s1)

	out := append([]byte(nil), hdr...)
	for _, fr := range frames {
		fh := make([]byte, 24)
		binary.BigEndian.PutUint32(fh[0:4], fr.pageNum)
		binary.BigEndian.PutUint32(fh[4:8], fr.dbSize)
		fs1, fs2 := fr.salt1, fr.salt2
		if fs1 == 0 && fs2 == 0 {
			fs1, fs2 = salt1, salt2
		}
		binary.BigEndian.PutUint32(fh[8:12], fs1)
		binary.BigEndian.PutUint32(fh[12:16], fs2)
		s0, s1 = walChecksumBytes(fh[0:8], s0, s1, bigEndian)
		s0, s1 = walChecksumBytes(fr.data, s0, s1, bigEndian)
		binary.BigEndian.PutUint32(fh[16:20], s0)
		binary.BigEndian.PutUint32(fh[20:24], s1)
		out = append(out, fh...)
		out = append(out, fr.data...)
	}
	return out
}

// ---- Fixture helpers ----

func makeSyntheticWrapperJWT(dsid string, exp float64) string {
	payloadMap := map[string]any{
		"dsid": dsid,
		"iat":  1,
		"exp":  exp,
	}
	raw, _ := json.Marshal(payloadMap)
	return "e30." + base64.RawURLEncoding.EncodeToString(raw) + ".synthetic"
}

func makeSyntheticWrapperSIDS() []byte {
	// Minimal non-empty SIDS blob for tests.
	return []byte("synthetic-sids-blob-0123456789abcdef")
}

func buildSyntheticWrapperContainer(t *testing.T, aid string) ([]byte, wrapperFields) {
	t.Helper()
	prefix := make([]byte, 33)
	for i := range prefix {
		prefix[i] = byte(i)
	}
	iv, _ := hex.DecodeString("0f1e2d3c4b5a69788796a5b4c3d2e1f0")
	v, err := wrapperVFromAID(aid)
	if err != nil {
		t.Fatalf("wrapperVFromAID: %v", err)
	}
	buf := wrapperTPre
	for i := 0; i < 18; i++ {
		buf[i] ^= v[i]
	}
	for i, b := range prefix {
		buf[18+i] ^= b
	}
	for i := 0; i < 26; i++ {
		buf[i] ^= wrapperMask26[i]
	}
	state := wrapperDiffuseState(wrapperInitState(buf[:], 26+len(prefix), wrapperA2[:], wrapperB2[:], wrapperC2[:], 319), 1276)
	tables := append([]byte(nil), wrapperTablesInit[:]...)
	beforeFT, err := wrapperMutateB(state, tables)
	if err != nil {
		t.Fatalf("wrapperMutateB: %v", err)
	}
	folded := wrapperFoldStatePlus83(wrapperFoldTables(beforeFT, tables), state)
	copy(buf[:16], wrapperMixStageC(folded))

	md5_1 := md5.Sum(wrapperXcyc(buf[:255], wrapperMCA80[:]))
	cb80_2 := wrapperXcyc(wrapperXcyc(md5_1[:], wrapperMCA80[:]), wrapperM5FCF0[:])
	cb80_3 := wrapperXcyc(cb80_2, wrapperM5FFD8[:])
	ca50In := append(append(append([]byte(nil), wrapperP1[:]...), wrapperXcyc(cb80_3, wrapperMCA80[:])...), wrapperP2[:]...)
	ca50 := md5.Sum(ca50In)
	ca60, err := wrapperDeriveCA60(cb80_2)
	if err != nil {
		t.Fatalf("wrapperDeriveCA60: %v", err)
	}

	want := wrapperFields{
		f1: ProfileStore,
		f2: make([]byte, 60),
		f3: make([]byte, 272),
		f4: make([]byte, 32),
		f5: make([]byte, 8),
	}
	for i := range want.f2 {
		want.f2[i] = byte(i)
	}
	for i := range want.f3 {
		want.f3[i] = byte(i)
	}
	for i := range want.f4 {
		want.f4[i] = byte(i)
	}
	for i := range want.f5 {
		want.f5[i] = byte(i)
	}

	var body []byte
	appendTLV := func(tag uint32, val []byte) {
		var h [8]byte
		binary.BigEndian.PutUint32(h[0:4], tag)
		binary.BigEndian.PutUint32(h[4:8], uint32(len(val)))
		body = append(body, h[:]...)
		body = append(body, val...)
	}
	var f1b [8]byte
	binary.BigEndian.PutUint64(f1b[:], want.f1)
	appendTLV(0x34203837, f1b[:])
	appendTLV(0x20356520, want.f2)
	appendTLV(0x63332035, want.f3)
	appendTLV(0x320A3030, want.f4)
	appendTLV(0x8F72B01C, want.f5)

	var hdr [12]byte
	binary.BigEndian.PutUint32(hdr[0:4], 1)
	binary.BigEndian.PutUint32(hdr[4:8], 0x30392033)
	binary.BigEndian.PutUint32(hdr[8:12], uint32(len(body)))
	plain := append(hdr[:], body...)
	if rem := len(plain) % 16; rem != 0 {
		plain = append(plain, make([]byte, 16-rem)...)
	}

	kTrue := wrapperDeriveAESKey(ca60)
	ct := make([]byte, 0, len(plain))
	prev := iv
	for off := 0; off < len(plain); off += 16 {
		var xored [16]byte
		for j := 0; j < 16; j++ {
			xored[j] = plain[off+j] ^ prev[j]
		}
		blk, err := aesBlockEncrypt(kTrue[:], xored[:])
		if err != nil {
			t.Fatalf("aesBlockEncrypt: %v", err)
		}
		ct = append(ct, blk...)
		prev = blk
	}

	var pktHdr [8]byte
	binary.BigEndian.PutUint32(pktHdr[0:4], 1)
	binary.BigEndian.PutUint32(pktHdr[4:8], uint32(len(prefix)))
	headerBody := append(append(append(pktHdr[:], prefix...), iv...), ct...)
	s1 := sha1.Sum(headerBody[4:])
	encHead, err := aesBlockEncrypt(ca50[:], s1[:16])
	if err != nil {
		t.Fatalf("aesBlockEncrypt tail: %v", err)
	}
	packet := append(append(headerBody, encHead...), s1[16:20]...)
	return packet, want
}

func makeWrapperFixtureDir(t *testing.T, root string, realContainer bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "mpl_db"), 0o700); err != nil {
		t.Fatalf("mkdir fixture: %v", err)
	}
	aid := "0123456789abcdef"
	files := map[string]string{
		"ANDROID_ID":    aid,
		"STOREFRONT_ID": "143462",
		"DEV_TOKEN":     makeSyntheticWrapperJWT("12345", 4102444800),
		"MEDIA_TOKEN":   "synthetic-media-token",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	var containerBytes []byte
	if realContainer {
		containerBytes, _ = buildSyntheticWrapperContainer(t, aid)
	} else {
		containerBytes = []byte("synthetic-container")
	}
	if err := os.WriteFile(filepath.Join(root, "adi.pb"), containerBytes, 0o600); err != nil {
		t.Fatalf("write adi.pb: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "IC-Info.sids"), makeSyntheticWrapperSIDS(), 0o600); err != nil {
		t.Fatalf("write IC-Info.sids: %v", err)
	}

	accountsDB := buildTestSQLiteDB(4096, []testSQLiteTable{{
		name: "account",
		ddl:  "CREATE TABLE account (dsid INTEGER, storeFront TEXT, accountFlags TEXT, id TEXT, active INTEGER)",
		rows: []testSQLiteRow{{
			rowid: 1,
			vals:  []any{int64(12345), "143462", "{}", "synthetic@example.invalid", int64(1)},
		}},
	}})
	if err := os.WriteFile(filepath.Join(root, "mpl_db", "accounts.sqlitedb"), accountsDB, 0o600); err != nil {
		t.Fatalf("write accounts.sqlitedb: %v", err)
	}

	kvsDB := buildTestSQLiteDB(4096, []testSQLiteTable{{
		name: "value",
		ddl:  "CREATE TABLE value (key TEXT, value TEXT)",
		rows: []testSQLiteRow{{
			rowid: 1,
			vals:  []any{"Account.XToken:12345", strings.Repeat("x", 52)},
		}},
	}})
	if err := os.WriteFile(filepath.Join(root, "mpl_db", "kvs.sqlitedb"), kvsDB, 0o600); err != nil {
		t.Fatalf("write kvs.sqlitedb: %v", err)
	}

	cookiesDB := buildTestSQLiteDB(4096, []testSQLiteTable{{
		name: "cookies",
		ddl:  "CREATE TABLE cookies (name TEXT, value TEXT, domain TEXT, path TEXT, expire_time REAL)",
		rows: []testSQLiteRow{
			{rowid: 1, vals: []any{"cookie0", "synthetic", ".example.invalid", "/", float64(0)}},
			{rowid: 2, vals: []any{"cookie1", "synthetic", ".example.invalid", "/", float64(-1)}},
			{rowid: 3, vals: []any{"cookie2", "synthetic", ".example.invalid", "/", float64(100)}},
			{rowid: 4, vals: []any{"cookie3", "synthetic", ".example.invalid", "/", float64(1e11)}},
		},
	}})
	if err := os.WriteFile(filepath.Join(root, "mpl_db", "cookies.sqlitedb"), cookiesDB, 0o600); err != nil {
		t.Fatalf("write cookies.sqlitedb: %v", err)
	}
}

func syntheticDecodedFields() wrapperFields {
	return wrapperFields{
		f1: ProfileStore,
		f2: make([]byte, 60),
		f3: make([]byte, 272),
		f4: make([]byte, 32),
		f5: make([]byte, 8),
	}
}

func withStubWrapperDecode(t *testing.T, fn func([]byte, string) (wrapperFields, error)) {
	t.Helper()
	orig := wrapperDecodeFlow
	wrapperDecodeFlow = fn
	t.Cleanup(func() { wrapperDecodeFlow = orig })
}

// ---- Golden Vector Tests (matching Hiro 9b9f354 tests/test_wrapper_migrate.py) ----

func TestWrapperGoldenVectors(t *testing.T) {
	vCases := []struct {
		aid  string
		want string
	}{
		{strings.Repeat("0", 16), "4b2cdedf4dd1aaf0a7de2a37804eb023959e4383"},
		{strings.Repeat("f", 16), "502262745d11a05db8717d5328e215b44af2bd33"},
		{strings.Repeat("1", 16), "8690b253574b06c5546bcedc5d77628cd4451bcf"},
	}
	for _, tc := range vCases {
		got, err := wrapperVFromAID(tc.aid)
		if err != nil {
			t.Fatalf("wrapperVFromAID(%q): %v", tc.aid, err)
		}
		if hx := hex.EncodeToString(got); hx != tc.want {
			t.Fatalf("wrapperVFromAID(%q) = %s, want %s", tc.aid, hx, tc.want)
		}
	}
	if _, err := wrapperVFromAID("short"); err == nil {
		t.Fatal("wrapperVFromAID accepted short aid")
	}
	if _, err := wrapperVFromAID("zzzzzzzzzzzzzzzz"); err == nil {
		t.Fatal("wrapperVFromAID accepted non-hex aid")
	}
	if _, err := wrapperRunFlow([]byte("invalid"), strings.Repeat("0", 16)); err == nil {
		t.Fatal("wrapperRunFlow accepted invalid packet")
	}

	cb1, _ := hex.DecodeString("00112233445566778899aabbccddeeff")
	cb2, _ := hex.DecodeString("fedcba98765432100123456789abcdef")
	ca60, err := wrapperDeriveCA60(cb1)
	if err != nil {
		t.Fatalf("wrapperDeriveCA60(cb1): %v", err)
	}
	if hx := hex.EncodeToString(ca60); hx != "b4ad5564ca4283b8bbfbd0d26e977941" {
		t.Fatalf("derive_ca60(cb1) = %s", hx)
	}
	ca60b, err := wrapperDeriveCA60(cb2)
	if err != nil {
		t.Fatalf("wrapperDeriveCA60(cb2): %v", err)
	}
	if hx := hex.EncodeToString(ca60b); hx != "f1df411b5b3755161e4556f3dae2a836" {
		t.Fatalf("derive_ca60(cb2) = %s", hx)
	}
	if _, err := wrapperDeriveCA60([]byte("short")); err == nil {
		t.Fatal("wrapperDeriveCA60 accepted short input")
	}

	iv, _ := hex.DecodeString("0f1e2d3c4b5a69788796a5b4c3d2e1f0")
	ct := make([]byte, 48)
	for i := range ct {
		ct[i] = byte(i)
	}
	xf, err := wrapperXformCT(ca60, iv, ct)
	if err != nil {
		t.Fatalf("wrapperXformCT: %v", err)
	}
	wantXF := "dfbdfd9a60222db91a04ef00b7094bbb8308346ed95d4e406d4bf736a6ef5cf6afd5ce5f2d02683e25559fc967cd42ea"
	if hx := hex.EncodeToString(xf); hx != wantXF {
		t.Fatalf("xform_ct = %s, want %s", hx, wantXF)
	}
	for _, bad := range []struct{ a, b, c []byte }{
		{[]byte("short"), iv, ct},
		{ca60, []byte("short"), ct},
		{ca60, iv, nil},
		{ca60, iv, []byte("123")},
	} {
		if _, err := wrapperXformCT(bad.a, bad.b, bad.c); err == nil {
			t.Fatal("wrapperXformCT accepted invalid length")
		}
	}

	st := make([]byte, 319)
	for i := range st {
		st[i] = byte((i*37 + 11) & 0xFF)
	}
	tb := append([]byte(nil), wrapperTablesInit[:]...)
	bft, err := wrapperMutateB(st, tb)
	if err != nil {
		t.Fatalf("wrapperMutateB: %v", err)
	}
	if hx := hex.EncodeToString(bft); hx != "cb2af7c8d63dfe218d8fa4e1d8652aa5" {
		t.Fatalf("before_ft = %s", hx)
	}
	stSum := sha256.Sum256(st)
	if hx := hex.EncodeToString(stSum[:]); hx != "3052b01c784c3f66eb2e337880f992416a70ed0a1d5202de063d53f35a77e356" {
		t.Fatalf("mutated state sha256 = %s", hx)
	}
	tbSum := sha256.Sum256(tb)
	if hx := hex.EncodeToString(tbSum[:]); hx != "1998c580b0bdc5443f1672965d308874ae114b6a9d6f963484343be9a77f332c" {
		t.Fatalf("mutated tables sha256 = %s", hx)
	}
	if hx := hex.EncodeToString(wrapperMixStageC(bft)); hx != "a7aeab0d155d707b2650962cd0b5db15" {
		t.Fatalf("mix_stage_c = %s", hx)
	}

	diffCases := []struct {
		a, b, c, d, want byte
	}{
		{0, 0, 0, 0, 203},
		{255, 255, 255, 255, 34},
		{0x12, 0x34, 0x56, 0x78, 227},
		{0x83, 0x7D, 0x01, 0xFE, 83},
	}
	for _, tc := range diffCases {
		if got := wrapperDiffuseByte(tc.a, tc.b, tc.c, tc.d); got != tc.want {
			t.Fatalf("diffuse_byte(%d,%d,%d,%d) = %d, want %d", tc.a, tc.b, tc.c, tc.d, got, tc.want)
		}
	}

	vst := make([]byte, 328)
	for i := range vst {
		vst[i] = byte((i*53 + 17) & 0xFF)
	}
	r1s, r1a, r1b, r1seed := wrapperMixFirst(vst)
	wantR1 := []string{"512a84a7bd6dcb97", "fec6b4651e0137af", "df7aae478e8c6302", "9ec9a7baacf1ab72"}
	for idx, buf := range [][]byte{r1s, r1a, r1b, r1seed} {
		sum := sha256.Sum256(buf)
		if got := hex.EncodeToString(sum[:])[:16]; got != wantR1[idx] {
			t.Fatalf("mix_first[%d] sha256[:16] = %s, want %s", idx, got, wantR1[idx])
		}
	}
	if hx := hex.EncodeToString(r1seed); hx != "6c1e9500576ff21c712aa24d8aa80310f63b811050c2d3e0d050" {
		t.Fatalf("mix_first seed = %s", hx)
	}

	r2s, r2a, r2b, r2seed := wrapperMixSecond(vst)
	wantR2 := []string{"11a716a3caa8f68a", "8551c3b60682d9ca", "88bd3aed58e5ba76", "7b3a5449f96e2242"}
	for idx, buf := range [][]byte{r2s, r2a, r2b, r2seed} {
		sum := sha256.Sum256(buf)
		if got := hex.EncodeToString(sum[:])[:16]; got != wantR2[idx] {
			t.Fatalf("mix_second[%d] sha256[:16] = %s, want %s", idx, got, wantR2[idx])
		}
	}
	if hx := hex.EncodeToString(r2seed); hx != "29000000000000000000000000000000fb0c4a5642dc1932e682" {
		t.Fatalf("mix_second seed = %s", hx)
	}
}

func TestWrapperSyntheticContainerRoundTripAndTamper(t *testing.T) {
	aid := "0123456789abcdef"
	packet, want := buildSyntheticWrapperContainer(t, aid)
	pktSum := sha256.Sum256(packet)
	if hx := hex.EncodeToString(pktSum[:]); hx != "dee4e07dd40165d15d93fc815a0c0cd09f6933b5d5b7e4841ddb1525a8152b3d" {
		t.Fatalf("synthetic packet sha256 = %s", hx)
	}

	got, err := wrapperRunFlow(packet, aid)
	if err != nil {
		t.Fatalf("wrapperRunFlow: %v", err)
	}
	if got.f1 != want.f1 || !bytes.Equal(got.f2, want.f2) || !bytes.Equal(got.f3, want.f3) ||
		!bytes.Equal(got.f4, want.f4) || !bytes.Equal(got.f5, want.f5) {
		t.Fatal("decoded container fields mismatch")
	}

	tampered := append([]byte(nil), packet...)
	tampered[len(tampered)-1] ^= 1
	if _, err := wrapperRunFlow(tampered, aid); err == nil || !strings.Contains(err.Error(), "tail verification failed") {
		t.Fatalf("tampered packet err = %v, want tail verification failed", err)
	}
}

// ---- SQLite 3 Parser Tests (WAL, Overflow, Interior B-Tree, Rowid Alias) ----

func TestSQLiteParserRowidAliasOverflowInteriorAndWAL(t *testing.T) {
	dir := t.TempDir()

	// 1. Table-level PRIMARY KEY (dsid) rowid alias + multi-page interior B-tree + overflow payload (pageSize=512).
	bigVal := strings.Repeat("A", 1400) // spans 3 overflow pages at pageSize=512
	var rows []testSQLiteRow
	for i := 1; i <= 25; i++ {
		val := "short-row"
		if i == 13 {
			val = bigVal
		}
		// dsid column stored as NULL so SQLite rowid alias supplies the value.
		rows = append(rows, testSQLiteRow{
			rowid: int64(9000000000 + i),
			vals:  []any{int64(1), nil, val},
		})
	}
	dbBytes := buildTestSQLiteDB(512, []testSQLiteTable{{
		name: "account",
		ddl:  "CREATE TABLE account (active INTEGER DEFAULT 0, dsid INTEGER, payload TEXT, PRIMARY KEY (dsid))",
		rows: rows,
	}})
	dbPath := filepath.Join(dir, "multi.sqlitedb")
	if err := os.WriteFile(dbPath, dbBytes, 0o600); err != nil {
		t.Fatalf("write db: %v", err)
	}
	db, err := openSQLiteReadOnly(dbPath)
	if err != nil {
		t.Fatalf("openSQLiteReadOnly: %v", err)
	}
	gotRows, err := db.readTableRows("account")
	if err != nil {
		t.Fatalf("readTableRows: %v", err)
	}
	if len(gotRows) != 25 {
		t.Fatalf("len(rows) = %d, want 25", len(gotRows))
	}
	if gotRows[12]["dsid"] != int64(9000000013) {
		t.Fatalf("rowid alias dsid = %#v, want 9000000013", gotRows[12]["dsid"])
	}
	if gotRows[12]["payload"] != bigVal {
		t.Fatalf("overflow payload len = %d, want %d", len(gotRows[12]["payload"].(string)), len(bigVal))
	}

	// 2. WAL replay: main DB has 1 page (empty schema), committed WAL adds page 1 + page 2,
	//    and trailing uncommitted frame + salt-mismatch frame must be ignored.
	for _, bigEndian := range []bool{false, true} {
		emptyMain := buildTestSQLiteDB(4096, nil)
		updated := buildTestSQLiteDB(4096, []testSQLiteTable{{
			name: "value",
			ddl:  "CREATE TABLE value (key TEXT, value TEXT, PRIMARY KEY (key))",
			rows: []testSQLiteRow{{
				rowid: 1,
				vals:  []any{"Account.XToken:12345", strings.Repeat("z", 52)},
			}},
		}})
		uncommittedPage := make([]byte, 4096)
		copy(uncommittedPage, updated[4096:8192])
		uncommittedPage[0] = 0xff // invalid page type if mistakenly applied

		walBytes := buildTestWAL(4096, bigEndian, 0x11223344, 0x55667788, []testWALFrame{
			{pageNum: 1, dbSize: 0, data: updated[0:4096]},
			{pageNum: 2, dbSize: 2, data: updated[4096:8192]}, // commit frame
			{pageNum: 2, dbSize: 0, data: uncommittedPage},    // uncommitted: must be ignored
			{pageNum: 2, dbSize: 2, data: uncommittedPage, salt1: 0xdeadbeef, salt2: 0xbad00000},
		})
		wp := filepath.Join(dir, "wal.sqlitedb")
		if err := os.WriteFile(wp, emptyMain, 0o600); err != nil {
			t.Fatalf("write main: %v", err)
		}
		if err := os.WriteFile(wp+"-wal", walBytes, 0o600); err != nil {
			t.Fatalf("write wal: %v", err)
		}
		wdb, err := openSQLiteReadOnly(wp)
		if err != nil {
			t.Fatalf("openSQLiteReadOnly(wal bigEndian=%v): %v", bigEndian, err)
		}
		wrows, err := wdb.readTableRows("value")
		if err != nil {
			t.Fatalf("readTableRows(wal bigEndian=%v): %v", bigEndian, err)
		}
		if len(wrows) != 1 || wrows[0]["key"] != "Account.XToken:12345" || wrows[0]["value"] != strings.Repeat("z", 52) {
			t.Fatalf("wal rows mismatch (bigEndian=%v): %#v", bigEndian, wrows)
		}
	}
}

// ---- Directory Validation, Migration, Rollback & StorageCodec Tests ----

func TestReadWrapperDirCookiesClaimsAndClose(t *testing.T) {
	src := filepath.Join(t.TempDir(), "source")
	makeWrapperFixtureDir(t, src, false)

	data, err := readWrapperDirAt(src, time.Unix(2, 0))
	if err != nil {
		t.Fatalf("readWrapperDirAt: %v", err)
	}
	if data.DSID != "12345" {
		t.Fatalf("DSID = %q, want 12345", data.DSID)
	}
	if len(data.Warnings) != 0 {
		t.Fatalf("Warnings = %v, want empty", data.Warnings)
	}
	if len(data.Cookies) != 4 {
		t.Fatalf("len(Cookies) = %d, want 4", len(data.Cookies))
	}
	if data.Cookies[0].Expires != nil || data.Cookies[1].Expires != nil {
		t.Fatalf("non-positive cookie expiry should be nil: %#v %#v", data.Cookies[0].Expires, data.Cookies[1].Expires)
	}
	if data.Cookies[2].Expires == nil || *data.Cookies[2].Expires != 978307300.0 {
		t.Fatalf("CoreData cookie expiry = %v, want 978307300.0", data.Cookies[2].Expires)
	}
	if data.Cookies[3].Expires == nil || *data.Cookies[3].Expires != 1e11 {
		t.Fatalf("Unix cookie expiry = %v, want 1e11", data.Cookies[3].Expires)
	}
	// Verify no open file handles prevent immediate removal (important on Windows).
	entries, err := os.ReadDir(filepath.Join(src, "mpl_db"))
	if err != nil {
		t.Fatalf("readdir mpl_db: %v", err)
	}
	for _, e := range entries {
		if err := os.Remove(filepath.Join(src, "mpl_db", e.Name())); err != nil {
			t.Fatalf("remove %s: %v", e.Name(), err)
		}
	}
}

func TestReadWrapperDirRequiresEveryFileAndMediaToken(t *testing.T) {
	src := filepath.Join(t.TempDir(), "source")
	makeWrapperFixtureDir(t, src, false)

	required := []string{
		"ANDROID_ID", "STOREFRONT_ID", "DEV_TOKEN", "MEDIA_TOKEN", "adi.pb", "IC-Info.sids",
		"mpl_db/accounts.sqlitedb", "mpl_db/cookies.sqlitedb", "mpl_db/kvs.sqlitedb",
	}
	for _, rel := range required {
		p := filepath.Join(src, filepath.FromSlash(rel))
		saved, err := os.ReadFile(p)
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if err := os.Remove(p); err != nil {
			t.Fatalf("remove %s: %v", rel, err)
		}
		if _, err := ReadWrapperDir(src); err == nil {
			t.Fatalf("ReadWrapperDir succeeded without %s", rel)
		}
		if err := os.WriteFile(p, saved, 0o600); err != nil {
			t.Fatalf("restore %s: %v", rel, err)
		}
	}
}

func TestMigrateWrapperRejectsMismatchedDSIDWithoutLeakingIt(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "source")
	dst := filepath.Join(base, "state")
	makeWrapperFixtureDir(t, src, false)
	withStubWrapperDecode(t, func([]byte, string) (wrapperFields, error) { return syntheticDecodedFields(), nil })

	if err := os.WriteFile(filepath.Join(src, "DEV_TOKEN"), []byte(makeSyntheticWrapperJWT("67890", 4102444800)), 0o600); err != nil {
		t.Fatalf("write DEV_TOKEN: %v", err)
	}
	_, err := MigrateWrapper(src, dst, WrapperMigrateOptions{})
	if err == nil || !strings.Contains(err.Error(), "dsid does not match") {
		t.Fatalf("err = %v, want dsid mismatch", err)
	}
	if strings.Contains(err.Error(), "67890") || strings.Contains(err.Error(), "12345") {
		t.Fatalf("error leaked DSID: %v", err)
	}
	if _, statErr := os.Stat(dst); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("dest should not exist after failed migration")
	}
}

func TestMigrateWrapperExpiredTokenCompleteStateAndSecretsFreeResult(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "source")
	dst := filepath.Join(base, "state")
	makeWrapperFixtureDir(t, src, true)

	// Expired DEV_TOKEN warns and still migrates cleanly.
	expiredJWT := makeSyntheticWrapperJWT("12345", 1)
	if err := os.WriteFile(filepath.Join(src, "DEV_TOKEN"), []byte(expiredJWT), 0o600); err != nil {
		t.Fatalf("write expired DEV_TOKEN: %v", err)
	}

	res, err := MigrateWrapper(src, dst, WrapperMigrateOptions{Now: time.Unix(100, 0)})
	if err != nil {
		t.Fatalf("MigrateWrapper: %v", err)
	}
	if !res.Verified || !res.SubscriptionStatusInferred || res.Profile != "store" || res.GUIDF2 != "00000000000000" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.Precheck.State != "active" || res.Precheck.Source != "session" {
		t.Fatalf("unexpected precheck: %+v", res.Precheck)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "expired") {
		t.Fatalf("expected expiry warning, got %v", res.Warnings)
	}

	wantFiles := []string{"IC-Info.sids", "device.json", "identity.json", "session.json", "store.json"}
	gotResFiles := append([]string(nil), res.Files...)
	slices.Sort(gotResFiles)
	if !slices.Equal(gotResFiles, wantFiles) {
		t.Fatalf("result files = %v, want %v", gotResFiles, wantFiles)
	}
	entries, err := os.ReadDir(dst)
	if err != nil {
		t.Fatalf("readdir dst: %v", err)
	}
	var diskFiles []string
	for _, e := range entries {
		diskFiles = append(diskFiles, e.Name())
	}
	slices.Sort(diskFiles)
	if !slices.Equal(diskFiles, wantFiles) {
		t.Fatalf("disk files = %v, want %v", diskFiles, wantFiles)
	}

	// Verify result JSON contains no secrets.
	resJSON, _ := json.Marshal(res)
	for _, secret := range []string{expiredJWT, "synthetic-media-token", strings.Repeat("x", 52), "12345"} {
		if strings.Contains(string(resJSON), secret) {
			t.Fatalf("result JSON leaked secret %q", secret)
		}
	}

	// Verify session.json migration metadata + offline subscription precheck + permissions.
	var sessDoc map[string]any
	sessRaw, err := os.ReadFile(filepath.Join(dst, "session.json"))
	if err != nil {
		t.Fatalf("read session.json: %v", err)
	}
	if err := json.Unmarshal(sessRaw, &sessDoc); err != nil {
		t.Fatalf("unmarshal session.json: %v", err)
	}
	mig, _ := sessDoc["migration"].(map[string]any)
	if mig == nil || mig["source"] != "wrapper" || mig["subscriptionStatusInferred"] != true {
		t.Fatalf("unexpected migration metadata: %#v", sessDoc["migration"])
	}
	sess, err := LoadStoreSession(filepath.Join(dst, "session.json"))
	if err != nil {
		t.Fatalf("LoadStoreSession(session.json): %v", err)
	}
	if sub := EvaluateSubscriptionStatus(sess.Account, time.Unix(100, 0), "session"); sub.State != "active" {
		t.Fatalf("precheck = %+v, want active", sub)
	}
	storeSess, err := LoadStoreSession(filepath.Join(dst, "store.json"))
	if err != nil || storeSess.DSID != "12345" || storeSess.PasswordToken != strings.Repeat("x", 52) {
		t.Fatalf("LoadStoreSession(store.json) = %+v, err = %v", storeSess, err)
	}
	if runtime.GOOS != "windows" {
		for _, name := range []string{"device.json", "session.json", "store.json"} {
			st, err := os.Stat(filepath.Join(dst, name))
			if err != nil {
				t.Fatalf("stat %s: %v", name, err)
			}
			if perm := st.Mode().Perm(); perm != 0o600 {
				t.Fatalf("%s perm = %#o, want 0600", name, perm)
			}
		}
	}
}

func TestMigrateWrapperExistingProtectionFailurePreservationAndRollback(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "source")
	dst := filepath.Join(base, "state")
	makeWrapperFixtureDir(t, src, false)

	// 1. Existing directory rejected without Overwrite, without invoking decoder.
	if err := os.MkdirAll(dst, 0o700); err != nil {
		t.Fatalf("mkdir dst: %v", err)
	}
	marker := filepath.Join(dst, "keep.txt")
	if err := os.WriteFile(marker, []byte("original"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}
	decoderCalled := false
	withStubWrapperDecode(t, func([]byte, string) (wrapperFields, error) {
		decoderCalled = true
		return syntheticDecodedFields(), nil
	})
	if _, err := MigrateWrapper(src, dst, WrapperMigrateOptions{}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("err = %v, want already exists", err)
	}
	if decoderCalled {
		t.Fatal("decoder was invoked even though target existed without Overwrite")
	}

	// 2. Failed decoding preserves existing directory even with Overwrite=true.
	withStubWrapperDecode(t, wrapperRunFlow) // real decoder fails on synthetic-container bytes
	if _, err := MigrateWrapper(src, dst, WrapperMigrateOptions{Overwrite: true}); err == nil || !strings.Contains(err.Error(), "authentication or state decoding failed") {
		t.Fatalf("err = %v, want decoding failed", err)
	}
	if got, _ := os.ReadFile(marker); string(got) != "original" {
		t.Fatalf("marker modified after failed decode: %q", string(got))
	}

	// 3. Failed publish rolls back existing directory cleanly.
	withStubWrapperDecode(t, func([]byte, string) (wrapperFields, error) { return syntheticDecodedFields(), nil })
	origRename := wrapperRenamePath
	wrapperRenamePath = func(oldPath, newPath string) error {
		baseName := filepath.Base(oldPath)
		if strings.HasPrefix(baseName, ".amcore-migrate-") && !strings.HasPrefix(baseName, ".amcore-migrate-old-") {
			return errors.New("synthetic publish error")
		}
		return origRename(oldPath, newPath)
	}
	t.Cleanup(func() { wrapperRenamePath = origRename })

	if _, err := MigrateWrapper(src, dst, WrapperMigrateOptions{Overwrite: true}); err == nil || !strings.Contains(err.Error(), "could not publish") {
		t.Fatalf("err = %v, want publish error", err)
	}
	if got, _ := os.ReadFile(marker); string(got) != "original" {
		t.Fatalf("marker lost after publish rollback: %q", string(got))
	}
	entries, _ := os.ReadDir(base)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)
	if !slices.Equal(names, []string{"source", "state"}) {
		t.Fatalf("leftover files after rollback: %v", names)
	}

	// 4. Overwrite succeeds once rename works again.
	wrapperRenamePath = origRename
	if _, err := MigrateWrapper(src, dst, WrapperMigrateOptions{Overwrite: true}); err != nil {
		t.Fatalf("MigrateWrapper(Overwrite=true): %v", err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("old marker should be gone after successful overwrite")
	}
}

func TestMigrateWrapperOverlapAndSymlinkRejected(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "source")
	makeWrapperFixtureDir(t, src, false)

	for _, target := range []string{src, filepath.Join(src, "state"), base} {
		if _, err := MigrateWrapper(src, target, WrapperMigrateOptions{Overwrite: true}); err == nil || !strings.Contains(err.Error(), "must not overlap") {
			t.Fatalf("overlap target %s err = %v, want overlap error", target, err)
		}
	}

	if runtime.GOOS != "windows" {
		realTarget := filepath.Join(base, "real-state")
		_ = os.MkdirAll(realTarget, 0o700)
		link := filepath.Join(base, "link-state")
		if err := os.Symlink(realTarget, link); err != nil {
			t.Fatalf("symlink: %v", err)
		}
		if _, err := MigrateWrapper(src, link, WrapperMigrateOptions{Overwrite: true}); err == nil || !strings.Contains(err.Error(), "symbolic link") {
			t.Fatalf("symlink target err = %v, want symbolic link error", err)
		}
	}
}

func TestMigrateWrapperWithStorageCodecAndLockedProtection(t *testing.T) {
	base := t.TempDir()
	src := filepath.Join(base, "source")
	dst := filepath.Join(base, "state")
	makeWrapperFixtureDir(t, src, true)

	codec := newTestAEADCodec(0x42)
	res, err := MigrateWrapper(src, dst, WrapperMigrateOptions{
		StorageCodec: codec,
	})
	if err != nil {
		t.Fatalf("MigrateWrapper(codec): %v", err)
	}
	if !res.Verified {
		t.Fatal("expected verified=true")
	}

	// Encrypted files must be envelopes; identity.json remains plaintext.
	for _, name := range []string{"device.json", "session.json", "store.json"} {
		raw, err := os.ReadFile(filepath.Join(dst, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if !IsEncryptedEnvelope(raw) {
			t.Fatalf("%s was not sealed by StorageCodec", name)
		}
	}
	idRaw, err := os.ReadFile(filepath.Join(dst, "identity.json"))
	if err != nil || IsEncryptedEnvelope(idRaw) {
		t.Fatalf("identity.json should remain plaintext, err=%v", err)
	}

	// Reload through codec succeeds; nil codec refuses with ErrCredentialLocked.
	if _, err := LoadProfileWithCodec(filepath.Join(dst, "device.json"), codec); err != nil {
		t.Fatalf("LoadProfileWithCodec: %v", err)
	}
	if _, err := LoadStoreSessionWithCodec(filepath.Join(dst, "session.json"), codec); err != nil {
		t.Fatalf("LoadStoreSessionWithCodec(session.json): %v", err)
	}
	if _, err := LoadStoreSessionWithCodec(filepath.Join(dst, "store.json"), codec); err != nil {
		t.Fatalf("LoadStoreSessionWithCodec(store.json): %v", err)
	}
	if _, err := MigrateWrapper(src, dst, WrapperMigrateOptions{Overwrite: true, StorageCodec: nil}); !errors.Is(err, ErrCredentialLocked) {
		t.Fatalf("nil codec overwrite over encrypted dir err = %v, want ErrCredentialLocked", err)
	}
}

func TestReadWrapperDirAutoDescendsDataAndRootfsData(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		relSubdir string
	}{
		{name: "root_dir", relSubdir: ""},
		{name: "data_subdir", relSubdir: "data"},
		{name: "rootfs_data_subdir", relSubdir: filepath.Join("rootfs", "data")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			parent := t.TempDir()
			dataDir := parent
			if tc.relSubdir != "" {
				dataDir = filepath.Join(parent, tc.relSubdir)
			}
			makeWrapperFixtureDir(t, dataDir, false)

			got, err := ReadWrapperDir(parent)
			if err != nil {
				t.Fatalf("ReadWrapperDir(%q): %v", parent, err)
			}
			if got.DSID != "12345" || got.AndroidID != "0123456789abcdef" || got.Storefront != "143462" {
				t.Fatalf("unexpected wrapper data: %+v", got)
			}
		})
	}

	t.Run("prefers_complete_rootfs_data_over_empty_data_dir", func(t *testing.T) {
		t.Parallel()
		parent := t.TempDir()
		if err := os.MkdirAll(filepath.Join(parent, "data"), 0o700); err != nil {
			t.Fatal(err)
		}
		makeWrapperFixtureDir(t, filepath.Join(parent, "rootfs", "data"), false)

		got, err := ReadWrapperDir(parent)
		if err != nil {
			t.Fatalf("ReadWrapperDir with empty data/ + complete rootfs/data/: %v", err)
		}
		if got.DSID != "12345" {
			t.Fatalf("DSID = %q, want 12345", got.DSID)
		}
	})

	t.Run("reports_missing_file_inside_partial_data_subdir", func(t *testing.T) {
		t.Parallel()
		parent := t.TempDir()
		dataDir := filepath.Join(parent, "data")
		makeWrapperFixtureDir(t, dataDir, false)
		if err := os.Remove(filepath.Join(dataDir, "DEV_TOKEN")); err != nil {
			t.Fatal(err)
		}
		_, err := ReadWrapperDir(parent)
		if err == nil || !strings.Contains(err.Error(), "missing: DEV_TOKEN") {
			t.Fatalf("err = %v, want missing: DEV_TOKEN", err)
		}
	})

	t.Run("rejects_symlinked_data_subdir_overlapping_target", func(t *testing.T) {
		t.Parallel()
		dst := t.TempDir()
		nestedData := filepath.Join(dst, "real-data")
		makeWrapperFixtureDir(t, nestedData, false)
		sentinel := filepath.Join(nestedData, "keep.txt")
		if err := os.WriteFile(sentinel, []byte("preserve"), 0o600); err != nil {
			t.Fatal(err)
		}

		srcParent := t.TempDir()
		if err := os.Symlink(nestedData, filepath.Join(srcParent, "data")); err != nil {
			t.Skipf("symlink unavailable: %v", err)
		}

		_, err := MigrateWrapper(srcParent, dst, WrapperMigrateOptions{Overwrite: true})
		if err == nil || !strings.Contains(err.Error(), "must not overlap") {
			t.Fatalf("MigrateWrapperDir err = %v, want overlap rejection", err)
		}
		if got, rerr := os.ReadFile(sentinel); rerr != nil || string(got) != "preserve" {
			t.Fatalf("source file inside target was damaged: got=%q err=%v", got, rerr)
		}
	})
}
