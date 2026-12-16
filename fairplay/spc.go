package fairplay

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"time"
)

// SPCRequest configures SPC v2 generation. Only CertDER and KeyURI are required.
type SPCRequest struct {
	CertDER []byte
	KeyURI  string
	AdamID  uint64
	MovieID uint64
	Now     uint32
	SPCK    []byte
	DataIV  []byte
	Config  string

	// Optional Kotone 0.2.0 TLLV alignment options and container version (0 or 2 -> SPC v2, 3 -> SPC v3).
	tLLVOptions      *spcTLLVOptions
	containerVersion uint32

	// Optional overrides for testing/deterministic builds.
	R2                    []byte
	SK                    []byte
	HU                    []byte
	R1                    []byte
	R1IV                  []byte
	SessionKeyR1          []byte
	SessionKeyR1Integrity []byte
	ExtDeviceAuthBody     []byte
	ExtNonce16            []byte
	ExtTail32             []byte
	Rand                  io.Reader
}

// SPCMaterials holds everything needed to unwrap the server's CKC reply for an SPC.
type SPCMaterials struct {
	SPCK             []byte
	DataIV           []byte
	AntiReplaySeed   []byte
	R2               []byte
	DASk             []byte
	SK               []byte
	HU               []byte
	R1               []byte
	R1Integrity      []byte
	AssetID          string
	MediaPlaybackHex string
}

// SPCArtifact is the finished, self-verified SPC v2 message and its key materials.
type SPCArtifact struct {
	Data      []byte
	TLLV      []byte
	Materials SPCMaterials
}

// BuildSPC generates a complete, self-verified SPC v2 message and extracts the
// session materials required to unwrap the matching CKC.
func BuildSPC(req SPCRequest) (*SPCArtifact, error) {
	if req.KeyURI == "" {
		return nil, errors.New("kotone: key_uri must not be empty")
	}
	if len(req.CertDER) == 0 {
		return nil, errors.New("kotone: cert_der must not be empty")
	}
	r := req.Rand
	if r == nil {
		r = rand.Reader
	}

	r2 := req.R2
	var err error
	if r2 == nil {
		r2, err = fillRandom(r, 21)
		if err != nil {
			return nil, err
		}
	}
	if len(r2) != 21 {
		return nil, fmt.Errorf("kotone: r2 must be 21 bytes, got %d", len(r2))
	}

	skr1 := req.SessionKeyR1
	r1Int := req.SessionKeyR1Integrity
	if skr1 != nil {
		if len(skr1) != 112 {
			return nil, fmt.Errorf("kotone: session_key_r1 must be 112 bytes, got %d", len(skr1))
		}
		if r1Int == nil {
			dask, err := dFunc(r2)
			if err != nil {
				return nil, err
			}
			pt96, err := aesCBCDecrypt(dask, skr1[:16], skr1[16:112])
			if err != nil {
				return nil, err
			}
			r1Int = append([]byte(nil), pt96[80:96]...)
		}
	} else {
		hu := req.HU
		if hu == nil && req.Config != "" {
			hu = deriveHUFromConfig(req.Config)
		}
		skr1, r1Int, err = buildSessionKeyR1(r2, sessionKeyR1Params{
			SK:        req.SK,
			HU:        hu,
			R1:        req.R1,
			IV:        req.R1IV,
			Integrity: r1Int,
			Rand:      r,
		})
		if err != nil {
			return nil, err
		}
	}
	r1Check, err := verifySessionKeyR1(r2, skr1, r1Int)
	if err != nil || !r1Check.Valid {
		return nil, fmt.Errorf("kotone: SessionKeyR1 self-check failed: %v", err)
	}

	spck := req.SPCK
	if spck == nil {
		spck, err = fillRandom(r, lenSPCK)
		if err != nil {
			return nil, err
		}
	}
	if len(spck) != lenSPCK {
		return nil, fmt.Errorf("kotone: spck must be 16 bytes, got %d", len(spck))
	}
	dataIV := req.DataIV
	if dataIV == nil {
		dataIV, err = fillRandom(r, lenDataIV)
		if err != nil {
			return nil, err
		}
	}
	if len(dataIV) != lenDataIV {
		return nil, fmt.Errorf("kotone: data_iv must be 16 bytes, got %d", len(dataIV))
	}
	movieID := req.MovieID
	if movieID == 0 {
		movieID = generateMovieID()
	}
	nowTS := req.Now
	if nowTS == 0 {
		nowTS = uint32(time.Now().Unix())
	}

	ext80 := req.ExtDeviceAuthBody
	if ext80 == nil {
		ext80, err = buildExtDeviceAuthBody(req.CertDER, req.ExtNonce16, req.ExtTail32, r)
		if err != nil {
			return nil, err
		}
	}
	if err := verifyExtDeviceAuthBody(ext80, req.CertDER); err != nil {
		return nil, fmt.Errorf("kotone: ExtDeviceAuthBlock self-check failed: %w", err)
	}

	layout, err := sampleDefaultLayout(len(req.KeyURI), r)
	if err != nil {
		return nil, err
	}
	tllvBytes, err := buildTLLVStream(tllvStreamParams{
		KeyURI:                req.KeyURI,
		AdamID:                req.AdamID,
		MovieID:               movieID,
		Now:                   nowTS,
		Rand:                  r,
		Layout:                layout,
		ExtDeviceAuthBody:     ext80,
		SessionKeyR1Integrity: r1Int,
		SessionKeyR1:          skr1,
		R2:                    r2,
	})
	if err != nil {
		return nil, err
	}

	if req.tLLVOptions != nil {
		tllvBytes, err = transformTLLVStream(tllvBytes, *req.tLLVOptions, r)
		if err != nil {
			return nil, err
		}
	}

	version := req.containerVersion
	if version == 0 {
		version = SPCv2Version
	}
	if version != SPCv2Version && version != spcv3Version {
		return nil, fmt.Errorf("kotone: unsupported SPC container version %d", version)
	}

	var spcBytes []byte
	if version == spcv3Version {
		spcBytes, _, _, err = buildSPCV3Container(tllvBytes, req.CertDER, spck, nil)
		if err != nil {
			return nil, err
		}
		parsedV3, err := parseSPCV3Container(spcBytes, req.CertDER, spck, nil)
		if err != nil {
			return nil, fmt.Errorf("kotone: SPC v3 container self-check failed: %w", err)
		}
		if !parsedV3.Valid || !bytes.Equal(parsedV3.PlaintextTLLV, tllvBytes) {
			return nil, errors.New("kotone: SPC v3 AES-128-CBC/CMAC round-trip mismatch")
		}
	} else {
		spcBytes, err = buildSPCContainer(tllvBytes, req.CertDER, spck, dataIV)
		if err != nil {
			return nil, err
		}
		parsed, err := parseSPCContainer(spcBytes, req.CertDER, spck, nil)
		if err != nil {
			return nil, fmt.Errorf("kotone: container self-check failed: %w", err)
		}
		if !bytes.Equal(parsed.PlaintextTLLV, tllvBytes) {
			return nil, errors.New("kotone: SPC AES-128-CBC round-trip mismatch")
		}
	}

	materials, err := parseSPCMaterials(spcBytes, spck)
	if err != nil {
		return nil, err
	}
	return &SPCArtifact{
		Data:      spcBytes,
		TLLV:      tllvBytes,
		Materials: materials,
	}, nil
}

// parseSPCMaterials extracts session materials needed to unwrap a CKC from an SPC v2 or v3 and its SPCK/masterKey.
func parseSPCMaterials(spcBytes, spck []byte) (SPCMaterials, error) {
	if len(spck) != lenSPCK {
		return SPCMaterials{}, fmt.Errorf("kotone: spck must be 16 bytes, got %d", len(spck))
	}
	var (
		plainTLLV []byte
		dataIV    []byte
	)
	if len(spcBytes) >= 4 && binary.BigEndian.Uint32(spcBytes[0:4]) == spcv3Version {
		parsedV3, err := parseSPCV3Container(spcBytes, nil, spck, nil)
		if err != nil {
			return SPCMaterials{}, err
		}
		if !parsedV3.Valid || len(parsedV3.PlaintextTLLV) == 0 {
			return SPCMaterials{}, errors.New("kotone: SPC v3 failed validation")
		}
		plainTLLV = parsedV3.PlaintextTLLV
		dataIV = parsedV3.DataIV
	} else {
		parsed, err := parseSPCContainer(spcBytes, nil, spck, nil)
		if err != nil {
			return SPCMaterials{}, err
		}
		plainTLLV = parsed.PlaintextTLLV
		dataIV = parsed.DataIV
	}
	blocks, err := parseTLLVStream(plainTLLV)
	if err != nil {
		return SPCMaterials{}, err
	}
	sem := make(map[uint64][]byte, 24)
	for _, b := range blocks {
		if b.IsSemantic {
			sem[b.Tag] = b.Value
		}
	}
	antiReplay := sem[TagAntiReplaySeed]
	skr1 := sem[TagSessionKeyR1]
	r2 := sem[TagR2]
	r1Int := sem[TagSessionKeyR1Integrity]
	if len(antiReplay) != 16 || len(skr1) != 112 || len(r2) != 21 || len(r1Int) != 16 {
		return SPCMaterials{}, errors.New("kotone: SPC missing required session TLLVs")
	}
	dec, err := verifySessionKeyR1(r2, skr1, r1Int)
	if err != nil {
		return SPCMaterials{}, err
	}
	if !dec.Valid {
		return SPCMaterials{}, errors.New("kotone: SessionKeyR1 integrity mismatch")
	}
	return SPCMaterials{
		SPCK:             append([]byte(nil), spck...),
		DataIV:           dataIV,
		AntiReplaySeed:   antiReplay,
		R2:               r2,
		DASk:             dec.DASk,
		SK:               dec.SK,
		HU:               dec.HU,
		R1:               dec.R1,
		R1Integrity:      dec.Integrity,
		AssetID:          string(sem[TagAssetID]),
		MediaPlaybackHex: hex.EncodeToString(sem[TagMediaPlaybackState]),
	}, nil
}
