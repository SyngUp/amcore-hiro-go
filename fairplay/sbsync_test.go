package fairplay

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func TestSBSyncParity(t *testing.T) {
	dsid := uint64(0x3E843A243)
	mid18, _ := hex.DecodeString("3b28f739c3319708347dde1836c1ab6eb66a")
	in60, _ := hex.DecodeString("dd61854cd4fb516f8730127ea7349bc41117d0ff5ef0b1619a99642e3444fddb9605dad7b298b01a632298e58850b4ea8769dfd0df0e68a010d2cfa3")
	ctx := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12}
	n4 := []byte{0x11, 0x22, 0x33, 0x44}
	t8 := make([]byte, 48)
	for i := range t8 {
		t8[i] = byte(i*7 + 3)
	}
	t9, _ := hex.DecodeString("0000000000000000000000006b14b636")
	t10, _ := hex.DecodeString("0000000432d0d3a3d82c81e42e3a3b6ceef70ceae324099486c37d74dcf3e3c8f612628bf43f4dcd472cd2db2c8ddc4b97a709b5a0dd1d86668d6f41861e33f8676812a8118f612a533f4c9bb9605a7c4173c7b6cce775d14dde661b3fefa97304e35a66290f46")
	t11, _ := hex.DecodeString("000000006b3c4334")
	pads := make([][]byte, 14)
	for i, spec := range tlvSpecs {
		p := make([]byte, spec.paddedLen-spec.defaultVLen)
		for j := range p {
			p[j] = byte(i + 1)
		}
		pads[i] = p
	}

	h20, macKey, rawK16, err := DeriveSBSyncKeys(ctx, dsid, mid18)
	if err != nil {
		t.Fatalf("DeriveKeys: %v", err)
	}
	if hex.EncodeToString(h20[:]) != "d3d60b98551d0048581e800bd982d39aec6ae5f6" {
		t.Fatalf("H20 = %x", h20)
	}
	if hex.EncodeToString(macKey[:]) != "fa5d8a63a73c8cb5acc47d44d01bdd3f2a10c337" {
		t.Fatalf("MACKey = %x", macKey)
	}
	if hex.EncodeToString(rawK16[:]) != "f49adb7bfe8a0577f8d7b7e9c3a06aa5" {
		t.Fatalf("RawK16 = %x", rawK16)
	}

	pkt, err := GenerateSBSync(dsid, SyncTypeTrack, in60, mid18, &SBSyncOptions{
		Context:   ctx,
		Timestamp: 1700000000,
		Nonce4:    n4,
		TLV8:      t8,
		TLV9:      t9,
		TLV10:     t10,
		TLV11:     t11,
		TLVPads:   pads,
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	sum := sha256.Sum256(pkt)
	wantSHA := "5b19aceff57ced4eb1b2eb487dd9ba2de150868d6540875451666b39cfe94eb2"
	if hex.EncodeToString(sum[:]) != wantSHA {
		t.Fatalf("708B packet SHA-256 = %x, want %s", sum, wantSHA)
	}

	dec, err := DecryptSBSync(pkt, dsid, mid18)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if !dec.HeaderOK || !dec.MACOK || len(dec.TLVs) != 14 {
		t.Fatalf("Decrypt failed: headerOK=%v macOK=%v tlvs=%d", dec.HeaderOK, dec.MACOK, len(dec.TLVs))
	}
	for _, tv := range dec.TLVs {
		if !tv.TagOK {
			t.Fatalf("TLV #%d tag mismatch", tv.Index)
		}
	}
}

func TestSBSyncDynamicRoundTrip(t *testing.T) {
	dsid := uint64(1234567890)
	mid18, err := MachineID18FromGUID("2c3362d531abd4c8b7ad8024e64f1d0a63ca.00000000000000.00000000000000.56630dc1f5028e.00000000000000.00000000000000")
	if err != nil {
		t.Fatalf("MachineID18FromGUID: %v", err)
	}
	in60 := make([]byte, 60)
	for i := range in60 {
		in60[i] = byte(i + 1)
	}
	pkt, err := GenerateSBSync(dsid, SyncTypeTrack, in60, mid18, nil)
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	dec, err := DecryptSBSync(pkt, dsid, mid18)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if !dec.HeaderOK || !dec.MACOK || len(dec.TLVs) != 14 {
		t.Fatalf("dynamic roundtrip failed")
	}
}
