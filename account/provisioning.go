package account

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
)

const (
	provStateSize    = 384
	provStorePktLen  = 260
	provGSAPktLen    = 276
	provChallengeMin = 324
	provPTMMarker    = uint32(0xED9281D8)

	PlatformMac     uint32 = 1
	PlatformWindows uint32 = 2
	PlatformAndroid uint32 = 4
)

// bodyEntropy carries the 84 random bytes embedded in a provisioning start body.
type bodyEntropy struct {
	SessionRandom []byte // 32B
	FirstNonce    []byte // 20B
	SecondNonce   []byte // 20B
	Padding       []byte // 12B
}

type provMatrixColumn struct {
	sourceByte byte
	rowMask    byte
	columnMap  [8]byte
}

type provMatrixCodec struct {
	offset      byte
	basisOffset [8]byte
	columns     [8]provMatrixColumn
}

type responseKeyParams struct {
	inputMatrixCodecs [4]provMatrixCodec
	encodedKeyMaps    [4][8]byte
	decodedKeyMaps    [4][8]byte
	roundKeyMasks     [176]byte
}

type spimParams struct {
	key [16]byte
	iv  [16]byte
}

type selectorParams struct {
	key       [16]byte
	iv        [16]byte
	inputMask [16]byte
}

type provStartParams struct {
	selector    selectorParams
	hardware    [272]byte
	spim        spimParams
	responseKey responseKeyParams
	hashSuffix  [24]byte
	digestKey   [16]byte
}

type provEndParams struct {
	spim             spimParams
	responseKey      responseKeyParams
	keyDerivationKey [16]byte
	authKey          [16]byte
}

func readProvMatrixCodec(r *paramReader) (provMatrixCodec, error) {
	var out provMatrixCodec
	off, err := r.readByte()
	if err != nil {
		return out, err
	}
	out.offset = off
	bo, err := r.read(8)
	if err != nil {
		return out, err
	}
	copy(out.basisOffset[:], bo)
	for i := 0; i < 8; i++ {
		sb, err := r.readByte()
		if err != nil {
			return out, err
		}
		rm, err := r.readByte()
		if err != nil {
			return out, err
		}
		cm, err := r.read(8)
		if err != nil {
			return out, err
		}
		out.columns[i].sourceByte = sb
		out.columns[i].rowMask = rm
		copy(out.columns[i].columnMap[:], cm)
	}
	return out, nil
}

func readResponseKeyParams(r *paramReader) (responseKeyParams, error) {
	var out responseKeyParams
	for i := 0; i < 4; i++ {
		mc, err := readProvMatrixCodec(r)
		if err != nil {
			return out, err
		}
		out.inputMatrixCodecs[i] = mc
	}
	for i := 0; i < 4; i++ {
		b, err := r.read(8)
		if err != nil {
			return out, err
		}
		copy(out.encodedKeyMaps[i][:], b)
	}
	for i := 0; i < 4; i++ {
		b, err := r.read(8)
		if err != nil {
			return out, err
		}
		copy(out.decodedKeyMaps[i][:], b)
	}
	m, err := r.read(176)
	if err != nil {
		return out, err
	}
	copy(out.roundKeyMasks[:], m)
	return out, nil
}

func parseProvStartParams() (provStartParams, error) {
	var out provStartParams
	r := &paramReader{data: adiParamRequestData[:]}
	k, err := r.read(16)
	if err != nil {
		return out, err
	}
	iv, err := r.read(16)
	if err != nil {
		return out, err
	}
	im, err := r.read(16)
	if err != nil {
		return out, err
	}
	copy(out.selector.key[:], k)
	copy(out.selector.iv[:], iv)
	copy(out.selector.inputMask[:], im)
	hw, err := r.read(272)
	if err != nil {
		return out, err
	}
	copy(out.hardware[:], hw)
	sk, err := r.read(16)
	if err != nil {
		return out, err
	}
	siv, err := r.read(16)
	if err != nil {
		return out, err
	}
	copy(out.spim.key[:], sk)
	copy(out.spim.iv[:], siv)
	rk, err := readResponseKeyParams(r)
	if err != nil {
		return out, err
	}
	out.responseKey = rk
	hs, err := r.read(24)
	if err != nil {
		return out, err
	}
	copy(out.hashSuffix[:], hs)
	dk, err := r.read(16)
	if err != nil {
		return out, err
	}
	copy(out.digestKey[:], dk)
	if r.cursor != 988 {
		return out, fmt.Errorf("auth: request params cursor %d != 988", r.cursor)
	}
	return out, nil
}

func parseProvEndParams() (provEndParams, error) {
	var out provEndParams
	r := &paramReader{data: adiParamEndData[:]}
	sk, err := r.read(16)
	if err != nil {
		return out, err
	}
	siv, err := r.read(16)
	if err != nil {
		return out, err
	}
	copy(out.spim.key[:], sk)
	copy(out.spim.iv[:], siv)
	rk, err := readResponseKeyParams(r)
	if err != nil {
		return out, err
	}
	out.responseKey = rk
	kd, err := r.read(16)
	if err != nil {
		return out, err
	}
	ak, err := r.read(16)
	if err != nil {
		return out, err
	}
	copy(out.keyDerivationKey[:], kd)
	copy(out.authKey[:], ak)
	if r.cursor != len(r.data) {
		return out, errors.New("auth: unread bytes in end parameters")
	}
	return out, nil
}

func invertByteMap(basis [8]byte) ([8]byte, error) {
	var rows [8]uint16
	for row := uint(0); row < 8; row++ {
		val := uint16(1) << (8 + row)
		for col := uint(0); col < 8; col++ {
			if basis[col]&(1<<row) != 0 {
				val |= 1 << col
			}
		}
		rows[row] = val
	}
	for col := uint(0); col < 8; col++ {
		pivot := int(col)
		for pivot < 8 && (rows[pivot]&(1<<col)) == 0 {
			pivot++
		}
		if pivot == 8 {
			return [8]byte{}, errors.New("auth: singular linear map")
		}
		rows[col], rows[pivot] = rows[pivot], rows[col]
		for row := 0; row < 8; row++ {
			if row != int(col) && (rows[row]&(1<<col)) != 0 {
				rows[row] ^= rows[col]
			}
		}
	}
	var inv [8]byte
	for col := uint(0); col < 8; col++ {
		for row := uint(0); row < 8; row++ {
			if rows[row]&(1<<(8+col)) != 0 {
				inv[col] |= 1 << row
			}
		}
	}
	return inv, nil
}

func decodeResponseKey(material []byte, p responseKeyParams) ([]byte, error) {
	if len(material) != 240 {
		return nil, fmt.Errorf("auth: expected 240B SPIM material, got %d", len(material))
	}
	encMat := material[176:240]
	var inverses [4][8]byte
	for idx, mc := range p.inputMatrixCodecs {
		basis := mc.basisOffset
		for _, col := range mc.columns {
			if int(col.sourceByte) >= len(encMat) {
				return nil, errors.New("auth: invalid SPIM matrix source byte")
			}
			img := applyLinear(col.columnMap[:], encMat[col.sourceByte])
			for bit := uint(0); bit < 8; bit++ {
				if (col.rowMask>>bit)&1 != 0 {
					basis[bit] ^= img
				}
			}
		}
		inv, err := invertByteMap(basis)
		if err != nil {
			return nil, err
		}
		inverses[idx] = inv
	}
	var sched [11][16]byte
	for pos := 0; pos < 176; pos++ {
		row := pos % 4
		encoded := applyLinear(p.encodedKeyMaps[row][:], material[pos]) ^ p.roundKeyMasks[pos]
		decoded := applyLinear(inverses[row][:], encoded)
		sched[pos/16][pos%16] = applyLinear(p.decodedKeyMaps[row][:], decoded)
	}
	expanded, err := expandAES128Key(sched[0][:])
	if err != nil {
		return nil, err
	}
	if expanded != sched {
		return nil, errors.New("auth: SPIM response round keys do not form an AES-128 schedule")
	}
	return sched[0][:], nil
}

func decodeSPIMMaterial(ct []byte, p spimParams) ([]byte, error) {
	if len(ct) != 240 {
		return nil, fmt.Errorf("auth: expected 240B SPIM ciphertext, got %d", len(ct))
	}
	prev := p.iv[:]
	out := make([]byte, 240)
	for off := 0; off < 240; off += 16 {
		blk := ct[off : off+16]
		pt, err := aesBlockDecrypt(p.key[:], blk)
		if err != nil {
			return nil, err
		}
		for i := 0; i < 16; i++ {
			out[off+i] = pt[i] ^ prev[i]
		}
		prev = blk
	}
	return out, nil
}

func provMixState(state []byte, distanceForward bool) {
	for i := 0; i < 1536; i++ {
		var first, second, third byte
		if distanceForward {
			first = state[(i+provStateSize-13)%provStateSize]
			second = state[(i+provStateSize-57)%provStateSize]
			third = state[(i+provStateSize-155)%provStateSize]
		} else {
			u := uint32(i)
			first = state[(u-13)%provStateSize]
			second = state[(u-57)%provStateSize]
			third = state[(u-155)%provStateSize]
		}
		slot := i % provStateSize
		v := state[slot]
		v = (v ^ byte(provRotl8(uint32(first), 3))) + byte(provRotl8(uint32(second), 5)) - byte(provRotl8(uint32(third), 7))
		state[slot] = v
	}
}

func makeProvisioningHardwareSeed(hwHash, params []byte) ([]byte, error) {
	if len(hwHash) != 20 || len(params) != 128 {
		return nil, errors.New("auth: expected 20B hardware hash and 128B params")
	}
	lenSum := 43
	for i := 0; i < 146; i++ {
		lenSum = (lenSum + 14*(int(hwHash[i%20])%177)) % 177
	}
	out := make([]byte, 80+lenSum)
	for i := range out {
		out[i] = 0xE5
	}
	state := make([]byte, provStateSize)
	for i := 0; i < provStateSize; i++ {
		state[i] = hwHash[i%20]
	}
	provMixState(state, true)
	adjustHardwareSeed(state, out, params)
	size := len(out)
	for i := 0; i < provStateSize; i++ {
		out[i%size] ^= state[i]
	}
	for i := 0; i < 256; i++ {
		first := out[(i+size-(7%size))%size]
		second := out[(i+size-(37%size))%size]
		third := out[(i+size-(177%size))%size]
		out[i%size] ^= byte(provRotl8(uint32(first), 1)) ^ byte(provRotl8(uint32(second), 6)) ^ byte(provRotl8(uint32(third), 5))
	}
	for i := range out {
		out[i] -= 0x92
	}
	return out, nil
}

func mixProvisioningHardwareSeed(data, params []byte) ([]byte, error) {
	if len(data) < 80 || len(data) > 256 || len(params) != 128 {
		return nil, errors.New("auth: expected 80..256B seed and 128B params")
	}
	n := len(data)
	lenSum := 11
	for i := 0; i < n+172; i++ {
		dec := data[i%n] + 0x92
		lenSum = (lenSum + 34*(int(dec)%41)) % 41
	}
	out := make([]byte, 20+lenSum)
	for i := range out {
		out[i] = 0x87
	}
	state := make([]byte, provStateSize)
	for i := 0; i < provStateSize; i++ {
		state[i] = data[i%n] + 0x92
	}
	provMixState(state, false)
	adjustHardwareMixer(state, out, params)
	size := len(out)
	for i := 0; i < provStateSize; i++ {
		out[i%size] ^= state[i]
	}
	for i := 0; i < 256; i++ {
		u := uint32(i)
		first := out[int((u-7)%uint32(size))]
		second := out[int((u-37)%uint32(size))]
		third := out[int((u-177)%uint32(size))]
		out[i%size] ^= byte(provRotl8(uint32(first), 1)) ^ byte(provRotl8(uint32(second), 6)) ^ byte(provRotl8(uint32(third), 5))
	}
	return out, nil
}

// makeProvisioningHardwareDigest computes the 20-byte hardware digest from hardwareHash and 256B params.
func makeProvisioningHardwareDigest(hwHash, params256 []byte) ([]byte, error) {
	if len(params256) != 256 {
		return nil, errors.New("auth: expected 256B hardware params")
	}
	seed, err := makeProvisioningHardwareSeed(hwHash, params256[:128])
	if err != nil {
		return nil, err
	}
	mixed, err := mixProvisioningHardwareSeed(seed, params256[128:256])
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum(mixed)
	return sum[:], nil
}

func encryptProvInput(data, key, iv, inputMask []byte) ([]byte, error) {
	if len(data) != 32 {
		return nil, errors.New("auth: expected 32B provisioning input")
	}
	prev := append([]byte(nil), iv...)
	out := make([]byte, 32)
	for off := 0; off < 32; off += 16 {
		blk := make([]byte, 16)
		for i := 0; i < 16; i++ {
			blk[i] = data[off+i] ^ inputMask[i] ^ prev[i]
		}
		enc, err := aesBlockEncrypt(key, blk)
		if err != nil {
			return nil, err
		}
		prev = enc
		copy(out[off:off+16], prev)
	}
	return out, nil
}

func takeSelectorEntropy(randomBytes []byte) ([]byte, error) {
	out := make([]byte, 0, 32)
	for _, b := range randomBytes {
		if b != 0 {
			out = append(out, b)
			if len(out) == 32 {
				return out, nil
			}
		}
	}
	return nil, errors.New("auth: provisioning selector needs 32 nonzero random bytes")
}

func hasEndPacketFormat(pkt []byte) bool {
	switch len(pkt) {
	case 311, 375, 487, 503:
	default:
		return false
	}
	ver := binary.BigEndian.Uint32(pkt[0:4])
	payloadSize := binary.BigEndian.Uint32(pkt[20:24])
	marker := binary.BigEndian.Uint32(pkt[len(pkt)-31 : len(pkt)-27])
	return ver == 4 && int(payloadSize) == len(pkt)-55 && marker == provPTMMarker
}

func transformEndDigest(digest, key []byte) ([]byte, error) {
	enc, err := aesBlockEncrypt(key, digest[:16])
	if err != nil {
		return nil, err
	}
	out := make([]byte, 20)
	copy(out[:16], enc)
	copy(out[16:20], digest[16:20])
	return out, nil
}

func verifyEndPacket(pkt, authKey []byte) bool {
	if !hasEndPacketFormat(pkt) {
		return false
	}
	sum := sha1.Sum(pkt[4 : len(pkt)-27])
	exp, err := transformEndDigest(sum[:], authKey)
	if err != nil {
		return false
	}
	return subtle.ConstantTimeCompare(exp, pkt[len(pkt)-27:len(pkt)-7]) == 1
}

// storeProvisioningSession manages the StartProvisioning -> EndProvisioning handshake
// to build a 272-byte Store ADI StateBody.
type storeProvisioningSession struct {
	challenge []byte
	startBody []byte
	packet    []byte
}

// newStoreProvisioningSession creates a provisioning session and its 260-byte clientData request.
func newStoreProvisioningSession(challenge, selectorRandom, hwHash []byte, entropy bodyEntropy, nonce []byte, unixSeconds uint32) (*storeProvisioningSession, error) {
	if len(nonce) != 16 || len(hwHash) != 20 {
		return nil, errors.New("auth: nonce must be 16B and hardware_hash 20B")
	}
	if len(entropy.SessionRandom) != 32 || len(entropy.FirstNonce) != 20 || len(entropy.SecondNonce) != 20 || len(entropy.Padding) != 12 {
		return nil, errors.New("auth: invalid bodyEntropy lengths")
	}
	if len(challenge) < provChallengeMin {
		return nil, errors.New("auth: provisioning challenge truncated")
	}
	if binary.BigEndian.Uint32(challenge[0:4]) != 4 ||
		binary.BigEndian.Uint32(challenge[4:8]) != 240 ||
		binary.BigEndian.Uint32(challenge[264:268]) != 52 ||
		binary.BigEndian.Uint32(challenge[268:272]) != 4 {
		return nil, errors.New("auth: unsupported provisioning challenge layout")
	}

	start, err := parseProvStartParams()
	if err != nil {
		return nil, err
	}
	sourceKey := adiParamRequestData[988:1004]
	sourceIV := adiParamRequestData[1004:1020]
	selected, err := takeSelectorEntropy(selectorRandom)
	if err != nil {
		return nil, err
	}
	zeroMask := make([]byte, 16)
	selIn, err := encryptProvInput(selected, sourceKey, sourceIV, zeroMask)
	if err != nil {
		return nil, err
	}
	for i := range selIn {
		selIn[i] ^= start.selector.inputMask[i%16]
	}

	encMat, err := encryptProvInput(selIn, start.selector.key[:], start.selector.iv[:], start.selector.inputMask[:])
	if err != nil {
		return nil, err
	}
	hwDigest, err := makeProvisioningHardwareDigest(hwHash, start.hardware[:256])
	if err != nil {
		return nil, err
	}
	hwEnc, err := aesBlockEncrypt(start.hardware[256:272], hwDigest[:16])
	if err != nil {
		return nil, err
	}
	hwTag := make([]byte, 20)
	copy(hwTag[:16], hwEnc)
	copy(hwTag[16:20], hwDigest[16:20])

	startBody := make([]byte, 160)
	binary.BigEndian.PutUint32(startBody[0:4], 32)
	copy(startBody[4:36], encMat)
	binary.BigEndian.PutUint32(startBody[36:40], 32)
	copy(startBody[40:72], entropy.SessionRandom)
	copy(startBody[72:92], hwTag)
	copy(startBody[92:112], entropy.FirstNonce)
	copy(startBody[112:132], entropy.SecondNonce)
	binary.BigEndian.PutUint64(startBody[132:140], 0xFFFFFFFFFFFFFFFF) // dsid = -1
	binary.BigEndian.PutUint32(startBody[140:144], unixSeconds)
	binary.BigEndian.PutUint32(startBody[144:148], 2) // platform = 2
	copy(startBody[148:160], entropy.Padding)

	material, err := decodeSPIMMaterial(challenge[8:248], start.spim)
	if err != nil {
		return nil, err
	}
	respKey, err := decodeResponseKey(material, start.responseKey)
	if err != nil {
		return nil, err
	}
	prev := append([]byte(nil), nonce...)
	ct := make([]byte, 144)
	for off := 0; off < 144; off += 16 {
		blk := make([]byte, 16)
		for i := 0; i < 16; i++ {
			blk[i] = prev[i] ^ startBody[off+i]
		}
		enc, err := aesBlockEncrypt(respKey, blk)
		if err != nil {
			return nil, err
		}
		prev = enc
		copy(ct[off:off+16], prev)
	}
	digParam, err := aesBlockDecrypt(start.digestKey[:], challenge[248:264])
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write(ct)
	h.Write(digParam)
	h.Write(start.hashSuffix[:])
	tag := h.Sum(nil)

	pkt := make([]byte, provStorePktLen)
	pkt[3] = 4
	copy(pkt[4:20], nonce)
	pkt[23] = 144
	copy(pkt[24:168], ct)
	copy(pkt[168:200], tag)
	copy(pkt[200:260], challenge[264:324])

	return &storeProvisioningSession{
		challenge: append([]byte(nil), challenge...),
		startBody: startBody,
		packet:    pkt,
	}, nil
}

// Request returns the 260-byte clientData packet for amd-finish-provisioning.
func (s *storeProvisioningSession) Request() []byte {
	return append([]byte(nil), s.packet...)
}

// Finish decrypts settingInfo (PTM) with transportKey (trustKey) and returns a Store StateBody.
func (s *storeProvisioningSession) Finish(ptm, trustKey []byte) (StateBody, error) {
	if len(trustKey) != 16 {
		return StateBody{}, errors.New("auth: transport key must be 16 bytes")
	}
	end, err := parseProvEndParams()
	if err != nil {
		return StateBody{}, err
	}
	if !verifyEndPacket(ptm, end.authKey[:]) {
		return StateBody{}, errors.New("auth: PTM packet framing or authentication is invalid")
	}
	material, err := decodeSPIMMaterial(s.challenge[8:248], end.spim)
	if err != nil {
		return StateBody{}, err
	}
	respKey, err := decodeResponseKey(material, end.responseKey)
	if err != nil {
		return StateBody{}, err
	}
	inter, err := aesBlockEncrypt(respKey, trustKey)
	if err != nil {
		return StateBody{}, err
	}
	payloadKey, err := aesBlockEncrypt(end.keyDerivationKey[:], inter)
	if err != nil {
		return StateBody{}, err
	}
	size := len(ptm) - 55
	payload := make([]byte, size)
	prev := ptm[4:20]
	for off := 0; off < size; off += 16 {
		blk := ptm[24+off : 24+off+16]
		pt, err := aesBlockDecrypt(payloadKey, blk)
		if err != nil {
			return StateBody{}, err
		}
		n := min(16, size-off)
		for i := 0; i < n; i++ {
			payload[off+i] = pt[i] ^ prev[i]
		}
		prev = blk
	}
	if len(payload) != 320 {
		return StateBody{}, fmt.Errorf("auth: unsupported store provisioning payload length %d", len(payload))
	}
	if binary.BigEndian.Uint32(payload[0:4]) != 272 || binary.BigEndian.Uint32(payload[276:280]) != 32 {
		return StateBody{}, errors.New("auth: unsupported store provisioning payload fields")
	}
	if !bytes.Equal(s.startBody[40:72], payload[280:312]) {
		return StateBody{}, errors.New("auth: store response belongs to a different start session")
	}
	sb := StateBody{
		Profile:       ProfileStore,
		ProfileData:   append([]byte(nil), s.startBody[72:132]...),
		Secondary:     append([]byte(nil), payload[4:276]...),
		EncryptedSeed: append([]byte(nil), s.startBody[4:36]...),
		ExtraData:     make([]byte, 8),
	}
	if err := sb.Validate(); err != nil {
		return StateBody{}, err
	}
	return sb, nil
}

func gsaSecondarySizeForPlatform(platform uint32) (int, bool) {
	switch platform {
	case PlatformMac:
		return 400, true
	case PlatformWindows:
		return WindowsSecondarySize, true
	case PlatformAndroid:
		return 384, true
	default:
		return 0, false
	}
}

func verifyChallenge(spim, authKey []byte) bool {
	if len(spim) != 347 {
		return false
	}
	if binary.BigEndian.Uint32(spim[0:4]) != 4 ||
		binary.BigEndian.Uint32(spim[4:8]) != 240 ||
		binary.BigEndian.Uint32(spim[264:268]) != 52 ||
		binary.BigEndian.Uint32(spim[268:272]) != 4 ||
		binary.BigEndian.Uint32(spim[320:324]) != provPTMMarker {
		return false
	}
	sum := sha1.Sum(spim[4:324])
	tag, err := transformEndDigest(sum[:], authKey)
	if err != nil || len(tag) != 20 {
		return false
	}
	return subtle.ConstantTimeCompare(tag, spim[324:344]) == 1
}

// grandSlamProvisioningSession manages the StartProvisioning -> EndProvisioning
// handshake to build a GrandSlam (Mac/Windows/Android) ADI StateBody (276-byte CPIM).
type grandSlamProvisioningSession struct {
	challenge []byte
	platform  uint32
	startBody []byte
	packet    []byte
}

func newGrandSlamProvisioningSession(challenge, selectorRandom, hwHash []byte, entropy bodyEntropy, nonce []byte, unixSeconds, platform uint32) (*grandSlamProvisioningSession, error) {
	if _, ok := gsaSecondarySizeForPlatform(platform); !ok {
		return nil, fmt.Errorf("auth: unsupported GrandSlam provisioning platform %d", platform)
	}
	if len(nonce) != 16 || len(hwHash) != 20 {
		return nil, errors.New("auth: nonce must be 16B and hardware_hash 20B")
	}
	if len(entropy.SessionRandom) != 32 || len(entropy.FirstNonce) != 20 || len(entropy.SecondNonce) != 20 || len(entropy.Padding) != 12 {
		return nil, errors.New("auth: invalid bodyEntropy lengths")
	}
	end, err := parseProvEndParams()
	if err != nil {
		return nil, err
	}
	if !verifyChallenge(challenge, end.authKey[:]) {
		return nil, errors.New("auth: SPIM challenge framing or authentication is invalid")
	}

	start, err := parseProvStartParams()
	if err != nil {
		return nil, err
	}
	sourceKey := adiParamRequestData[988:1004]
	sourceIV := adiParamRequestData[1004:1020]
	selected, err := takeSelectorEntropy(selectorRandom)
	if err != nil {
		return nil, err
	}
	zeroMask := make([]byte, 16)
	selIn, err := encryptProvInput(selected, sourceKey, sourceIV, zeroMask)
	if err != nil {
		return nil, err
	}
	for i := range selIn {
		selIn[i] ^= start.selector.inputMask[i%16]
	}

	encMat, err := encryptProvInput(selIn, start.selector.key[:], start.selector.iv[:], start.selector.inputMask[:])
	if err != nil {
		return nil, err
	}
	hwDigest, err := makeProvisioningHardwareDigest(hwHash, start.hardware[:256])
	if err != nil {
		return nil, err
	}
	hwEnc, err := aesBlockEncrypt(start.hardware[256:272], hwDigest[:16])
	if err != nil {
		return nil, err
	}
	hwTag := make([]byte, 20)
	copy(hwTag[:16], hwEnc)
	copy(hwTag[16:20], hwDigest[16:20])

	startBody := make([]byte, 160)
	binary.BigEndian.PutUint32(startBody[0:4], 32)
	copy(startBody[4:36], encMat)
	binary.BigEndian.PutUint32(startBody[36:40], 32)
	copy(startBody[40:72], entropy.SessionRandom)
	copy(startBody[72:92], hwTag)
	copy(startBody[92:112], entropy.FirstNonce)
	copy(startBody[112:132], entropy.SecondNonce)
	binary.BigEndian.PutUint64(startBody[132:140], 0xFFFFFFFFFFFFFFFE) // dsid = -2
	binary.BigEndian.PutUint32(startBody[140:144], unixSeconds)
	binary.BigEndian.PutUint32(startBody[144:148], platform)
	copy(startBody[148:160], entropy.Padding)

	material, err := decodeSPIMMaterial(challenge[8:248], start.spim)
	if err != nil {
		return nil, err
	}
	respKey, err := decodeResponseKey(material, start.responseKey)
	if err != nil {
		return nil, err
	}
	prev := append([]byte(nil), nonce...)
	ct := make([]byte, 160)
	for off := 0; off < 160; off += 16 {
		blk := make([]byte, 16)
		for i := 0; i < 16; i++ {
			blk[i] = prev[i] ^ startBody[off+i]
		}
		enc, err := aesBlockEncrypt(respKey, blk)
		if err != nil {
			return nil, err
		}
		prev = enc
		copy(ct[off:off+16], prev)
	}
	digParam, err := aesBlockDecrypt(start.digestKey[:], challenge[248:264])
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write(ct)
	h.Write(digParam)
	h.Write(start.hashSuffix[:])
	tag := h.Sum(nil)

	pkt := make([]byte, provGSAPktLen)
	pkt[3] = 5
	copy(pkt[4:20], nonce)
	pkt[23] = 160
	copy(pkt[24:184], ct)
	copy(pkt[184:216], tag)
	copy(pkt[216:276], challenge[264:324])

	return &grandSlamProvisioningSession{
		challenge: append([]byte(nil), challenge...),
		platform:  platform,
		startBody: startBody,
		packet:    pkt,
	}, nil
}

func (s *grandSlamProvisioningSession) Request() []byte {
	return append([]byte(nil), s.packet...)
}

func (s *grandSlamProvisioningSession) Finish(ptm, trustKey []byte) (StateBody, error) {
	if len(trustKey) != 16 {
		return StateBody{}, errors.New("auth: trust key must be 16 bytes")
	}
	end, err := parseProvEndParams()
	if err != nil {
		return StateBody{}, err
	}
	if !verifyEndPacket(ptm, end.authKey[:]) {
		return StateBody{}, errors.New("auth: PTM packet framing or authentication is invalid")
	}
	material, err := decodeSPIMMaterial(s.challenge[8:248], end.spim)
	if err != nil {
		return StateBody{}, err
	}
	respKey, err := decodeResponseKey(material, end.responseKey)
	if err != nil {
		return StateBody{}, err
	}
	inter, err := aesBlockEncrypt(respKey, trustKey)
	if err != nil {
		return StateBody{}, err
	}
	payloadKey, err := aesBlockEncrypt(end.keyDerivationKey[:], inter)
	if err != nil {
		return StateBody{}, err
	}
	size := len(ptm) - 55
	payload := make([]byte, size)
	prev := ptm[4:20]
	for off := 0; off < size; off += 16 {
		blk := ptm[24+off : 24+off+16]
		pt, err := aesBlockDecrypt(payloadKey, blk)
		if err != nil {
			return StateBody{}, err
		}
		n := min(16, size-off)
		for i := 0; i < n; i++ {
			payload[off+i] = pt[i] ^ prev[i]
		}
		prev = blk
	}
	platform := binary.BigEndian.Uint32(s.startBody[144:148])
	secSize, ok := gsaSecondarySizeForPlatform(platform)
	if !ok || len(payload) != secSize+48 {
		return StateBody{}, fmt.Errorf("auth: unsupported GrandSlam provisioning payload length %d", len(payload))
	}
	if int(binary.BigEndian.Uint32(payload[0:4])) != secSize ||
		binary.BigEndian.Uint32(payload[secSize+4:secSize+8]) != 32 {
		return StateBody{}, errors.New("auth: unsupported GrandSlam provisioning payload fields")
	}
	if subtle.ConstantTimeCompare(s.startBody[40:72], payload[secSize+8:secSize+40]) != 1 {
		return StateBody{}, errors.New("auth: GrandSlam response belongs to a different start session")
	}
	sb := StateBody{
		Profile:       ProfileGrandSlam,
		ProfileData:   append([]byte(nil), s.startBody[72:132]...),
		Secondary:     append([]byte(nil), payload[4:4+secSize]...),
		EncryptedSeed: append([]byte(nil), s.startBody[4:36]...),
		ExtraData:     make([]byte, 8),
	}
	if err := sb.Validate(); err != nil {
		return StateBody{}, err
	}
	return sb, nil
}
