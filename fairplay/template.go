package fairplay

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"unsafe"
)

const (
	ctxSize   = 0x8000
	ctxWords  = ctxSize / 4
	stateSize = 0x2000
)

var (
	// ErrAESExtractFailed reports that ParseTemplate could not extract an
	// equivalent AES-128-CBC key and IV from a FairPlay white-box template.
	ErrAESExtractFailed = errors.New("fairplay: AES-128-CBC key extraction failed")

	// ErrAESVerifyFailed reports that an extracted AES-128-CBC key and IV
	// failed 3-block self-verification against the white-box template.
	ErrAESVerifyFailed = errors.New("fairplay: AES-128-CBC self-verification failed")

	errInvalidCompactKey = errors.New("fairplay: aes128cbc template requires key and iv fields")
)

type ctxTable struct {
	b [ctxSize]byte
	w [ctxWords]uint32
}

type r1Entry struct{ rdx, rcx, rax, r9, rbp uint32 }

type x86Template struct {
	ctx    ctxTable
	stInit state
	r1     r1Entry
}

// stSlots are the kdContext offsets carried by the state field (ST_SLOTS in
// Temari src/template.rs).
var stSlots = [...]uint16{
	0x30, 0x40, 0x48, 0x50, 0x58, 0x5a, 0x60, 0x68, 0x70, 0x72, 0x78, 0x80, 0x88, 0x90, 0x96,
	0x98, 0xa0, 0xb0, 0xc0, 0xc8, 0xd0, 0xd8, 0xe0, 0xe8, 0xf0, 0xf8, 0x100, 0x104, 0x108,
	0x112, 0x118, 0x120, 0x130, 0x144, 0x150, 0x152, 0x158, 0x160, 0x168, 0x170, 0x178,
	0x180, 0x188, 0x190, 0x192, 0x198, 0x1a0, 0x1a8, 0x1b0, 0x1b8, 0x1c0, 0x200, 0x208,
	0x210, 0x216, 0x218, 0x220, 0x224, 0x228, 0x230, 0x232, 0x238, 0x240, 0x248, 0x250,
	0x256, 0x258, 0x260, 0x264, 0x268, 0x270, 0x280, 0x288, 0x290, 0x298, 0x2a0, 0x2a8,
	0x2b0, 0x2b8, 0x2c0, 0x2c8, 0x2d0, 0x2d8, 0x2e0, 0x2e8, 0x2f0, 0x2f8, 0x300, 0x304,
	0x308, 0x310, 0x318, 0x320, 0x328, 0x330, 0x336, 0x338, 0x340, 0x344, 0x348, 0x350,
	0x352, 0x358, 0x360, 0x368, 0x370, 0x376, 0x378, 0x380, 0x384, 0x388, 0x390, 0x392,
	0x398, 0x3b0, 0x3b8, 0x3c0, 0x3c8, 0x3d0, 0x3e0, 0x3e8, 0x3f8, 0x400, 0x408, 0x410,
	0x416, 0x418, 0x420, 0x424, 0x428, 0x430, 0x432, 0x440, 0x448, 0x450, 0x460, 0x468,
	0x470, 0x478, 0x480, 0x488, 0x490, 0x4d8, 0x4e0, 0x4e8, 0x4f0, 0x4f8, 0x500, 0x508,
	0x510, 0x512, 0x518, 0x520, 0x528, 0x530, 0x536, 0x538, 0x540, 0x548, 0x550, 0x552,
	0x558, 0x560, 0x568, 0x570, 0x576, 0x578, 0x580, 0x584, 0x588, 0x590, 0x592, 0x598,
	0x5a0, 0x5a8, 0x5b0, 0x5b8, 0x5c0, 0x5c8, 0x5d8, 0x5e8, 0x5f0, 0x5f8, 0x600, 0x608,
	0x610, 0x616, 0x618, 0x620, 0x624, 0x628, 0x638, 0x640, 0x648, 0x656, 0x658, 0x660,
	0x664, 0x668, 0x670, 0x672, 0x678, 0x680, 0x688, 0x690, 0x696, 0x698, 0x6a8, 0x6b0,
	0x6b8, 0x6c0, 0x6c8, 0x6d8, 0x6e0, 0x6e8, 0x6f0, 0x6f8, 0x700, 0x708, 0x720, 0x728,
	0x736, 0x740, 0x752, 0x760, 0x768, 0x770, 0x778, 0x780, 0x792, 0x816, 0x824, 0x872,
	0x912, 0x944, 0x952, 0x960, 0x992, 0x1040, 0x1088, 0x1328, 0x1360, 0x1368, 0x1384,
	0x1408, 0x1416, 0x1424, 0x1432, 0x1440, 0x1448, 0x1456, 0x1480, 0x1512, 0x1528,
	0x1536, 0x1552, 0x1560, 0x1568, 0x1576, 0x1632, 0x1704, 0x1720, 0x1760,
}

type x86ParseScratch struct {
	ctxRaw   [ctxSize + 64]byte
	stateRaw [stateSize + 512]byte
	tmpl     x86Template
}

var x86ScratchPool = sync.Pool{New: func() any { return new(x86ParseScratch) }}

// ParseTemplate parses one remote wrapper /key response data object into an
// immutable hardware-accelerated [*Key]. It accepts:
//   - compact AES-128-CBC payloads ({"arch":"aes128cbc","key":"...","iv":"..."}),
//   - additive AES-128-CBC fields ("aesKey"+"aesIv") alongside legacy templates,
//   - x86_64 Temari white-box templates (ctx, state, rcx, rax, rdx, r9, rbp),
//     ignoring additive metadata such as device_id or short contentKey.
//
// For x86_64 white-box templates, ParseTemplate extracts the equivalent
// AES-128-CBC key and IV and cryptographically self-verifies them against 3
// blocks of the white-box (fail-closed with [ErrAESExtractFailed] or
// [ErrAESVerifyFailed]).
func ParseTemplate(body []byte) (*Key, error) {
	if k, ok := tryParseCanonicalCompactAESCBC(body); ok {
		return &Key{aes: k}, nil
	}
	var raw struct {
		Arch   string  `json:"arch"`
		Key    *string `json:"key"`
		IV     *string `json:"iv"`
		AESKey *string `json:"aesKey"`
		AESIV  *string `json:"aesIv"`
		Ctx    *string `json:"ctx"`
		State  *string `json:"state"`
		Rcx    *string `json:"rcx"`
		Rax    *string `json:"rax"`
		Rdx    *string `json:"rdx"`
		R9     *string `json:"r9"`
		Rbp    *string `json:"rbp"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("fairplay: parse key template: %w", err)
	}

	if raw.Arch == "aes128cbc" {
		if raw.Key == nil || raw.IV == nil {
			return nil, errInvalidCompactKey
		}
		k, err := parseCompactAESCBC(*raw.Key, *raw.IV)
		if err != nil {
			return nil, err
		}
		return &Key{aes: k}, nil
	}

	if raw.AESKey != nil && raw.AESIV != nil {
		k, err := parseCompactAESCBC(*raw.AESKey, *raw.AESIV)
		if err == nil {
			return &Key{aes: k}, nil
		}
		if raw.Ctx == nil {
			return nil, err
		}
	}

	if raw.Ctx == nil {
		return nil, errors.New("fairplay: key template has no ctx field")
	}
	if raw.State == nil {
		return nil, errors.New("fairplay: key template has no state field")
	}

	sc := x86ScratchPool.Get().(*x86ParseScratch)
	defer x86ScratchPool.Put(sc)

	ctx, err := decodeBase64Scratch(*raw.Ctx, sc.ctxRaw[:])
	if err != nil {
		return nil, fmt.Errorf("fairplay: decode key template ctx: %w", err)
	}
	if len(ctx) < ctxSize {
		return nil, fmt.Errorf("fairplay: key template ctx is %d bytes, want at least %d", len(ctx), ctxSize)
	}
	st, err := decodeBase64Scratch(*raw.State, sc.stateRaw[:])
	if err != nil {
		return nil, fmt.Errorf("fairplay: decode key template state: %w", err)
	}
	if len(st) < stateSize {
		return nil, fmt.Errorf("fairplay: key template state is %d bytes, want at least %d", len(st), stateSize)
	}

	xt := &sc.tmpl
	xt.stInit = state{}
	xt.r1 = r1Entry{}
	copy(xt.ctx.b[:], ctx)
	for i := range xt.ctx.w {
		xt.ctx.w[i] = binary.LittleEndian.Uint32(xt.ctx.b[4*i:])
	}
	for _, off := range stSlots {
		if int(off) >= stSize {
			continue
		}
		pos := stateSize - int(off)
		xt.stInit[off] = binary.LittleEndian.Uint32(st[pos : pos+4])
	}
	for _, r := range []struct {
		name string
		val  *string
		dst  *uint32
	}{
		{"rcx", raw.Rcx, &xt.r1.rcx},
		{"rax", raw.Rax, &xt.r1.rax},
		{"rdx", raw.Rdx, &xt.r1.rdx},
		{"r9", raw.R9, &xt.r1.r9},
		{"rbp", raw.Rbp, &xt.r1.rbp},
	} {
		if r.val == nil {
			continue
		}
		v, err := parseRegister(*r.val)
		if err != nil {
			return nil, fmt.Errorf("fairplay: key template %s: %w", r.name, err)
		}
		*r.dst = v
	}

	k, err := extractX86AESKey(&xt.ctx, &xt.stInit, xt.r1)
	if err != nil {
		return nil, err
	}
	return &Key{aes: k}, nil
}

func parseCompactAESCBC(keyB64, ivB64 string) (*aesCBCKey, error) {
	keyBytes, err := decodeTemplateBase64(keyB64)
	if err != nil {
		return nil, fmt.Errorf("fairplay: decode template aes key: %w", err)
	}
	if len(keyBytes) != KeySize {
		return nil, fmt.Errorf("fairplay: template aes key is %d bytes, want %d", len(keyBytes), KeySize)
	}
	ivBytes, err := decodeTemplateBase64(ivB64)
	if err != nil {
		return nil, fmt.Errorf("fairplay: decode template aes iv: %w", err)
	}
	if len(ivBytes) != IVSize {
		return nil, fmt.Errorf("fairplay: template aes iv is %d bytes, want %d", len(ivBytes), IVSize)
	}
	var key [KeySize]byte
	var iv [IVSize]byte
	copy(key[:], keyBytes)
	copy(iv[:], ivBytes)
	return newAESCBCKey(key, iv)
}

func tryParseCanonicalCompactAESCBC(body []byte) (*aesCBCKey, bool) {
	const prefix = `{"arch":"aes128cbc","key":"`
	const mid = `","iv":"`
	const suffix = `"}`
	if len(body) < len(prefix)+22+len(mid)+22+len(suffix) || len(body) > len(prefix)+24+len(mid)+24+len(suffix) {
		return nil, false
	}
	if string(body[:len(prefix)]) != prefix || string(body[len(body)-len(suffix):]) != suffix {
		return nil, false
	}
	rest := body[len(prefix) : len(body)-len(suffix)]
	sep := -1
	for i := 22; i <= 24 && i+len(mid) <= len(rest); i++ {
		if string(rest[i:i+len(mid)]) == mid {
			sep = i
			break
		}
	}
	if sep < 0 {
		return nil, false
	}
	keyB64 := rest[:sep]
	ivB64 := rest[sep+len(mid):]
	for len(keyB64) > 0 && keyB64[len(keyB64)-1] == '=' {
		keyB64 = keyB64[:len(keyB64)-1]
	}
	for len(ivB64) > 0 && ivB64[len(ivB64)-1] == '=' {
		ivB64 = ivB64[:len(ivB64)-1]
	}
	if len(keyB64) != 22 || len(ivB64) != 22 {
		return nil, false
	}
	var key [KeySize]byte
	var iv [IVSize]byte
	if n, err := base64.RawStdEncoding.Decode(key[:], keyB64); err != nil || n != KeySize {
		return nil, false
	}
	if n, err := base64.RawStdEncoding.Decode(iv[:], ivB64); err != nil || n != IVSize {
		return nil, false
	}
	k, err := newAESCBCKey(key, iv)
	if err != nil {
		return nil, false
	}
	return k, true
}

var verifyInput = [48]byte{
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17,
	0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
	0x20, 0x31, 0x42, 0x53, 0x64, 0x75, 0x86, 0x97,
	0xa8, 0xb9, 0xca, 0xdb, 0xec, 0xfd, 0x0e, 0x1f,
}

func isGF2Linear(tbl *[256]byte) bool {
	if tbl[0] != 0 {
		return false
	}
	for i := 1; i < 256; i++ {
		lb := i & -i
		if tbl[i] != tbl[i^lb]^tbl[lb] {
			return false
		}
	}
	return true
}

func buildLinearMaps(tIn, tOut []byte) (L, Linv [256]byte, ok bool) {
	if len(tIn) < 256 || len(tOut) < 256 {
		return L, Linv, false
	}
	cIn := tIn[0]
	cOut := tOut[0]
	for i := range 256 {
		L[i] = tIn[i] ^ cIn
		Linv[i] = tOut[i] ^ cOut
	}
	if !isGF2Linear(&L) {
		return L, Linv, false
	}
	for i := range 256 {
		if Linv[L[i]] != byte(i) {
			return L, Linv, false
		}
	}
	return L, Linv, true
}

func findTdCin(words []uint32, L, Linv *[256]byte) (byte, bool) {
	if len(words) < 256 {
		return 0, false
	}
	var target [256]byte
	for x := range 256 {
		target[x] = gfMul(aesInvSbox[x], 0x0e)
	}
	check := func(cin byte) bool {
		for shift := uint(0); shift < 32; shift += 8 {
			c0 := Linv[byte(words[L[0]^cin]>>shift)] ^ target[0]
			match := true
			for x := 1; x < 256; x++ {
				if Linv[byte(words[L[x]^cin]>>shift)]^target[x] != c0 {
					match = false
					break
				}
			}
			if match {
				return true
			}
		}
		return false
	}
	if check(0xe5) {
		return 0xe5, true
	}
	for c := range 256 {
		if c == 0xe5 {
			continue
		}
		if check(byte(c)) {
			return byte(c), true
		}
	}
	return 0, false
}

var x86IVSlots = [16]uint16{
	376, 400, 280, 992,
	352, 392, 224, 288,
	256, 208, 248, 264,
	240, 232, 1040, 192,
}

func extractX86AESKey(ctx *ctxTable, stInit *state, r1 r1Entry) (*aesCBCKey, error) {
	L, Linv, ok := buildLinearMaps(ctx.b[0x4180:0x4280], ctx.b[0x5300:0x5400])
	if !ok {
		return nil, fmt.Errorf("%w: x86 input/output tables are not a GF(2)-linear bijection", ErrAESExtractFailed)
	}
	cin, ok := findTdCin(ctx.w[19136>>2:19136>>2+256], &L, &Linv)
	if !ok {
		return nil, fmt.Errorf("%w: x86 Td input mask not found", ErrAESExtractFailed)
	}

	var zeroCT [16]byte
	st := *stInit
	regs := round1Regs{
		rdi: 0x1EB2C6B4,
		rsi: 0x8,
		rdx: r1.rdx,
		rcx: r1.rcx,
		r9:  r1.r9,
		rax: r1.rax,
		rbp: r1.rbp,
	}
	mid := round1_mid(ctx, &st, zeroCT[:], &regs)
	r2 := round1_tail(ctx, &st, mid.rax, mid.r13&0xFF, mid.r15&0xFF, mid.r8&0xFF, mid.r14&0xFF)

	idx := [16]byte{
		byte(r2.rax),
		byte((r2.rdx >> 16) ^ 191),
		byte(r2.rsi ^ 93),
		byte((r2.r8 ^ r2.r10) ^ 77),
		byte((r2.r9 >> 24) ^ 38),
		byte((r2.r13 >> 16) ^ 197),
		byte(r2.r15 ^ 225),
		0,
		byte((st[536] >> 24) ^ 115),
		byte((st[80] >> 16) ^ 209),
		byte(st[600] ^ 37),
		byte((st[144] ^ st[72]) ^ 77),
		byte((r2.r11 >> 24) ^ 50),
		byte(r2.r12),
		byte(st[616] ^ 68),
		byte((st[592] ^ r2.r14) ^ 77),
	}
	r8_2 := ctxb(ctx, 0x2ee0+uint(stInit[1288]&255))
	idx[7] = byte((r8_2 ^ st[96]) ^ 77)

	var k10 [16]byte
	for i := range 16 {
		k10[i] = Linv[idx[i]^cin]
	}
	key := invertAES128KeySchedule(k10)

	var iv [16]byte
	for i, slot := range x86IVSlots {
		iv[i] = Linv[byte(stInit[slot])]
	}

	aesKey, err := newAESCBCKey(key, iv)
	if err != nil {
		return nil, fmt.Errorf("%w: x86 init AES key: %v", ErrAESExtractFailed, err)
	}

	want := verifyInput
	decryptSampleX86(ctx, stInit, r1, want[:])
	got := verifyInput
	aesKey.decryptSample(got[:])
	if got != want {
		return nil, fmt.Errorf("%w: x86 3-block plaintext mismatch against white-box", ErrAESVerifyFailed)
	}
	return aesKey, nil
}

func decryptSampleX86(ctx *ctxTable, stInit *state, r1 r1Entry, sample []byte) {
	n := len(sample) / 16
	if n == 0 {
		return
	}
	ct := sample[:n*16]
	st := *stInit
	regs := round1Regs{rdx: r1.rdx, rcx: r1.rcx, r9: r1.r9, rax: r1.rax, rbp: r1.rbp}
	for bi := range n {
		regs.rdi = 0x1EB2C6B4 ^ uint32(bi)<<4
		regs.rsi = 0x8 + uint32(bi)<<4
		decryptBlockX86(ctx, &st, &regs, ct, bi)
	}
}

func decryptBlockX86(ctx *ctxTable, st *state, regs *round1Regs, ct []byte, bi int) {
	mid := round1_mid(ctx, st, ct, regs)
	r2 := round1_tail(ctx, st, mid.rax, mid.r13&0xFF, mid.r15&0xFF, mid.r8&0xFF, mid.r14&0xFF)
	r2v := round2_sub6400(ctx, st, r2.rdi, r2.rsi, r2.rdx, r2.rcx, r2.r8, r2.r9, r2.rax, r2.rbx,
		r2.r10, r2.r11, r2.r13, r2.r14, r2.r15, 0)

	cp12 := r2v.cp12
	r8p := cp12[2] ^ st[0x5B8] ^ cp12[1]
	v6 := t4(ctx, 0x46a0, st[0x390]^0x2B) ^
		st[0x5F0] ^
		t4(ctx, 0x4ac0, ((r8p>>24)&0xFF)^0x29) ^
		t4(ctx, 0x2ff0, ((st[0x298]>>16)&0xFF)^0xD6)
	v9 := t4(ctx, 0x4ac0, cp12[0]) ^
		st[0x540] ^
		t4(ctx, 0x2ff0, ((r2v.v171>>16)&0xFF)^0x69)
	v11 := t4(ctx, 0x3950, (st[0x298]&0xFF)^0x57) ^
		st[0x538] ^
		t4(ctx, 0x46a0, ((r8p>>8)&0xFF)^0x2F)

	r3v := round3_sub8000(ctx, st, st[0x270], r2v.v189, r8p&0xFF, (r8p>>16)&0xFFFF, st[0x280],
		v6, (r8p>>16)&0xFF, v9, r2v.v187&0xFF, v11, r2v.v189)

	var blk [16]byte
	reconstructBlock(&r3v.pt, &blk)
	copy(ct[bi*16:bi*16+16], blk[:])

	st[0x108] = st[0x180]
	st[0x220] += 0x10
}

func reconstructBlock(pt *[16]tupleUint32Uint8, blk *[16]byte) {
	base := pt[0].f0
	for i := range pt {
		base = min(base, pt[i].f0)
	}
	for i := range pt {
		if idx := pt[i].f0 - base; idx < 16 {
			blk[idx] = pt[i].f1
		}
	}
}

func parseRegister(s string) (uint32, error) {
	s = strings.TrimPrefix(strings.TrimSpace(s), "0x")
	v, err := strconv.ParseUint(s, 16, 64)
	if err != nil {
		return 0, err
	}
	return uint32(v), nil
}

func decodeTemplateBase64(s string) ([]byte, error) {
	return base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
}

func decodeBase64Scratch(s string, dst []byte) ([]byte, error) {
	trimmed := strings.TrimRight(s, "=")
	src := unsafe.Slice(unsafe.StringData(trimmed), len(trimmed))
	need := base64.RawStdEncoding.DecodedLen(len(src))
	if need > len(dst) {
		dst = make([]byte, need)
	}
	n, err := base64.RawStdEncoding.Decode(dst, src)
	if err != nil {
		return nil, err
	}
	return dst[:n], nil
}
