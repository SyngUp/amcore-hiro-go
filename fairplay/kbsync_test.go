package fairplay

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func TestKBSyncVectorParity(t *testing.T) {
	cases := []struct {
		dsid, tx          uint64
		hw, ctx, p48, t16 string
		r1, r52, n31      uint32
		ik, mk, pkt       string
	}{
		{dsid: 4112186219150287748, tx: 1, hw: "bc8aac14e4c7933d3a27aa3500ad9388366b", ctx: "508121d1d0d36b97ce095a9d", p48: "03714238a9916317612ed0f47bbf118a65e390ef524f31fd19fe2d208ed6960902fa7997e244a645d4032cb31fcee8a5", t16: "806320a8aa80d2686d67725897aea4a1", r1: 2131068740, r52: 2355028102, n31: 721772554, ik: "9449bbfe503a377373832ef3146968a7", mk: "9688fb5dce958a69029eea546a540cfa", pkt: "00040004508121d1d0d36b97ce095a9def6ea17387b869faae913103a87aadc14da5fa539cba74d50020baa64b27b93498eafc2c82858e3ba7f2bebd8eeaf2956c64c1ea1af8d19d71a0853567dd9eb4acc224da482ccc781b446b91c4614f964f85e178b72ff6b5afc9f05d9d79258335a44857def93275538bb0be890d24f2b43edbf2822b6ea779e245a8512e42638e270c263ff859b669471c91cbcf53c740650481"},
		{dsid: 3289587124486192800, tx: 1, hw: "1a1bbf92de4d93faca068ffab7f45146a6299188", ctx: "4e6e29e78f9872922b1777ff", p48: "a5df1c9b4c77aa916f8bafbeca610b0334ea5a25e22b6e80bf5dc946aecc10d4fca86b7941115510a448b0e08508219e", t16: "de12cb18ee952ea991e9ee7e50324980", r1: 1457005007, r52: 3199928792, n31: 560351226, ik: "8837538d2579436b1ed1fd337b268658", mk: "8af6132ebbd6fe716fcc3994051be205", pkt: "000400044e6e29e78f9872922b1777ff05a02911042a2840b994ad5e1bb690051a1fc5e5fe3da4b57edbcb6f1af82b0343823ec6235002b6914750b2971bde96bb3eba274e8bd03378064b76bd60aee7f649509dd5ea223f5dfe1dce97f2f21d913947f7e5efb1ec9b437b083da748948f00fb7cf067a0d90800e8dbfd9bcc60bc500bfcc620a07aa33b2754c7d26c43e5c19b1222e47cc40a7822c88c09c546bf124b97"},
		{dsid: 8207858570795945532, tx: 7, hw: "a768e97fc56e128bc380f3c695db6e480b067c52", ctx: "7c68816612727b5a03c04534", p48: "75c30c84a029a4ed464abeb6f065575ac7d6542a2dcc11d05493d95a60222f6d735fdbe1c5cafa9cd2491fffcefd7ffc", t16: "109be4867c2454f3b5c3acc874d07aa2", r1: 1772349861, r52: 3577315725, n31: 1792898238, ik: "9f4ac6217827ca9852745cf7a66fc75f", mk: "9d8b8682e688778223699850d852a302", pkt: "000400047c68816612727b5a03c04534fb57b4d13095347e94523b6442a2b9c0857d954a8baeb8c0df78505709883a2c8b05bcc232ac5ba86ce09de2d9fd10e91a574cff56c6346c204fcd035a0d004fe681286c9676d7f8160d62f109a0c6764cbcea9d7883fbfae4ff6b05da12cde4cc42d0933bdb06e5087ddbb851cefad942b6c1180691f2526041b9610a3cfafc5db9117ef16ce5ed8722dc041d30f2af5af404c5"},
		{dsid: 3448740474006299877, tx: 7, hw: "ec0548fd4875", ctx: "3e12b9d294507e8faa51c6a2", p48: "aa92f7010576736c6ca2a409d850e079f82e1ed7a2ab2f4e7d612e4dadfd0a67e59aaa7125b5ca9ec42d26b727029104", t16: "6dda7fdc89deb017972fab2de86476a1", r1: 324744276, r52: 866960146, n31: 1633420467, ik: "86dcfbe5d9740dad5401483cddf7a8bb", mk: "841dbb4647dbb0b7251c8c9ba3cacce6", pkt: "000400043e12b9d294507e8faa51c6a2b2d2b796f1e19f448fb809e51fcbbaa9376c5227a65f2e71c43e9344166f979081412b2539f085b3eb5b98e5834203f95f042e92ccaf3ecb02bdbc430ac81f6fa5dab3a53c0b70312e4acb77db16162f1c0af4a0ca33a066565d7ed0395292b20b6c4df6bd5af36572ba2efdcdcc7ee2b9ce639f7c02aeb85a0e93567402abc2575477e9d1335ee7ee3404e25d73e8104463dfbd"},
	}
	dec := func(s string) []byte { b, _ := hex.DecodeString(s); return b }
	for i, tc := range cases {
		hw, ctx := dec(tc.hw), dec(tc.ctx)
		ik, mk, err := deriveKBSyncKeys(tc.dsid, hw, ctx)
		if err != nil {
			t.Fatal(err)
		}
		if hex.EncodeToString(ik) != tc.ik || hex.EncodeToString(mk) != tc.mk {
			t.Fatalf("case %d key mismatch", i)
		}
		r1, r52, n31 := tc.r1, tc.r52, tc.n31
		pkt, err := generateKBSync(tc.dsid, hw, &kbsyncOptions{Context: ctx, TxType: uint32(tc.tx), Rand1: &r1, Rand52: &r52, Nonce31: &n31, Payload48: dec(tc.p48), Trailer16: dec(tc.t16)})
		if err != nil {
			t.Fatal(err)
		}
		if hex.EncodeToString(pkt) != tc.pkt {
			t.Fatalf("case %d packet mismatch", i)
		}
		if !verifyKBSync(pkt, tc.dsid, hw) {
			t.Fatalf("case %d verify failed", i)
		}
		d, err := decryptKBSync(pkt, tc.dsid, hw)
		if err != nil {
			t.Fatal(err)
		}
		if d.TxType != uint32(tc.tx) || !bytes.Equal(d.Payload48, dec(tc.p48)) || !bytes.Equal(d.Trailer16, dec(tc.t16)) || d.Padded1Val != 1 || d.Padded52Val != 52 || d.Nonce31 != tc.n31 {
			t.Fatalf("case %d fields mismatch: %+v", i, d)
		}
	}
}
