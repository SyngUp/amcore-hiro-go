package account

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
)

func TestStaticTablesPreserved(t *testing.T) {
	want := map[string]string{
		"adiArithHashInitial":     "98f4e98cd198783c586860d9c26a7bd9bc5aa5a9714eb25badb45469f2896930",
		"adiArithHashRoundConsts": "680709f9b7c70cbbe457b5b9bc6f06784e3b29d63c20998d9bf3f474ed5cef7c",
		"sapInitialKeyStream":     "41fd2368f9d4082e490adb534daa388ef1ca6429f86e4cbd74b5ab238a6c2977",
		"sapKeyStreamCoeffs":      "5a5e973914dd9a447cd779013245b6e5f878824977cca87edf5a06d116d32e57",
		"sapMacOffsets":           "802efc5b884ade998793bbab224edf4fd7420ebd359977d0744e6645b26c6e27",
		"sapMacRawSources":        "5512da5225c8b620ac0cbe1055f67cf1a49d0b044715f1ee994f04926b08c00b",
		"sapPairSources":          "8e4de402c6cf92aedcd37875a9bb3938e5dd951ecc78c5756110acba1597b03c",
		"sapPairOutputs":          "c87c8e6ff0930d520b209b1e3ad7831ae7d346e60d73cff647aa3322bcb7d935",
		"adiEncodedKeyOffsets":    "3e168bc525293ba998521a4b53bb7800d9995654458370778c58e7e7f6747392",
		"adiDecodedKeyOffsets":    "126cfc9ec4acbc53fa138f74bcb4b3bf44fe7e27902a4789ce13a265b764aedc",
		"adiParamStateData":       "2c6db3ec01459d2fd17a280021ab22beda6c113d56e5bdaa72fa496d51c2b630",
		"adiParamStoreData":       "de057eaabd16405b6d957872d049a6bb25ca4101f9b3803be6e46e2fe8f04bf2",
		"adiParamRequestData":     "f54270cafbd2ec5aaaf79c1c0bd4557b504826df8781d873970f74af46738963",
		"adiParamEndData":         "f1972d4fa895c97667b7c069010115c6b38c67f54b72aa854f3928e9c663eb5e",
		"adiProvSeedWorkingBase":  "04ca60d02b3410e0613855461d3df427ceb07a043b77fd78fbe8c2957e7128ba",
		"adiProvMixerWorkingBase": "df7f5978c1dbc5aba28ff98fb6821bb03ee2e7965f5cddb876dafb26c64e039e",
		"sapKeyMaterialMask":      "80ef08fb16ffbdcf759613780ae1e66b9e7aae102b7e926f66fec858076e9550",
		"sapAESSBox":              "69222a9d7ee43f8fdac85939871ac5ec570bd4b9b1c3e62b2935ca945cf4729b",
		"sapAESInvSBox":           "3f2e31842fbaf9d73843ed6026773f5c052553b5c3d886642782cc812ce933bb",
		"sapDecoderConstants":     "f8d6964da9a13825ee35ab54727fb0a4034e1f90c5740c8e3bd2a3bc8f0ecaca",
		"sapPayloadPadding":       "751ffe9bb893b46f16d06a523eca572b7513a71c49232b2d4ff1e4540408f102",
		"sapProfilePattern":       "2309858e7a643912fe512875670fda794960ac8aee18b164ad833a234fb867b3",
		"sapMacPairs":             "f18bf7b7030fccb883b9dd6cc474e22645dee7a247c68ec3e45e304ad92daa3b",
		"sapMacRows":              "06b87d779b3290fee5dd8f83a392598be567fb19d5810d4babbedafaf0e57e6c",
		"sapMacRcon":              "b6423f8e582b2d73f042e109c991b4bc66d358c56b7bb7462d881c7324045783",
		"sapMacDivisors":          "b1e67194d91dc1384e9a37864ce9875251611cc53de37a80c9c92f0dbc287951",
		"sapMacWidths":            "845b939111a357fa0c28e59bec172ed214c15c7f5789c9d44f84060fa0c30794",
		"sapPairPermutation":      "61452e913a0ea42e30d7957efb18962522f2a5377301201c8d7cc3d144bb74ea",
		"storeKeyOutputMaps":      "657780b3ea7a2ac36c749cab33f48c1a664d66597b5125b07229c046face5a39",
		"storeMatrixCodecs":       "5913fe997988db588b6816a2b7fe5263d8c492e5016b41779e9820f8762bddba",
	}
	for name, expr := range map[string]any{
		"adiArithHashInitial":     adiArithHashInitial,
		"adiArithHashRoundConsts": adiArithHashRoundConsts,
		"sapInitialKeyStream":     sapInitialKeyStream,
		"sapKeyStreamCoeffs":      sapKeyStreamCoeffs,
		"sapMacOffsets":           sapMacOffsets,
		"sapMacRawSources":        sapMacRawSources,
		"sapPairSources":          sapPairSources,
		"sapPairOutputs":          sapPairOutputs,
		"adiEncodedKeyOffsets":    adiEncodedKeyOffsets,
		"adiDecodedKeyOffsets":    adiDecodedKeyOffsets,
		"adiParamStateData":       adiParamStateData,
		"adiParamStoreData":       adiParamStoreData,
		"adiParamRequestData":     adiParamRequestData,
		"adiParamEndData":         adiParamEndData,
		"adiProvSeedWorkingBase":  adiProvSeedWorkingBase,
		"adiProvMixerWorkingBase": adiProvMixerWorkingBase,
		"sapKeyMaterialMask":      sapKeyMaterialMask,
		"sapAESSBox":              sapAESSBox,
		"sapAESInvSBox":           sapAESInvSBox,
		"sapDecoderConstants":     sapDecoderConstants,
		"sapPayloadPadding":       sapPayloadPadding,
		"sapProfilePattern":       sapProfilePattern,
		"sapMacPairs":             sapMacPairs,
		"sapMacRows":              sapMacRows,
		"sapMacRcon":              sapMacRcon,
		"sapMacDivisors":          sapMacDivisors,
		"sapMacWidths":            sapMacWidths,
		"sapPairPermutation":      sapPairPermutation,
		"storeKeyOutputMaps":      storeKeyOutputMaps,
		"storeMatrixCodecs":       storeMatrixCodecs,
	} {
		h := sha256.Sum256([]byte(fmt.Sprintf("%v", expr)))
		if got := hex.EncodeToString(h[:]); got != want[name] {
			t.Errorf("%s hash = %s, want %s", name, got, want[name])
		}
	}
}
