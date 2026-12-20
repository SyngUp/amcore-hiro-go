package amcore

import (
	"errors"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

// unwrapCKCKeyMaterial turns a parsed CKC response into KeyMaterial. Standard
// v1 EncryptedCK responses yield a FairPlay key directly; ExtendedCK video
// responses decrypt the 448-byte payload and derive the video AES key, exposing
// the extended payload for callers that need to inspect it.
func unwrapCKCKeyMaterial(ckcBytes, r1, antiReplaySeed, sk []byte, keyURI string) (*KeyMaterial, error) {
	msg, err := fairplay.ParseCKC(ckcBytes)
	if err != nil {
		return nil, err
	}
	ck, err := fairplay.UnwrapCKC(msg, r1, antiReplaySeed, sk)
	if err != nil {
		videoKey, payload, extErr := fairplay.UnwrapCKCVideo(msg, r1, antiReplaySeed, sk)
		if extErr != nil {
			if errors.Is(extErr, fairplay.ErrNoExtendedCK) {
				return nil, err
			}
			return nil, extErr
		}
		fpKey, kerr := fairplay.NewKey(videoKey.Key, videoKey.IV)
		if kerr != nil {
			return nil, kerr
		}
		return &KeyMaterial{
			Key:             fpKey,
			KeyURI:          keyURI,
			CKC:             ckcBytes,
			ContentIV:       append([]byte(nil), videoKey.IV...),
			Extended:        true,
			ExtendedPayload: append([]byte(nil), payload...),
		}, nil
	}
	fpKey, err := fairplay.NewKey(ck.Key, ck.IV)
	if err != nil {
		return nil, err
	}
	return &KeyMaterial{
		Key:       fpKey,
		KeyURI:    keyURI,
		CKC:       ckcBytes,
		ContentIV: append([]byte(nil), ck.IV...),
	}, nil
}
