package fairplay

import (
	"encoding/hex"
	"testing"
)

func TestF1Digest20VectorParity(t *testing.T) {
	vectors := []struct{ aid, digest string }{
		{"3a37dfe702393e0f", "8a0db2a59374e4c016e92a9cafeed374c6f7e111"},
		{"a6c8bbc2a299e490", "d2cb55c152a5c03099689cd4f0dfa714008354b6"},
		{"bbed2cf3dfc8df07", "75c065505b0506e771d5cf05d94b7b6647c717fa"},
		{"413df4f73ef8c9fc", "3c63831112bbb9b4885015deea1840e701464516"},
		{"d698014efb68fefd", "cc31826a60f33a73753ef2cf88a4cde6a2afc567"},
		{"19ae3e8e5df28fb3", "54d9d6c17cd11b79693fa51c4bbdc11095536286"},
		{"6d4e020e267318b4", "3247a400d9a078bc1dc205870c3e6194dc120db7"},
		{"0af47f492d549dc4", "98238adbdf7ebdb742e698c7149839eb8f41fbb0"},
		{"6c03c21bb00fa9ea", "5419129394c0ba856b0ccfb45a6c961c76668c00"},
		{"3fe546dae72c1651", "3272b2637989a7f7f4740209deef5d102e77b3ce"},
		{"1e6f046455c8dd2c", "0abcf6821a2752659183d2f61f13aefe8958a8fd"},
		{"95b58efd9e5afe38", "41d57369d1bac64155e13ebdc3708560e6178c58"},
		{"36702ead50b5b638", "8f4d9875434c1442d48fd6967e5952a58828e21d"},
		{"6984383d531b53a8", "7030dce666179a9fb591e50b08f35b649559eefd"},
		{"29a58820d8d01370", "3c7e86d665bf88caf2af4fafbf81e7aa2f738e2e"},
		{"933bae1ca6ed3b8c", "c4e1deef7f38c0068f43bfb890484e380f5ea4e1"},
		{"9b1d09a939da0a61", "a11179220c8539ff38ba6989fc1aa0ee277b449a"},
		{"353314b90d4bdcc7", "a89dfd25adb170a04300799ef927dadf3aa0c353"},
		{"d7450c847008fd8a", "01ec0059df40216c411c7e4993a4b87f682678f9"},
		{"42518aa107f174cb", "9781a7a6dda63813c1d656fa6e7d1ee8c116f84e"},
	}
	for _, v := range vectors {
		got, err := f1Digest20(v.aid)
		if err != nil {
			t.Fatalf("f1Digest20(%q): %v", v.aid, err)
		}
		if hex.EncodeToString(got) != v.digest {
			t.Fatalf("f1Digest20(%q) = %x, want %s", v.aid, got, v.digest)
		}
	}
}
