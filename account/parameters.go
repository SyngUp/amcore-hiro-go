package account

import (
	"encoding/binary"
	"errors"
	"sync"
)

type paramReader struct {
	data   []byte
	cursor int
}

func (r *paramReader) readByte() (byte, error) {
	if r.cursor >= len(r.data) {
		return 0, errors.New("auth: truncated algorithm parameters")
	}
	b := r.data[r.cursor]
	r.cursor++
	return b, nil
}

func (r *paramReader) readWord() (uint32, error) {
	b, err := r.read(4)
	if err != nil {
		return 0, err
	}
	return binary.BigEndian.Uint32(b), nil
}

func (r *paramReader) read(n int) ([]byte, error) {
	if n > len(r.data)-r.cursor {
		return nil, errors.New("auth: truncated algorithm parameters")
	}
	out := r.data[r.cursor : r.cursor+n]
	r.cursor += n
	return out, nil
}

type secondaryCipherParams struct {
	key        [16]byte
	iv         [16]byte
	whitening  [16]byte
	outputMaps [4][8]byte
}

func (p *secondaryCipherParams) apply(index int, val byte) byte {
	return applyLinear(p.outputMaps[index%4][:], val)
}

type seedCipherParams struct {
	key [16]byte
	iv  [16]byte
}

type mixedKeyParams struct {
	sources       [16][3]byte
	offsets       [16]byte
	mappedSources [8]byte
}

type adiStateParams struct {
	seedCipher      seedCipherParams
	secondaryCipher secondaryCipherParams
	mixedKey        mixedKeyParams
}

type adiStoreParams struct {
	seedCipher      seedCipherParams
	secondaryCipher secondaryCipherParams
}

func readSecondaryCipher(r *paramReader) (secondaryCipherParams, error) {
	var out secondaryCipherParams
	k, err := r.read(16)
	if err != nil {
		return out, err
	}
	iv, err := r.read(16)
	if err != nil {
		return out, err
	}
	w, err := r.read(16)
	if err != nil {
		return out, err
	}
	copy(out.key[:], k)
	copy(out.iv[:], iv)
	copy(out.whitening[:], w)
	for i := 0; i < 4; i++ {
		m, err := r.read(8)
		if err != nil {
			return out, err
		}
		copy(out.outputMaps[i][:], m)
	}
	return out, nil
}

var (
	paramsOnce  sync.Once
	cachedState adiStateParams
	cachedStore adiStoreParams
)

func initADIParams() {
	paramsOnce.Do(func() {
		r := &paramReader{data: adiParamStateData[:]}
		// body_key (48) + schema (16 + 4 + 24 = 44) = 92 bytes
		_, _ = r.read(48 + 44)
		sk, _ := r.read(16)
		siv, _ := r.read(16)
		copy(cachedState.seedCipher.key[:], sk)
		copy(cachedState.seedCipher.iv[:], siv)
		stateSec, _ := readSecondaryCipher(r)
		cachedState.secondaryCipher = stateSec
		for i := 0; i < 16; i++ {
			src, _ := r.read(3)
			copy(cachedState.mixedKey.sources[i][:], src)
		}
		offs, _ := r.read(16)
		copy(cachedState.mixedKey.offsets[:], offs)
		mapped, _ := r.read(8)
		copy(cachedState.mixedKey.mappedSources[:], mapped)

		rs := &paramReader{data: adiParamStoreData[:]}
		sec, _ := readSecondaryCipher(rs)
		cachedStore = adiStoreParams{
			seedCipher:      cachedState.seedCipher,
			secondaryCipher: sec,
		}
	})
}

func getStateParams() adiStateParams {
	initADIParams()
	return cachedState
}

func getStoreParams() adiStoreParams {
	initADIParams()
	return cachedStore
}
