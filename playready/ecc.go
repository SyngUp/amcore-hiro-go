package playready

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/big"
)

const (
	prdScalarSize = 96
	p256CoordSize = 32
	p256PointSize = 64
)

// parseECCScalar96 parses a 96-byte PlayReady .prd ECC-P256 key slot.
// The first 32 bytes are the big-endian private scalar d. The remaining 64
// bytes are either all-zero padding or the uncompressed public point (X || Y);
// if non-zero, they are verified against d*G.
func parseECCScalar96(raw []byte) (*ecdsa.PrivateKey, error) {
	if len(raw) != prdScalarSize {
		return nil, fmt.Errorf("playready: expected %d-byte ECC key slot, got %d", prdScalarSize, len(raw))
	}
	curve := elliptic.P256()
	d := new(big.Int).SetBytes(raw[:p256CoordSize])
	if d.Sign() <= 0 || d.Cmp(curve.Params().N) >= 0 {
		return nil, errors.New("playready: ECC-P256 private scalar out of range")
	}
	x, y := curve.ScalarBaseMult(d.Bytes())
	priv := &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{
			Curve: curve,
			X:     x,
			Y:     y,
		},
		D: d,
	}
	tail := raw[p256CoordSize:]
	if !isAllZero(tail) {
		want := encodeP256Point(&priv.PublicKey)
		if !bytes.Equal(tail, want) {
			return nil, errors.New("playready: ECC-P256 public point in key slot does not match private scalar")
		}
	}
	return priv, nil
}

// encodeP256Point serializes a P-256 public key as 64-byte big-endian X || Y.
func encodeP256Point(pub *ecdsa.PublicKey) []byte {
	out := make([]byte, p256PointSize)
	pub.X.FillBytes(out[:p256CoordSize])
	pub.Y.FillBytes(out[p256CoordSize:])
	return out
}

// decodeP256Point parses a 64-byte big-endian X || Y P-256 point and verifies
// that it lies on the NIST P-256 curve.
func decodeP256Point(raw []byte) (*ecdsa.PublicKey, error) {
	if len(raw) != p256PointSize {
		return nil, fmt.Errorf("playready: expected %d-byte P-256 public key, got %d", p256PointSize, len(raw))
	}
	curve := elliptic.P256()
	x := new(big.Int).SetBytes(raw[:p256CoordSize])
	y := new(big.Int).SetBytes(raw[p256CoordSize:])
	if !curve.IsOnCurve(x, y) {
		return nil, errors.New("playready: P-256 point is not on curve")
	}
	return &ecdsa.PublicKey{Curve: curve, X: x, Y: y}, nil
}

func isAllZero(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

// signECDSARaw signs msg with ECDSA-P256-SHA256 and returns the 64-byte raw
// r || s signature used by PlayReady XMLDSig and BCERT.
func signECDSARaw(priv *ecdsa.PrivateKey, msg []byte) ([]byte, error) {
	digest := sha256.Sum256(msg)
	r, s, err := ecdsa.Sign(rand.Reader, priv, digest[:])
	if err != nil {
		return nil, err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return sig, nil
}

// verifyECDSARaw verifies a 64-byte raw r || s ECDSA-P256-SHA256 signature.
func verifyECDSARaw(pub *ecdsa.PublicKey, msg, sig []byte) bool {
	if len(sig) != 64 || pub == nil {
		return false
	}
	digest := sha256.Sum256(msg)
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	return ecdsa.Verify(pub, digest[:], r, s)
}

// elgamalDecrypt decrypts a 128-byte PlayReady ECC-P256 ElGamal ciphertext
// (P1.x || P1.y || P2.x || P2.y) using priv and returns the 32-byte big-endian
// X coordinate of the recovered plaintext point M = P2 - d*P1.
func elgamalDecrypt(priv *ecdsa.PrivateKey, ciphertext []byte) ([]byte, error) {
	if priv == nil || priv.D == nil {
		return nil, errors.New("playready: nil encryption private key")
	}
	if len(ciphertext) != 128 {
		return nil, fmt.Errorf("playready: expected 128-byte ElGamal ciphertext, got %d", len(ciphertext))
	}
	p1, err := decodeP256Point(ciphertext[:64])
	if err != nil {
		return nil, fmt.Errorf("playready: invalid ElGamal P1: %w", err)
	}
	p2, err := decodeP256Point(ciphertext[64:])
	if err != nil {
		return nil, fmt.Errorf("playready: invalid ElGamal P2: %w", err)
	}
	curve := elliptic.P256()
	sx, sy := curve.ScalarMult(p1.X, p1.Y, priv.D.Bytes())
	if sx == nil || sy == nil {
		return nil, errors.New("playready: degenerate ElGamal shared point")
	}
	// Negate S: -S = (S.x, p - S.y mod p).
	negSY := new(big.Int).Sub(curve.Params().P, sy)
	negSY.Mod(negSY, curve.Params().P)
	mx, my := curve.Add(p2.X, p2.Y, sx, negSY)
	if mx == nil || my == nil || !curve.IsOnCurve(mx, my) {
		return nil, errors.New("playready: ElGamal decryption produced invalid point")
	}
	out := make([]byte, 32)
	mx.FillBytes(out)
	return out, nil
}

// elgamalEncryptPoint encrypts a valid P-256 message point under recipientPub
// with PlayReady's ECC-P256 ElGamal scheme (P1 = k*G, P2 = M + k*R) and
// returns the 128-byte big-endian encoding P1.x || P1.y || P2.x || P2.y.
func elgamalEncryptPoint(recipientPub, messagePoint *ecdsa.PublicKey) ([]byte, error) {
	if recipientPub == nil || !elliptic.P256().IsOnCurve(recipientPub.X, recipientPub.Y) {
		return nil, errors.New("playready: invalid recipient P-256 public key")
	}
	if messagePoint == nil || !elliptic.P256().IsOnCurve(messagePoint.X, messagePoint.Y) {
		return nil, errors.New("playready: invalid plaintext P-256 point")
	}
	ephem, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	curve := elliptic.P256()
	p1x, p1y := ephem.PublicKey.X, ephem.PublicKey.Y
	sx, sy := curve.ScalarMult(recipientPub.X, recipientPub.Y, ephem.D.Bytes())
	p2x, p2y := curve.Add(messagePoint.X, messagePoint.Y, sx, sy)
	if p2x == nil || p2y == nil {
		return nil, errors.New("playready: degenerate ElGamal ciphertext")
	}
	out := make([]byte, 128)
	p1x.FillBytes(out[0:32])
	p1y.FillBytes(out[32:64])
	p2x.FillBytes(out[64:96])
	p2y.FillBytes(out[96:128])
	return out, nil
}

// elgamalEncrypt encrypts a 16-byte content key (with an optional 16-byte
// integrity key prefix) under recipient's P-256 public key using PlayReady's
// ECC-P256 ElGamal scheme. It adjusts the top byte(s) of the integrity prefix
// if needed so the 32-byte X coordinate maps to a valid point on P-256.
func elgamalEncrypt(pub *ecdsa.PublicKey, integrityKey, contentKey []byte) ([]byte, error) {
	out, _, err := elgamalEncryptWithIntegrity(pub, integrityKey, contentKey)
	return out, err
}

// elgamalEncryptWithIntegrity is elgamalEncrypt returning the final 16-byte
// integrity key encoded in the plaintext point (which may differ from
// integrityKey by one byte so that the 32-byte plaintext maps onto P-256).
func elgamalEncryptWithIntegrity(pub *ecdsa.PublicKey, integrityKey, contentKey []byte) ([]byte, []byte, error) {
	if pub == nil || !elliptic.P256().IsOnCurve(pub.X, pub.Y) {
		return nil, nil, errors.New("playready: invalid recipient P-256 public key")
	}
	if len(contentKey) != 16 {
		return nil, nil, fmt.Errorf("playready: content key must be 16 bytes, got %d", len(contentKey))
	}
	var plain [32]byte
	if len(integrityKey) == 16 {
		copy(plain[:16], integrityKey)
	} else {
		if _, err := rand.Read(plain[:16]); err != nil {
			return nil, nil, err
		}
	}
	copy(plain[16:], contentKey)

	curve := elliptic.P256()
	p := curve.Params().P
	b := curve.Params().B
	three := big.NewInt(3)

	// Find a valid curve point M = (Mx, My) keeping plain[16:32] (contentKey) intact.
	var mx, my *big.Int
	for attempt := 0; attempt < 256; attempt++ {
		cand := new(big.Int).SetBytes(plain[:])
		if cand.Cmp(p) < 0 {
			// rhs = x^3 - 3x + b mod p
			x3 := new(big.Int).Exp(cand, three, p)
			threeX := new(big.Int).Mul(three, cand)
			rhs := new(big.Int).Sub(x3, threeX)
			rhs.Add(rhs, b)
			rhs.Mod(rhs, p)
			root := new(big.Int).ModSqrt(rhs, p)
			if root != nil && curve.IsOnCurve(cand, root) {
				mx, my = cand, root
				break
			}
		}
		plain[0]++
	}
	if mx == nil {
		return nil, nil, errors.New("playready: failed to map key payload onto P-256")
	}

	// Pick random ephemeral scalar k in [1, N-1].
	ephem, err := ecdsa.GenerateKey(curve, rand.Reader)
	if err != nil {
		return nil, nil, err
	}
	p1x, p1y := ephem.PublicKey.X, ephem.PublicKey.Y
	sx, sy := curve.ScalarMult(pub.X, pub.Y, ephem.D.Bytes())
	p2x, p2y := curve.Add(mx, my, sx, sy)

	out := make([]byte, 128)
	p1x.FillBytes(out[0:32])
	p1y.FillBytes(out[32:64])
	p2x.FillBytes(out[64:96])
	p2y.FillBytes(out[96:128])
	return out, bytes.Clone(plain[:16]), nil
}
