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

	h20, macKey, rawK16, err := deriveSBSyncKeys(ctx, dsid, mid18)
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

	dec, err := decryptSBSync(pkt, dsid, mid18)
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
	dec, err := decryptSBSync(pkt, dsid, mid18)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}
	if !dec.HeaderOK || !dec.MACOK || len(dec.TLVs) != 14 {
		t.Fatalf("dynamic roundtrip failed")
	}
}

func TestSBSyncBootstrapGolden(t *testing.T) {
	dec := func(s string) []byte { b, _ := hex.DecodeString(s); return b }
	pads := make([][]byte, 14)
	for i, s := range []string{
		"b3bf17e2880a79be5513853b",
		"a072da805346696b",
		"79d1ad4abfd05877765c00b3",
		"ac38cbe524a8aef45d0a4716",
		"b33d90f52daa9600a6e52596",
		"ef4b2fcb99483f56",
		"ed228f00",
		"fc7debe09d3fa05ab048d8bf",
		"bb41cb9704d2edac23b9d8f074716749",
		"3e5a5a42d57609b6205a7215008cc0aa",
		"c084f81812df68fac97ad4a75695e2",
		"b8f5e39a204a5431",
		"095b32d56bbf7003cd0d43e7ec0ffb34",
		"7dec91f7a5370abd22bb41a3",
	} {
		pads[i] = dec(s)
	}
	pkt, err := GenerateSBSync(8535518152350292711, SyncTypeTrack, dec("688bd5d7ee9faa0f75d861dacc597a7475b952619ef6f1ef1b92392a9f034bdc73191eecaaf565a956c4c7adbe0ddadf87b9abc7141c4b7a053be5e5"), dec("5a775c7a14b088ec4f84110593938b5df8bc"), &SBSyncOptions{
		Context: dec("3e1428d58de50ce7a4a7c7f1"), Timestamp: 218632771, Nonce4: dec("ce9e9d8b"), TLV8: dec("803dd2dc064e1d78ea53abb120e895ec171f29741819b7230695c547f457dd3401973f022c284adeb5b9a71248dabd71"), TLVPads: pads, Bootstrap: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(pkt)
	if hex.EncodeToString(sum[:]) != "f2bdff841779a81162678a19e669fa2802a531f353c45d267bbb0cce591743e3" {
		t.Fatalf("bootstrap packet SHA = %x", sum)
	}
	decoded, err := DecryptSBSync(pkt, 8535518152350292711, dec("5a775c7a14b088ec4f84110593938b5df8bc"))
	if err != nil || !decoded.MACOK || !decoded.HeaderOK || !decoded.Bootstrap || len(decoded.Plaintext) != 592 || len(decoded.TLVs) != 14 {
		t.Fatalf("bootstrap decode failed: %+v %v", decoded, err)
	}
	psum := sha256.Sum256(decoded.Plaintext)
	if hex.EncodeToString(psum[:]) != "31082aed46e629e67605bb90cb30d091a7f4b3c5b52789f08ee50ac03860699f" {
		t.Fatalf("bootstrap plaintext SHA = %x", psum)
	}
	for _, tv := range decoded.TLVs {
		if !tv.TagOK || !tv.PlenOK || !tv.VlenDefaultOK {
			t.Fatalf("TLV %d flags tag=%v plen=%v vlen=%v", tv.Index, tv.TagOK, tv.PlenOK, tv.VlenDefaultOK)
		}
	}
	bad := append([]byte(nil), pkt...)
	bad[len(bad)-1] ^= 1
	if d, err := DecryptSBSync(bad, 8535518152350292711, dec("5a775c7a14b088ec4f84110593938b5df8bc")); err != nil || d.MACOK {
		t.Fatalf("tampered bootstrap MAC accepted: %+v %v", d, err)
	}
}
