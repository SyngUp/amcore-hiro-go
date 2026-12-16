package account

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func fkHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFileKeyDerivationVectors(t *testing.T) {
	hw := make([]byte, 20)
	for i := range hw {
		hw[i] = byte(i*3 + 7)
	}
	prefix := make([]byte, 24)
	for i := range prefix {
		prefix[i] = byte(i*11 + 2)
	}
	binding := uint32(0x12345678)
	prepared := fkHex(t, "0eb6860ac681cdc580fffeffe4ebe6f3f8e5f1d2d5cfddfce2f49bdb6a454443a6a0fa8784dee8ebe8c9c6cc2030620a30303635")
	gotPrep, err := prepareFileKeyInput(hw, prefix, &binding)
	if err != nil || !bytes.Equal(gotPrep, prepared) {
		t.Fatalf("prepared mismatch: %x %v", gotPrep, err)
	}
	diffused := fkHex(t, "2a37224ee699ea3b04cd7cf1fe26fba0afa6a917ff191cb79910cf75aa266f15f9a927cfa1e4ddec425bdd396dbbc339555ccf35692b6b378be8510171416c58621890f72085fc3127c5b0fba195162b3c1228ea6681d6954d3d7f0a09e784494e7f24eade52d41b951fa08a0025e53f214f0caec3b4d94ad9762ef809e69994f8af9210673af8dc141251b35f1c90d36a4cd644364dec75678659c0395b786647af5545acb73f8a568c8eccd61a12d515fd49bf8b0ea57d1769e7b7a010d8cfb7ce3d92ef11a412637d9f5b81142903da8b9ef1d972d27e9ee68d1dab647cc35a18f00e7432a0f70411c616bcd12a6a7c2e51483b98bb6e70ae952fe71945d73f7801a052aedfb07bc20404b3238a44bbd65086f840c67fd9dec49a110ac8eebfca235fd6f308a1fb2476bdf009d2d6ac28d1b634e6c9c2176fb058cec5b6")
	gotDiff, err := diffuseFileKeyInput(gotPrep)
	if err != nil || !bytes.Equal(gotDiff, diffused) {
		t.Fatalf("diffused mismatch: %v", err)
	}
	wantState := fkHex(t, "2a37224ee699ea3b04cd7cf1fe26fba0afa6a917ff191cb79910cf75aa263715f9a927cfa1e4ddec425bdd39d2bbc339555ccf35692b6b378be8510171416c584a1890f72085fc3127c5b0fba195162b3c1228ea6681d6954d3d7f0a09e75c499b7f24eadb48d41b951fa08a0025e53f214f0caec3b4d94ad9762ef809e69994f8af9210673af8dc141251b35f1c90d36a4cd644364dec00678659c0395b786647af5545acb73f8a568c8eccd61a126c15fd49bf8b0ea57d1769e7b7ce10d8cfb7ce3dc4ef11a412637d9f5b81142903da8b9ef1d972d2009ee68d1dab647cc35a18f09e7432a0f70411c616bcb02a6a7c2e51483b98bb6e7071952fe71945d73f7801a052aedfb07bc20404b3238a44bbd65086f840c67fd9dec49a110ac8eebfca235fd6f308a1fb2476bdf009d2d6ac28d1b634e6c9c2176fb058cec5b6")
	wantTables := fkHex(t, "1ac632ae43632c25fc3901c5bf8ac8f7ac2e1ece00a81704f5dde0776026e41abd9c404b002a5ffdd21ac1cad6e2ab1c19ea04b5066037d9cdb14fd97f17000b4432649f38632034392035045e32312036382033302066332031382037372035302030629d61390a4e3036346164302034302063340565612066f0203732201c")
	wantReducedIn := fkHex(t, "0f2778f2d50f1de55a25fd23cb2493f3")
	stOut, tab, reduced, err := mutateFileKeyState(gotDiff, fileKeyInitialTables)
	if err != nil || !bytes.Equal(stOut, wantState) || !bytes.Equal(tab, wantTables) || !bytes.Equal(reduced, wantReducedIn) {
		t.Fatalf("mutation mismatch: %v", err)
	}
	r2 := append([]byte(nil), reduced...)
	_ = foldFileKeyBytes(r2, tab[:64])
	_ = foldFileKeyBytes(r2, tab[64:])
	_ = foldFileKeyBytes(r2, stOut)
	_ = mixFileKeyInput(r2, 256)
	if !bytes.Equal(r2, fkHex(t, "f85400661095d26fa0391625adfb0c6b")) {
		t.Fatalf("reduced mismatch: %x", r2)
	}
	digest, err := deriveFileKeyDigest(hw, prefix, &binding)
	if err != nil || !bytes.Equal(digest, fkHex(t, "5556913f4216d0b838ee3788b0aba569")) {
		t.Fatalf("digest mismatch: %x %v", digest, err)
	}
	unbound, err := deriveFileKeyDigest(hw, prefix, nil)
	if err != nil || bytes.Equal(unbound, digest) {
		t.Fatalf("unbound digest unexpectedly matched: %v", err)
	}
}
