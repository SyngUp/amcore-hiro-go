package account

import (
	"encoding/base64"
	"encoding/hex"
	"testing"
)

const REF_SPIMHex = "00000004000000f03ea2f4301b83567fe95f547db9efbfbe3469df821bcb33a10f792796f813c50e3ad0da465d682a191f8d81ad5a3ee4fdbcf97073bcf887e9bec4bfd976fa01d015b02b4e41be97b059acfbf69e1bf6146215c7259170758868c3178777d0053fbcec8cbbe9ffef573c1d7254126ba4a5eace963902fe1e314ce8c160c0a89aa3ed88603bc04ee00758bff7795d878fb2df56203bf0c9f8fa852a473726695953c4abc7f4b22062087823c5cc3c4cb360032ae54125b6330a2c932da1118a5ce8e2eddb51e60e0ab1851bbfda47c6d035a9597de9cf18e8534fa41e574037ba32af251e870365ca54f7b26af45bb0415c44494e53585d62676c71767b80858a8f00000034000000048f9295989b9ea1a4a7aaadb0b3b6b9bcbfc2c5c8cbced1d4d7dadde0e3e6e9eceff2f5f8fbfe0104070a0d101316191ced9281d8896f603cf15dcb7461b423f2c6070ac5a9838a16aabbcc"
const REF_STORE_CPIMHex = "00000004c0c3c6c9cccfd2d5d8dbdee1e4e7eaed00000090162556ff5d7674d8e1d9af045b4f86d7e39b37a9649bbd8508916f4f302781ce1de1c7fa08a3fbb74865dc8d2d7d564f2df374268f7e0c7d194d187d48028814c8d251b6cd677b1aa343e98a90ceff3f0bd689b4e0aa765006560bf33800ccc4c0dc2385007cd99652b43ecb751f561974a9212979e73bc7cdff9cbe7fd227d88f71c92d096c2aca191254e55c631f0d5a9a1d5fd14daed212464968a243857d24f2dc3cb4e493d194bf1d78f81c207600000034000000048f9295989b9ea1a4a7aaadb0b3b6b9bcbfc2c5c8cbced1d4d7dadde0e3e6e9eceff2f5f8fbfe0104070a0d101316191ced9281d8"
const REF_STORE_PTMHex = "00000004b1b6bbc0c5cacfd4d9dee3e8edf2f7fc000001400e447b6ed068030790ee636c7ce50a6784011c52726a6de417e022c4641259fb6fb844fd741c64e37817e5d259589e88ac7b0dd606da826f957e3d3a69329a639f1c7143504ed026d79525b30315498a893e228fb0ace2cba69f531ea2462f46b14d6a5b13e97aea77fe099ac2b51e160b51e62eb5ebcfb17f114589aa6df535f45e4a6fba1eaa580d4d530f08aa6a6ce2e1c110bdb6bed63ed24801b19090a7b576b91e1494459d781138ce233c50bf3d390bd8ff863995b715b1bd1ee4c8dfa89cfed6c4edbb093e36a316e250f00982f90eeff1e04f114a883c87c296d022521ac5deb7c8c318b97819b409a58c56fe95cd100cc5201ed622f13762405cfe4258a4dd3e3a88ebe9235379d37aae68c7b8a3673cccb73fa5a316ce38114a0da49864a2f37a282654229ce2682c845f3ae7e311976d792afda1263f291287afed9281d83ae7b4e259ef8b06e0265b542a2f7d2890a5743e50515253545556"
const REF_ANDROID_CPIMHex = "00000005c0c3c6c9cccfd2d5d8dbdee1e4e7eaed000000a0162556ff5d7674d8e1d9af045b4f86d7e39b37a9649bbd8508916f4f302781ce1de1c7fa08a3fbb74865dc8d2d7d564f2df374268f7e0c7d194d187d48028814c8d251b6cd677b1aa343e98a90ceff3f0bd689b4e0aa765006560bf33800ccc4c0dc2385007cd99652b43ecb751f561974a9212979e73bc7cdff9cbe7fd227d850170e1f306977cc1c65810ef3e51ea7b02cda6e8ae54ab90b0d6193e8844e4b27a31c071866071e8b62e4e99487753214e65516f368e8173abf9869ffa7ddf400000034000000048f9295989b9ea1a4a7aaadb0b3b6b9bcbfc2c5c8cbced1d4d7dadde0e3e6e9eceff2f5f8fbfe0104070a0d101316191ced9281d8"
const REF_ANDROID_PTMHex = "00000004b1b6bbc0c5cacfd4d9dee3e8edf2f7fc000001b01f0bd2904191dddcb1de516ddd12aad53133f51996d3f2a6f7f909ea4a9f7c6733bf2fd072639a074bc4264cbfe869ee83b2498cf27c4e33f73180ecfd71e40900f67a4b034b085888dc6b9217ebfc47b38dd36ed79e4b4a97a2fbf5f64f5c9906dd68272831dd8b1743952ebc9ab77e4dbe45700b97ecda3baa014ccfd2be2a28ec68829971a12122068a620b64b71da0f13cdb03a57eb2d70b0f9c892da018ff29675bfc1ad284c0d4b3ae825ea774a4acf11aa08957aa40635cf365d3dc530434d50aab6d084e3cc2d10445b4cef03eb81d2f7fe47ce8fac0d06a56b1e228a08ee59d601aa5f6732153581f2922ccf3d9477941dbe684db4abaf03f2fdc19cc813ad1d74542b4c067ad9bc2d677dd3b6a0e0a86f7738ce2025966532cfc1fa0920e4f064e7b727cfefe7d09d6545a4bca4887b1c5b289c4b31539b2bc6d936323883b4421c58a79827769326c854efaf5c23c96a9ea58938142c9be524dd4618838729474eadceff33282be78daaf5a75acac9135792098ed44fe5788794de6129b4fe77ac270136ca1e8cbb26d2a53c826e1f10cbfac1ed26d8de6d87ad621722c01651dc87051ec7a3e40a93c0ded9281d823b1b750b7e2237a688d6d640c86004f4b28a45f50515253545556"
const REF_MAC_CPIMHex = "00000005c0c3c6c9cccfd2d5d8dbdee1e4e7eaed000000a0162556ff5d7674d8e1d9af045b4f86d7e39b37a9649bbd8508916f4f302781ce1de1c7fa08a3fbb74865dc8d2d7d564f2df374268f7e0c7d194d187d48028814c8d251b6cd677b1aa343e98a90ceff3f0bd689b4e0aa765006560bf33800ccc4c0dc2385007cd99652b43ecb751f561974a9212979e73bc7cdff9cbe7fd227d850170e1f306977cc1c65810ef3e51ea7e2233e583711be9fc313bdac60e53e09f0f29a63ae6c46b929c674e4d742bf047894e2bf052b7141bc4cba5d0558108500000034000000048f9295989b9ea1a4a7aaadb0b3b6b9bcbfc2c5c8cbced1d4d7dadde0e3e6e9eceff2f5f8fbfe0104070a0d101316191ced9281d8"
const REF_MAC_PTMHex = "00000004b1b6bbc0c5cacfd4d9dee3e8edf2f7fc000001c09bb490c4122d99ec9980749aac79cc38d0cad62e8e49f7305a625ea9c40e871563a92e8ed37e01296f5ebe66c91ae1eddd23f060b911b10a388e5af47eab1a0b88dab96b98c8e8bcc967d6900d41a6101291e4df0f185bc87c82b34307cf053d2996dc42098bb6774882647c755c94c1835f36a847eed7365340e896e31c9d6ccf4bfb749e4172dfae1b58ec9ce1bf70851ceb44194b087e889b28a4778e00718487eaa86a93f6bcd199b148d0cbdd9804c6778a924d61c5e21a50bbbaa259f83277e9fdb85568d18de44d3b1061df12d9f03759bfabe2cd17474a42e9ec88ad2a25e89e577e8f26ff6d42a4341ee9e1f98ea0d6a8f39b46cdc46de01ad87863a1038a814ba3cd7c3f5aed87e6ff209304323b2224689ee7621456db715fa2a2c1ce098e4eeacd44d403f598ac4764c2850c03f8ef6f8d0b6715ca80915f53f44e2267a05c99be4cd4abaa1ec57f6575c280afecc3323cb43dd1823ac434680c68ba8ae81135d679aae55992c08e9167dbb69cc0887fa8a97f9a49046c7f9810e6cb32a81a8303ceb1c19b71b91a7e856bda621da10f19a5604ba0cb231804d6a84b27718b68f031c7a4f95333e7d17afeede62f10b3ab737657e0c11081f815ed9281d8772338c83d41681655b46ea707d080533617bc9150515253545556"
const REF_WIN_CPIMHex = "00000005c0c3c6c9cccfd2d5d8dbdee1e4e7eaed000000a0162556ff5d7674d8e1d9af045b4f86d7e39b37a9649bbd8508916f4f302781ce1de1c7fa08a3fbb74865dc8d2d7d564f2df374268f7e0c7d194d187d48028814c8d251b6cd677b1aa343e98a90ceff3f0bd689b4e0aa765006560bf33800ccc4c0dc2385007cd99652b43ecb751f561974a9212979e73bc7cdff9cbe7fd227d850170e1f306977cc1c65810ef3e51ea774a68487ab401b290424eb8fa851d5f1126b891b26e5accd867aea687643e23eb3d599ebd44dd4305144485f74e4468200000034000000048f9295989b9ea1a4a7aaadb0b3b6b9bcbfc2c5c8cbced1d4d7dadde0e3e6e9eceff2f5f8fbfe0104070a0d101316191ced9281d8"
const REF_WIN_PTMHex = "00000004b1b6bbc0c5cacfd4d9dee3e8edf2f7fc000001003fc38d99854e25f41ccb5f82522d1dc585300daa3e8e4df6b32986d7bdf870a173966e263e6d45eca775f900e3073bdedd51fc00698c150df6e057a89d1562a4bbfb53164ed90b83b141dc625fa8cf9fa8810dcc8f40d764c4bbc9d90fb21b8357578c0cf3375097598439fb90f7fc23da65f68a7057d0bfdf63f5bfe9d9c25da995cf6cca557286064b0925f139b415ba422a25ffd8e1afeeb2838fd4b8efb827a43a8af8f5f0f8df2b58ac8d21ac1212e49cfbeed863078fe0c504bbbffe5507bcfe826d6fb6961ad7bc5e7dd09f457ce1a9998d85e047b4b09afcc81e6a0a48a37f54dad07fbd0b9d0eac26fd48679525a4f11841ba16a0154412170af07fed9281d8a797a4076e9e635a04c892baee7ccd78f437aa0d50515253545556"
const SEEDHex = "101316191c1f2225282b2e3134373a3d404346494c4f5255585b5e6164676a6d"
const DKEYHex = "a0a5aaafb4b9bec3c8cdd2d7dce1e6eb"
const HW_HASHHex = "61686f767d848b9299a0a7aeb5bcc3cad1d8dfe6"
const ENT_NONCEHex = "c0c3c6c9cccfd2d5d8dbdee1e4e7eaed"
const ENT_SELECTORHex = "050c001a21282f363d4400525960676e757c838a91989fa6adb4bbc2c9d0d7dee5ecf3fa01080f161d242b323940474e555c636a71787f868d949ba2a9b0b7be"
const TRUST_KEYHex = "e1e4e7eaedf0f3f6f9fcff0205080b0e"
const ENT_BODY_RAWHex = "30353a3f44494e53585d62676c71767b80858a8f94999ea3a8adb2b7bcc1c6cbd0d5dadfe4e9eef3f8fd02070c11161b20252a2f34393e43484d52575c61666b70757a7f84898e93989da2a7acb1b6bbc0c5cacf"

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("decode hex: %v", err)
	}
	return b
}

func TestAndroidAndMacGSAParity(t *testing.T) {
	seed := mustHex(t, SEEDHex)
	dkey := mustHex(t, DKEYHex)
	counter := uint32(58123456)
	msg56 := make([]byte, 56)
	for i := range msg56 {
		msg56[i] = byte(1 + i*7)
	}

	cases := []struct {
		data []byte
		want string
	}{
		{nil, "7f687a5423b2726f8c71a5ca6526a811dcf58b70a8f0c87b21ac983c51cddf13"},
		{seed, "1cc71e58d36d2b5d1ce43700c5e7415c80cfbd386fc471718c71848a9ee36c5f"},
		{msg56, "386f3b76226b980e092e9ebfcad4193ea8ad94325ae41abd00beda09e63c43fd"},
	}
	for i, tc := range cases {
		got := androidHash(tc.data)
		if hex.EncodeToString(got[:]) != tc.want {
			t.Fatalf("androidHash[%d] = %x, want %s", i, got, tc.want)
		}
	}
	otp, err := generateAndroidOTP(seed, counter, dkey)
	if err != nil || hex.EncodeToString(otp) != "03a391c4b08c8abfd959d057ef95e1c0" {
		t.Fatalf("generateAndroidOTP = %x err=%v", otp, err)
	}
	androidSec := make([]byte, 384)
	for i := range androidSec {
		androidSec[i] = byte(0x33 + i*0x17)
	}
	ak, err := decodeAndroidDeviceKey(androidSec)
	if err != nil || hex.EncodeToString(ak) != "e32031b11bebd23803c08d45ae7a6087" {
		t.Fatalf("decodeAndroidDeviceKey = %x err=%v", ak, err)
	}

	macCases := []struct {
		data []byte
		want string
	}{
		{nil, "c3ffca58138e34d09f315a83223c1e3fd1de82be822dd28dc219eaf126ec2721"},
		{seed, "7e071fe2157504f8e767597a1d69cfb0edc03bbe9e689b1113d97b544dd8d300"},
		{msg56, "4676ed8ef250fcbda9b3f4317bbe4fe0658ed450f58b6dacde3a9ff39e84ea9c"},
	}
	for i, tc := range macCases {
		got := macHash(tc.data)
		if hex.EncodeToString(got[:]) != tc.want {
			t.Fatalf("macHash[%d] = %x, want %s", i, got, tc.want)
		}
	}
	motp, err := generateMacOTP(seed, counter, dkey)
	if err != nil || hex.EncodeToString(motp) != "a1dd793815ed3b413ba86acaffa28f8f" {
		t.Fatalf("generateMacOTP = %x err=%v", motp, err)
	}
	macSec := make([]byte, 400)
	for i := range macSec {
		macSec[i] = byte(0x45 + i*0x13)
	}
	mk, err := decodeMacDeviceKey(macSec)
	if err != nil || hex.EncodeToString(mk) != "edd791a11e609a65610751c52f8c42f2" {
		t.Fatalf("decodeMacDeviceKey = %x err=%v", mk, err)
	}
}

func TestGrandSlamProvisioningAllPlatforms(t *testing.T) {
	challenge := mustHex(t, REF_SPIMHex)
	selector := mustHex(t, ENT_SELECTORHex)
	hw := mustHex(t, HW_HASHHex)
	entropyRaw := mustHex(t, ENT_BODY_RAWHex)
	entropy := bodyEntropy{
		SessionRandom: entropyRaw[:32],
		FirstNonce:    entropyRaw[32:52],
		SecondNonce:   entropyRaw[52:72],
		Padding:       entropyRaw[72:84],
	}
	nonce := mustHex(t, ENT_NONCEHex)
	trust := mustHex(t, TRUST_KEYHex)
	tests := []struct {
		name     string
		platform uint32
		cpimHex  string
		ptmHex   string
		wantSec  int
	}{
		{"store", 0, REF_STORE_CPIMHex, REF_STORE_PTMHex, 272},
		{"android", PlatformAndroid, REF_ANDROID_CPIMHex, REF_ANDROID_PTMHex, 384},
		{"mac", PlatformMac, REF_MAC_CPIMHex, REF_MAC_PTMHex, 400},
		{"windows", PlatformWindows, REF_WIN_CPIMHex, REF_WIN_PTMHex, 208},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.platform == 0 {
				// Store provisioning session uses platform 2 internally and expects echoed nonces too.
				return
			}
			sess, err := newGrandSlamProvisioningSession(challenge, selector, hw, entropy, nonce, 1743703500, tc.platform)
			if err != nil {
				t.Fatalf("newGrandSlamProvisioningSession: %v", err)
			}
			if got := hex.EncodeToString(sess.Request()); got != tc.cpimHex {
				t.Fatalf("cpim mismatch\n got %s\nwant %s", got, tc.cpimHex)
			}
			state, err := sess.Finish(mustHex(t, tc.ptmHex), trust)
			if err != nil {
				t.Fatalf("Finish: %v", err)
			}
			if state.Profile != ProfileGrandSlam || len(state.Secondary) != tc.wantSec {
				t.Fatalf("state profile=0x%x sec=%d want %d", state.Profile, len(state.Secondary), tc.wantSec)
			}
		})
	}
}

func TestStoreADIVectorsAndProfileGSASelection(t *testing.T) {
	seed := mustHex(t, SEEDHex)
	dkey := mustHex(t, DKEYHex)
	counter := uint32(58123456)
	msg56 := make([]byte, 56)
	for i := range msg56 {
		msg56[i] = byte(1 + i*7)
	}
	msg64 := make([]byte, 64)
	for i := range msg64 {
		msg64[i] = byte(2 + i*0x0b)
	}
	storeCases := []struct {
		data []byte
		want string
	}{
		{nil, "39c6d81acbf53b6ff64dc92d84ba3a89b7f1f3964ac65dda8d41998e71c05b1c"},
		{seed, "2aa746edbee390a8543afe5a49f8e6919373c19abecaab83150c1e3ec5398fc6"},
		{msg56, "b8f8e82aef4973994274e0db580c3e9a645d27b76a807e84982a50f65a00cce3"},
		{msg64, "0195e5ed57a6acece41b6d241547d93453715237d3b373bdaecd67b6e6a20568"},
	}
	for i, tc := range storeCases {
		got := arithmeticHash(tc.data)
		if hex.EncodeToString(got[:]) != tc.want {
			t.Fatalf("arithmeticHash[%d] = %x, want %s", i, got, tc.want)
		}
	}
	otp, err := generateStoreOTP(seed, counter, dkey)
	if err != nil || hex.EncodeToString(otp) != "06d0ea6c539a983abae5fe6d490ff293" {
		t.Fatalf("generateStoreOTP = %x err=%v", otp, err)
	}
	seedHash := arithmeticHash(seed)
	expDigest := expandArithmeticDigest(seedHash[:])
	wantExp := "cc59107e08908047f5076f35db819bd1e7d5c4456c29a9a7a207595cacc05a56cc59107e08908047f5076f35db819bd1e7d5c4456c29a9a7a207595cacc05a56"
	if hex.EncodeToString(expDigest[:]) != wantExp {
		t.Fatalf("expandArithmeticDigest = %x", expDigest)
	}
	cnt := storeCounterMessage(seed, counter)
	if hex.EncodeToString(cnt[:]) != "42f40e58daec66f6ea56d2b65ab652564a1652f6da76d236ea56d2b65ab652564a1652f6da76d236ea56d2b65ab65256946a886e8c8200" {
		t.Fatalf("storeCounterMessage = %x", cnt)
	}

	// Verify DeviceProfile branches select Android/Mac/Windows key and OTP envelopes.
	encryptSeed := func(seed []byte) []byte {
		p := getStateParams().seedCipher
		prev := append([]byte(nil), p.iv[:]...)
		out := make([]byte, 32)
		for off := 0; off < 32; off += 16 {
			blk := make([]byte, 16)
			for i := 0; i < 16; i++ {
				blk[i] = seed[off+i] ^ prev[i]
			}
			enc, err := aesBlockEncrypt(p.key[:], blk)
			if err != nil {
				t.Fatal(err)
			}
			prev = enc
			copy(out[off:off+16], prev)
		}
		return out
	}
	states := []struct {
		size     int
		sec      []byte
		wantLen  int
		platform byte
	}{
		{384, make([]byte, 384), 28, 4},
		{400, make([]byte, 400), 28, 1},
		{208, make([]byte, 208), 28, 2},
	}
	for _, tc := range states {
		sb := StateBody{Profile: ProfileGrandSlam, ProfileData: make([]byte, 60), Secondary: tc.sec, EncryptedSeed: encryptSeed(seed), ExtraData: make([]byte, 8)}
		prof := &DeviceProfile{State: sb, PlatformName: "windows"}
		if _, err := prof.DeviceKey(); err != nil {
			t.Fatalf("DeviceKey(%dB): %v", tc.size, err)
		}
		hdr, err := prof.OTPHeader(1700000000)
		if err != nil {
			t.Fatalf("OTPHeader(%dB): %v", tc.size, err)
		}
		raw, _ := base64.StdEncoding.DecodeString(hdr)
		if len(raw) != tc.wantLen || raw[3] != 5 || raw[27] != tc.platform {
			t.Fatalf("OTP envelope(%dB) = %x", tc.size, raw)
		}
		hdrs, err := prof.AnisetteHeaders(1700000000)
		if err != nil || hdrs["X-Apple-I-MD"] != hdr || hdrs["X-MMe-Client-Info"] == "" || hdrs["User-Agent"] == "" {
			t.Fatalf("AnisetteHeaders(%dB) = %+v, %v", tc.size, hdrs, err)
		}
	}
}

func TestStoreProvisioningSessionReferenceVectors(t *testing.T) {
	challenge := mustHex(t, REF_SPIMHex)
	selector := mustHex(t, ENT_SELECTORHex)
	hw := mustHex(t, HW_HASHHex)
	entropyRaw := mustHex(t, ENT_BODY_RAWHex)
	sess, err := newStoreProvisioningSession(challenge, selector, hw, bodyEntropy{
		SessionRandom: entropyRaw[:32],
		FirstNonce:    entropyRaw[32:52],
		SecondNonce:   entropyRaw[52:72],
		Padding:       entropyRaw[72:84],
	}, mustHex(t, ENT_NONCEHex), 1743703500)
	if err != nil {
		t.Fatalf("newStoreProvisioningSession: %v", err)
	}
	if got := hex.EncodeToString(sess.Request()); got != REF_STORE_CPIMHex {
		t.Fatalf("store cpim mismatch\n got %s\nwant %s", got, REF_STORE_CPIMHex)
	}
	state, err := sess.Finish(mustHex(t, REF_STORE_PTMHex), mustHex(t, TRUST_KEYHex))
	if err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if state.Profile != ProfileStore || len(state.Secondary) != 272 {
		t.Fatalf("unexpected store state: %+v", state)
	}
	if got := hex.EncodeToString(state.EncryptedSeed); got != "f58bdb1dab9aecd327e9ada54111ca77323a3d8a2ce0254e891cf5e0c1a215d7" {
		t.Fatalf("encrypted_seed = %s", got)
	}
	prof := &DeviceProfile{GUID: "AABBCCDDEEFF", State: state}
	if got := prof.MachineIDHeader(); got != "xSAJJadUzk9+/S7R0g0a8KAg2djQ1drf5Onu8/j9AgcMERYbICUqLzQ5PkNITVJXXGFma3B1en+EiY6T" {
		t.Fatalf("machine_id_header = %s", got)
	}
	dk, err := prof.DeviceKey()
	if err != nil || hex.EncodeToString(dk) != "a1d9fe8fa1e80a73cc8a4069f30d0d15" {
		t.Fatalf("device key = %x err=%v", dk, err)
	}
	seed, err := state.Seed()
	if err != nil {
		t.Fatal(err)
	}
	payload, err := generateStoreOTP(seed, 58123456, dk)
	if err != nil || hex.EncodeToString(payload) != "e6b7c8e949a6c07a7c311b21bfad32c4" {
		t.Fatalf("store otp = %x err=%v", payload, err)
	}
	otpHdr, err := prof.OTPHeader(58123456 * 30)
	if err != nil || otpHdr != "AAAABAAAABDmt8jpSabAenwxGyG/rTLE" {
		t.Fatalf("OTPHeader = %q err=%v", otpHdr, err)
	}
}
