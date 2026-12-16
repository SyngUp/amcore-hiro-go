package account

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/subtle"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"time"

	"github.com/SyngUp/amcore-hiro-go/internal/plist"
)

const (
	sapInitialPacketLen = 354
	sapReplyLen         = 1428
	sapMaterialLen      = 1248
	sapTicketOffset     = 1269
	sapProfileCertLen   = 256
	sapMinBlob          = 448
	sapMaxBlob          = 464

	// xpRegisterURL is the best-effort registration probe real Android clients
	// send before fetching the SAP setup certificate (Hiro 9bc4b00).
	xpRegisterURL     = "https://xp.apple.com/register"
	xpRegisterTimeout = 3 * time.Second
)

// sapEntropy carries random material for establishing a SAP session.
type sapEntropy struct {
	Initial     []byte // 104B
	Profile     []byte // 33B
	Certificate []byte // 16B non-zero
}

// randomSAPEntropy generates fresh cryptographic entropy for a SAP session.
func randomSAPEntropy() (sapEntropy, error) {
	initB := make([]byte, 104)
	profB := make([]byte, 33)
	certB := make([]byte, 16)
	if _, err := rand.Read(initB); err != nil {
		return sapEntropy{}, err
	}
	if _, err := rand.Read(profB); err != nil {
		return sapEntropy{}, err
	}
	if _, err := rand.Read(certB); err != nil {
		return sapEntropy{}, err
	}
	var b [1]byte
	for i := range certB {
		for certB[i] == 0 {
			if _, err := rand.Read(b[:]); err != nil {
				return sapEntropy{}, err
			}
			certB[i] = b[0]
		}
	}
	return sapEntropy{Initial: initB, Profile: profB, Certificate: certB}, nil
}

// sapCertificateParams holds the modulus and 8-byte key identifier from Apple's SAP cert container.
type sapCertificateParams struct {
	Modulus    []byte // 256B
	Identifier []byte // 8B
}

// parseSAPCertificate extracts RSA-2048 modulus and 8-byte serial identifier from the SAP cert container.
func parseSAPCertificate(data []byte) (sapCertificateParams, error) {
	if len(data) < 6 || data[0] != 1 {
		return sapCertificateParams{}, errors.New("auth: unsupported SAP certificate container")
	}
	count := int(data[1])
	if count == 0 || count > 8 {
		return sapCertificateParams{}, errors.New("auth: unsupported SAP certificate count")
	}
	off := 2
	var leafDER []byte
	for i := 0; i < count; i++ {
		if len(data)-off < 4 {
			return sapCertificateParams{}, errors.New("auth: truncated SAP certificate length")
		}
		n := int(binary.BigEndian.Uint32(data[off : off+4]))
		off += 4
		if n == 0 || n > len(data)-off {
			return sapCertificateParams{}, errors.New("auth: truncated SAP certificate data")
		}
		leafDER = data[off : off+n]
		off += n
	}
	cert, err := x509.ParseCertificate(leafDER)
	if err != nil {
		return sapCertificateParams{}, fmt.Errorf("auth: parse SAP leaf cert: %w", err)
	}
	pub, ok := cert.PublicKey.(*rsa.PublicKey)
	if !ok || pub.E != 65537 || pub.N.BitLen() != 2048 {
		return sapCertificateParams{}, errors.New("auth: SAP certificate must be RSA-2048 with e=65537")
	}
	mod := make([]byte, 256)
	pub.N.FillBytes(mod)

	serial := cert.SerialNumber.Bytes()
	var id [8]byte
	if len(serial) >= 8 {
		copy(id[:], serial[:8])
	} else {
		copy(id[8-len(serial):], serial)
	}
	return sapCertificateParams{Modulus: mod, Identifier: id[:]}, nil
}

func mgf1SHA1(seed []byte, length int) []byte {
	out := make([]byte, 0, length+20)
	var cnt [4]byte
	for c := uint32(0); len(out) < length; c++ {
		binary.BigEndian.PutUint32(cnt[:], c)
		h := sha1.New()
		h.Write(seed)
		h.Write(cnt[:])
		out = append(out, h.Sum(nil)...)
	}
	return out[:length]
}

func encodeInitialOAEP(msg, seed []byte) ([]byte, error) {
	if len(msg) > 214 || len(seed) != 20 {
		return nil, errors.New("auth: OAEP expects msg<=214B and seed=20B")
	}
	labelHash := sha1.Sum(nil)
	db := make([]byte, 235)
	copy(db[0:20], labelHash[:])
	db[len(db)-len(msg)-1] = 1
	copy(db[len(db)-len(msg):], msg)

	dbMask := mgf1SHA1(seed, len(db))
	for i := range db {
		db[i] ^= dbMask[i]
	}
	seedMask := mgf1SHA1(db, 20)
	out := make([]byte, 256)
	for i := 0; i < 20; i++ {
		out[1+i] = seed[i] ^ seedMask[i]
	}
	copy(out[21:], db)
	return out, nil
}

func rsaPublicRaw(block, modulus []byte) ([]byte, error) {
	m := new(big.Int).SetBytes(block)
	n := new(big.Int).SetBytes(modulus)
	if m.Cmp(n) >= 0 {
		return nil, errors.New("auth: RSA input >= modulus")
	}
	e := big.NewInt(65537)
	c := new(big.Int).Exp(m, e, n)
	out := make([]byte, len(modulus))
	c.FillBytes(out)
	return out, nil
}

func encryptInitialPayload(loaderKey, payloadNonce, padding, transportKey, iv []byte, deviceType uint32) ([]byte, error) {
	var pt [48]byte
	pt[0] = 2
	binary.BigEndian.PutUint32(pt[1:5], deviceType)
	copy(pt[5:21], loaderKey)
	copy(pt[21:37], payloadNonce)
	copy(pt[37:48], padding)

	prev := append([]byte(nil), iv...)
	ct := make([]byte, 48)
	for off := 0; off < 48; off += 16 {
		blk := make([]byte, 16)
		for i := 0; i < 16; i++ {
			blk[i] = pt[off+i] ^ prev[i]
		}
		enc, err := aesBlockEncrypt(transportKey, blk)
		if err != nil {
			return nil, err
		}
		prev = enc
		copy(ct[off:off+16], prev)
	}
	return ct, nil
}

func assembleInitialRequest(keyID, rsaBlock, iv, encrypted, authKey []byte) []byte {
	pkt := make([]byte, sapInitialPacketLen)
	pkt[0] = 1
	pkt[1] = 8
	copy(pkt[2:10], keyID)
	copy(pkt[10:266], rsaBlock)
	copy(pkt[266:282], iv)
	pkt[285] = 48
	copy(pkt[286:334], encrypted)
	m := hmac.New(sha1.New, authKey)
	m.Write(encrypted)
	copy(pkt[334:354], m.Sum(nil))
	return pkt
}

// ---- SAP reply decoding & MAC key recovery ----

type keyStreamState struct {
	first, second, third, fourth uint32
}

func decodeKeyStreamByte(st keyStreamState, val byte) (byte, keyStreamState) {
	a, b, c, d := st.first, st.second, st.third, st.fourth
	mixed := a + uint32(val)*sapKeyStreamCoeffs[0] + sapKeyStreamCoeffs[1]
	reduced := mixed ^ (mixed % 257)
	combined := reduced + b - c
	fb := (combined ^ d) + sapKeyStreamCoeffs[2]
	first := (b + fb + c - (d ^ fb)) ^ sapKeyStreamCoeffs[3]
	out := val ^ byte(a)
	return out, keyStreamState{
		first:  first,
		second: (b + fb) ^ first,
		third:  (c ^ fb) - first,
		fourth: (d ^ fb) - first,
	}
}

func decodeSAPKeyMaterial(data, loaderKey, iv, inputMask, outputMask []byte) ([]byte, error) {
	if len(data) != sapMaterialLen {
		return nil, fmt.Errorf("auth: expected %dB SAP key material, got %d", sapMaterialLen, len(data))
	}
	// Stage 1: unmask + stream decode
	initSt := keyStreamState{
		sapInitialKeyStream[0], sapInitialKeyStream[1], sapInitialKeyStream[2], sapInitialKeyStream[3],
	}
	st := initSt
	staged := make([]byte, sapMaterialLen)
	for i, b := range data {
		unmasked := b ^ sapKeyMaterialMask[i%len(sapKeyMaterialMask)]
		var out byte
		out, st = decodeKeyStreamByte(st, unmasked)
		staged[i] = out
	}

	// Stage 2: stream feedback + AES-CBC-like decrypt
	st = initSt
	prev := append([]byte(nil), iv...)
	out := make([]byte, sapMaterialLen)
	for off := 0; off < sapMaterialLen; off += 16 {
		ct := make([]byte, 16)
		for i := 0; i < 16; i++ {
			dec := staged[off+i] ^ byte(st.first)
			_, st = decodeKeyStreamByte(st, dec)
			ct[i] = dec ^ inputMask[i]
		}
		pt, err := aesBlockDecrypt(loaderKey, ct)
		if err != nil {
			return nil, err
		}
		for i := 0; i < 16; i++ {
			out[off+i] = pt[i] ^ prev[i] ^ outputMask[i]
		}
		prev = ct
	}
	return out, nil
}

type sapMaterialFields struct {
	small [3][]byte
	large [2][]byte
	final []byte
}

func parseSAPMaterialFields(material, posMask []byte) (sapMaterialFields, error) {
	var res sapMaterialFields
	off := 0
	readByte := func() byte {
		v := material[off] ^ posMask[off%16]
		off++
		return v
	}
	readField := func(want int) ([]byte, error) {
		if off+4 > len(material) {
			return nil, errors.New("auth: truncated SAP material field")
		}
		var n uint32
		for i := 0; i < 4; i++ {
			n = (n << 8) | uint32(readByte())
		}
		if int(n) != want || off+want > len(material) {
			return nil, fmt.Errorf("auth: unexpected SAP material field length %d (want %d)", n, want)
		}
		buf := make([]byte, want)
		for i := 0; i < want; i++ {
			buf[i] = readByte()
		}
		return buf, nil
	}
	var err error
	for i := 0; i < 3; i++ {
		if res.small[i], err = readField(16); err != nil {
			return res, err
		}
	}
	for i := 0; i < 2; i++ {
		if res.large[i], err = readField(576); err != nil {
			return res, err
		}
	}
	if res.final, err = readField(16); err != nil {
		return res, err
	}
	for off < len(material) {
		if readByte() != 0 {
			return res, errors.New("auth: SAP material tail is not zero padded")
		}
	}
	return res, nil
}

func sapMixColumns16(block []byte) [16]byte {
	var out [16]byte
	for base := 0; base < 16; base += 4 {
		c := block[base : base+4]
		for row := 0; row < 4; row++ {
			out[base+row] = aesMultiply(c[row], 2) ^
				aesMultiply(c[(row+1)%4], 3) ^
				c[(row+2)%4] ^
				c[(row+3)%4]
		}
	}
	return out
}

func recoverSAPMacKey(field []byte) ([]byte, error) {
	if len(field) != 576 {
		return nil, errors.New("auth: expected 576B SAP MAC field")
	}
	// Control program + pair sums
	var prog [16][11]int
	for idx := 0; idx < 44; idx++ {
		src := 224 + idx
		if idx >= 32 {
			src = 192 + idx - 32
		}
		val := int(field[src] ^ field[48+idx%16])
		divBase := (idx / 16) * 4
		for digit := 0; digit < 4; digit++ {
			div := int(sapMacDivisors[divBase+digit])
			prog[4*(idx%4)+digit][idx/4] = int(sapMacWidths[(val%div)&3])
		}
	}
	seed := int((field[193] ^ field[49]) & 15)
	for col := 0; col < 11; col++ {
		cost := 0
		for row := 0; row < 16; row++ {
			cost += prog[row][col]
		}
		row := seed
		for cost > 32 {
			cost -= prog[row][col] - 1
			prog[row][col] = 1
			row = (row + 5) & 15
		}
	}

	pairMasks := sapDecoderConstants[596 : 596+2304]
	var pool [576]byte
	for stage := 0; stage < 9; stage++ {
		cursor := 0
		for row := 0; row < 16; row++ {
			width := prog[row][stage+1]
			val := byte(0x66)
			for b := 0; b < width; b++ {
				val ^= field[sapPairSources[stage]+cursor+b]
				val ^= pairMasks[256*stage+16*row+((cursor+b)&15)]
			}
			pool[sapPairOutputs[stage]+2*int(sapPairPermutation[row])+1] = val
			cursor += width
		}
	}

	// Raw round words
	wordBias := sapDecoderConstants[48:52]
	var words [144]byte
	for r := 0; r < 9; r++ {
		for w := 0; w < 4; w++ {
			srcBase := sapMacRawSources[r*4+w]
			for b := 0; b < 4; b++ {
				words[16*r+4*w+b] = field[srcBase+b] ^ field[208+4*((r+w)%4)+b] ^ wordBias[b]
			}
		}
	}

	// Parse 8 MacRounds from sapDecoderConstants[52:596]
	var observed [8][4]byte
	cursor := 52
	for r := 0; r < 8; r++ {
		var wordCols [4][8]byte
		for i := 0; i < 4; i++ {
			copy(wordCols[i][:], sapDecoderConstants[cursor:cursor+8])
			cursor += 8
		}
		var pairCols [4][8]byte
		for i := 0; i < 4; i++ {
			copy(pairCols[i][:], sapDecoderConstants[cursor:cursor+8])
			cursor += 8
		}
		constant := sapDecoderConstants[cursor : cursor+4]
		cursor += 4

		var trans [16]byte
		for b := 0; b < 4; b++ {
			trans[b] = applyLinear(wordCols[b][:], words[16*(8-r)+4+b])
		}
		mixed := sapMixColumns16(trans[:])
		for b := 0; b < 4; b++ {
			observed[r][b] = mixed[b] ^ constant[b]
		}
		for j := 0; j < 4; j++ {
			addr := sapMacOffsets[r] + 2*int(sapMacPairs[j])
			total := pool[addr] + pool[addr+1]
			observed[r][sapMacRows[j]] ^= applyLinear(pairCols[j][:], total)
		}
	}

	// Recover AES-128 key from observed second words of round keys 9..2
	var second [10][4]byte
	for i := 0; i < 8; i++ {
		second[9-i] = observed[i]
	}
	var first [10][4]byte
	for r := 3; r < 10; r++ {
		for b := 0; b < 4; b++ {
			first[r][b] = second[r][b] ^ second[r-1][b]
		}
	}
	lastWord := func(r int) [4]byte {
		var diff [4]byte
		for b := 0; b < 4; b++ {
			diff[b] = first[r+1][b] ^ first[r][b]
		}
		return [4]byte{
			sapAESInvSBox[diff[3]],
			sapAESInvSBox[diff[0]^sapMacRcon[r+1]],
			sapAESInvSBox[diff[1]],
			sapAESInvSBox[diff[2]],
		}
	}
	last3 := lastWord(3)
	last4 := lastWord(4)
	var cur [16]byte
	for b := 0; b < 4; b++ {
		cur[b] = first[4][b]
		cur[4+b] = second[4][b]
		cur[8+b] = last4[b] ^ last3[b]
		cur[12+b] = last4[b]
	}
	for r := 4; r >= 1; r-- {
		var prev [16]byte
		for b := 4; b < 16; b++ {
			prev[b] = cur[b] ^ cur[b-4]
		}
		trans := [4]byte{
			sapAESSBox[prev[13]] ^ sapMacRcon[r],
			sapAESSBox[prev[14]],
			sapAESSBox[prev[15]],
			sapAESSBox[prev[12]],
		}
		for b := 0; b < 4; b++ {
			prev[b] = cur[b] ^ trans[b]
		}
		cur = prev
	}
	sched, err := expandAES128Key(cur[:])
	if err != nil {
		return nil, err
	}
	for i := 0; i < 8; i++ {
		for b := 0; b < 4; b++ {
			if observed[i][b] != sched[9-i][4+b] {
				return nil, errors.New("auth: SAP material does not form valid AES-128 key schedule")
			}
		}
	}
	return cur[:], nil
}

func makeSAPSessionBlob(cert256, profileInfo, profileKey, serverTicket []byte, deviceType uint32) ([]byte, error) {
	if len(cert256) != sapProfileCertLen || len(profileInfo) < 16 || len(profileInfo) > 32 || len(profileKey) != 16 || len(serverTicket) != 159 {
		return nil, errors.New("auth: invalid SAP session blob inputs")
	}
	size := (432 + len(profileInfo) + 15) &^ 15
	out := make([]byte, size)
	cur := 0
	putU32 := func(v uint32) {
		binary.BigEndian.PutUint32(out[cur:cur+4], v)
		cur += 4
	}
	putBytes := func(b []byte) {
		copy(out[cur:cur+len(b)], b)
		cur += len(b)
	}
	out[cur] = 3
	cur++
	putU32(deviceType)
	putU32(uint32(len(cert256)))
	putBytes(cert256)
	putU32(uint32(len(profileInfo)))
	encHead, err := aesBlockEncrypt(profileKey, profileInfo[:16])
	if err != nil {
		return nil, err
	}
	putBytes(encHead)
	putBytes(profileInfo[16:])
	putU32(uint32(len(serverTicket)))
	putBytes(serverTicket)
	return out, nil
}

// SAPSession manages FairPlay SAP handshake and X-Apple-ActionSignature generation.
type SAPSession struct {
	deviceType  uint32
	identifier  []byte
	loader      []byte
	setupNonce  []byte
	profile     []byte
	certificate []byte
	request     []byte
	macKey      []byte
	blob        []byte
}

// newSAPSession initializes a SAP handshake from Apple's sign-sap-setup-cert container.
func newSAPSession(certContainer []byte, entropy *sapEntropy, deviceType uint32) (*SAPSession, error) {
	if deviceType == 0 {
		deviceType = 66
	}
	var ent sapEntropy
	if entropy != nil {
		ent = *entropy
	} else {
		var err error
		ent, err = randomSAPEntropy()
		if err != nil {
			return nil, err
		}
	}
	if len(ent.Initial) != 104 || len(ent.Profile) != 33 {
		return nil, errors.New("auth: invalid SAP entropy lengths")
	}
	params, err := parseSAPCertificate(certContainer)
	if err != nil {
		return nil, err
	}

	loader := append([]byte(nil), ent.Initial[56:72]...)
	setupNonce := append([]byte(nil), ent.Initial[72:88]...)
	profLen := 16 + int(ent.Profile[32]%17)
	profileInfo := append([]byte(nil), ent.Profile[:profLen]...)
	profCert := make([]byte, sapProfileCertLen)
	for i := range profCert {
		profCert[i] = sapProfilePattern[i%len(sapProfilePattern)]
	}

	oaep, err := encodeInitialOAEP(ent.Initial[:36], ent.Initial[36:56])
	if err != nil {
		return nil, err
	}
	rsaBlk, err := rsaPublicRaw(oaep, params.Modulus)
	if err != nil {
		return nil, err
	}
	ct, err := encryptInitialPayload(loader, setupNonce, sapPayloadPadding[:], ent.Initial[:16], ent.Initial[88:104], deviceType)
	if err != nil {
		return nil, err
	}
	req := assembleInitialRequest(params.Identifier, rsaBlk, ent.Initial[88:104], ct, ent.Initial[16:36])

	return &SAPSession{
		deviceType:  deviceType,
		identifier:  params.Identifier,
		loader:      loader,
		setupNonce:  setupNonce,
		profile:     profileInfo,
		certificate: profCert,
		request:     req,
	}, nil
}

// Request returns the 354-byte initial sign-sap-setup-buffer payload.
func (s *SAPSession) Request() []byte {
	return append([]byte(nil), s.request...)
}

// Ready reports whether Finish has succeeded and Sign can be called.
func (s *SAPSession) Ready() bool {
	return len(s.blob) > 0
}

// Finish completes the SAP handshake with the 1428-byte sign-sap-setup reply.
func (s *SAPSession) Finish(reply []byte) error {
	if s.Ready() {
		return errors.New("auth: SAP session already established")
	}
	if len(reply) != sapReplyLen || reply[0] != 2 ||
		reply[17] != 0 || reply[18] != 0 || reply[19] != 4 || reply[20] != 0xE0 {
		return errors.New("auth: unsupported SAP setup reply framing")
	}
	logical, err := decodeSAPKeyMaterial(
		reply[21:21+sapMaterialLen],
		s.loader,
		reply[1:17],
		sapDecoderConstants[0:16],
		sapDecoderConstants[16:32],
	)
	if err != nil {
		return err
	}
	fields, err := parseSAPMaterialFields(logical, sapDecoderConstants[32:48])
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare(fields.final, s.setupNonce) != 1 {
		return errors.New("auth: SAP reply does not match setup nonce")
	}
	macKey, err := recoverSAPMacKey(fields.large[1])
	if err != nil {
		return err
	}
	blob, err := makeSAPSessionBlob(s.certificate, s.profile, fields.small[2], reply[sapTicketOffset:], s.deviceType)
	if err != nil {
		return err
	}
	s.macKey = macKey
	s.blob = blob
	return nil
}

// Sign computes the raw X-Apple-ActionSignature bytes for body.
func (s *SAPSession) Sign(body []byte) ([]byte, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	return s.SignWithNonce(body, nonce[:])
}

// SignWithNonce computes the deterministic X-Apple-ActionSignature bytes for body and a 16-byte nonce.
func (s *SAPSession) SignWithNonce(body, nonce []byte) ([]byte, error) {
	if !s.Ready() {
		return nil, errors.New("auth: SAP session not established")
	}
	return signSAPRequest(s.macKey, nonce, s.blob, body)
}

// signSAPRequest computes a SAP request signature from raw session material.
func signSAPRequest(sessionKey, nonce, sessionBlob, body []byte) ([]byte, error) {
	if len(sessionKey) != 16 || len(nonce) != 16 {
		return nil, errors.New("auth: SAP session key and nonce must be 16 bytes")
	}
	if len(sessionBlob) != sapMinBlob && len(sessionBlob) != sapMaxBlob {
		return nil, errors.New("auth: unsupported SAP session blob length")
	}
	if len(body) > 1<<20 {
		return nil, errors.New("auth: SAP request body too large")
	}
	h := sha1.New()
	h.Write(sessionBlob)
	h.Write(body)
	var msg [32]byte
	copy(msg[:20], h.Sum(nil))

	prev := append([]byte(nil), nonce...)
	for off := 0; off < 32; off += 16 {
		blk := make([]byte, 16)
		for i := 0; i < 16; i++ {
			blk[i] = prev[i] ^ msg[off+i]
		}
		var err error
		prev, err = aesBlockDecrypt(sessionKey, blk)
		if err != nil {
			return nil, err
		}
	}

	out := make([]byte, 0, 1+16+16+4+len(sessionBlob))
	out = append(out, 2)
	out = append(out, nonce...)
	out = append(out, prev...)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(sessionBlob)))
	out = append(out, lenBuf[:]...)
	out = append(out, sessionBlob...)
	return out, nil
}

// openSAPSession fetches the SAP setup certificate from bag, runs the handshake,
// and returns a ready SAPSession.
func openSAPSession(ctx context.Context, hc *http.Client, bag map[string]any, commonHeaders map[string]string, platform string) (*SAPSession, error) {
	return openSAPSessionWithDeviceType(ctx, hc, bag, commonHeaders, platform, 66)
}

func openSAPSessionWithDeviceType(ctx context.Context, hc *http.Client, bag map[string]any, commonHeaders map[string]string, platform string, deviceType uint32) (*SAPSession, error) {
	if platform == "" {
		platform = "android"
	}
	var contentType string
	switch platform {
	case "android":
		contentType = "application/x-apple-plist"
	case "macos", "windows":
		contentType = "application/x-plist"
	default:
		return nil, fmt.Errorf("auth: unsupported SAP platform %q", platform)
	}
	if deviceType == 0 {
		deviceType = 66
	}
	certURL, _ := bag["sign-sap-setup-cert"].(string)
	setupURL, _ := bag["sign-sap-setup"].(string)
	if certURL == "" || setupURL == "" {
		return nil, errors.New("auth: bag missing SAP setup endpoints")
	}

	if platform == "android" {
		probeCtx, cancel := context.WithTimeout(ctx, xpRegisterTimeout)
		_, _, _, _ = doHTTP(probeCtx, hc, http.MethodGet, xpRegisterURL, map[string]string{
			"User-Agent": commonHeaders["User-Agent"],
		}, nil)
		cancel()
	}

	status, _, body, err := doHTTP(ctx, hc, http.MethodGet, certURL, commonHeaders, nil)
	if err != nil {
		return nil, fmt.Errorf("auth: fetch SAP cert: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("auth: SAP cert HTTP %d", status)
	}
	certDoc, err := decodePlistOrJSON(body)
	if err != nil {
		return nil, fmt.Errorf("auth: decode SAP cert reply: %w", err)
	}
	certRaw, err := extractBytesField(certDoc, "sign-sap-setup-cert")
	if err != nil {
		return nil, err
	}

	sess, err := newSAPSession(certRaw, nil, deviceType)
	if err != nil {
		return nil, err
	}
	setupBody, err := plist.MarshalXML(map[string]any{
		"sign-sap-setup-buffer": sess.Request(),
	})
	if err != nil {
		return nil, err
	}
	hdrs := make(map[string]string, len(commonHeaders)+1)
	for k, v := range commonHeaders {
		hdrs[k] = v
	}
	hdrs["Content-Type"] = contentType
	status, _, body, err = doHTTP(ctx, hc, http.MethodPost, setupURL, hdrs, setupBody)
	if err != nil {
		return nil, fmt.Errorf("auth: SAP setup: %w", err)
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("auth: SAP setup HTTP %d", status)
	}
	setupDoc, err := decodePlistOrJSON(body)
	if err != nil {
		return nil, fmt.Errorf("auth: decode SAP setup reply: %w", err)
	}
	reply, err := extractBytesField(setupDoc, "sign-sap-setup-buffer")
	if err != nil {
		return nil, err
	}
	if err := sess.Finish(reply); err != nil {
		return nil, err
	}
	return sess, nil
}

// Base64Sign is a convenience helper returning base64(Sign(body)).
func (s *SAPSession) Base64Sign(body []byte) (string, error) {
	sig, err := s.Sign(body)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sig), nil
}
