package eac3

// Auxiliary / skip-field metadata and EMDF (Extensible Metadata Delivery Format)
// extraction per ETSI TS 102 366 clauses 4.3.4 / E.1.3.3.2 / E.1.3.4 and Annex H.
//
// Dolby Atmos E-AC-3 JOC streams pack EMDF containers (syncword 0x5838,
// carrying ETSI TS 103 420 JOC + OAMD metadata) across per-block skipfld
// payloads (skiple/skipl in E-AC-3 audblk) and/or trailing syncframe auxdata
// (auxdatae/auxdatal). Decoder captures both into a reusable buffer during
// DecodeFrame so downstream 3D Atmos parsers receive clean byte-aligned EMDF
// data with zero per-frame allocations and without re-parsing audio blocks.

// EMDFSyncWord is the 16-bit syncword introducing an ETSI TS 102 366 Annex H
// EMDF container (0x5838).
const EMDFSyncWord uint16 = 0x5838

// AuxData returns the concatenated skip-field and trailing auxiliary data of
// the last decoded substream in the access unit. For a merged 7.1 programme
// or an explicit SetDecodeDependent request this is D0 when present
// (ETSI TS 103 420 clause 8.2). The bytes
// remain valid until the next DecodeFrame call.
func (d *Decoder) AuxData() []byte {
	if d.haveD0 {
		return d.dep.auxData
	}
	return d.auxData
}

// captureSkipField reads nBytes of skipfld bytes from r and appends them to
// d.auxData (reusing capacity to stay allocation-free in steady state).
func (d *Decoder) captureSkipField(r *bitReader, nBytes int) {
	if nBytes <= 0 {
		return
	}
	if r.BitsRemaining() < nBytes*8 {
		r.Skip(nBytes * 8) // triggers errBitOverrun consistently
		return
	}
	base := len(d.auxData)
	need := base + nBytes
	if cap(d.auxData) < need {
		grown := make([]byte, need)
		copy(grown, d.auxData)
		d.auxData = grown
	} else {
		d.auxData = d.auxData[:need]
	}
	for i := range nBytes {
		d.auxData[base+i] = byte(r.Uint32(8))
	}
}

// captureTrailingAux appends any syncframe trailing auxbits (auxdatae == 1)
// located between d.blockEndBit and the final trailer bits to d.auxData.
func (d *Decoder) captureTrailingAux(frame []byte) {
	frameBits := len(frame) * 8
	if frameBits < 32 {
		return
	}
	// Trailer layout working backwards from end of syncframe (ETSI TS 102 366 4.3.4):
	//   [frameBits-16 : frameBits]   crc2 (16 bits)
	//   [frameBits-17]               crcrsv (1 bit)
	//   [frameBits-18]               auxdatae (1 bit)
	//   [frameBits-32 : frameBits-18] auxdatal (14 bits, present iff auxdatae==1)
	if !bitAt(frame, frameBits-18) {
		return
	}
	auxBitLen := int(bitsAt(frame, frameBits-32, 14))
	if auxBitLen <= 0 {
		return
	}
	startBit := frameBits - 32 - auxBitLen
	if startBit < d.blockEndBit || startBit < 0 {
		return
	}

	outBytes := (auxBitLen + 7) / 8
	base := len(d.auxData)
	need := base + outBytes
	if cap(d.auxData) < need {
		grown := make([]byte, need)
		copy(grown, d.auxData)
		d.auxData = grown
	} else {
		d.auxData = d.auxData[:need]
	}

	var br bitReader
	br.Reset(frame)
	br.SeekBit(startBit)
	fullBytes := auxBitLen / 8
	for i := range fullBytes {
		d.auxData[base+i] = byte(br.Uint32(8))
	}
	if rem := auxBitLen & 7; rem != 0 {
		d.auxData[base+fullBytes] = byte(br.Uint32(uint(rem)) << uint(8-rem))
	}
}

// HasEMDF reports whether aux (as returned by Decoder.AuxData) contains an
// EMDF container syncword (0x5838).
func HasEMDF(aux []byte) bool {
	return EMDFOffset(aux) >= 0
}

// EMDFOffset returns the byte offset of the first EMDF container syncword
// (0x5838) in aux, or -1 if none is present.
func EMDFOffset(aux []byte) int {
	for i := 0; i+1 < len(aux); i++ {
		if aux[i] == 0x58 && aux[i+1] == 0x38 {
			return i
		}
	}
	return -1
}

func bitAt(b []byte, bit int) bool {
	return (b[bit>>3]>>uint(7-(bit&7)))&1 != 0
}

func bitsAt(b []byte, startBit, width int) uint32 {
	var v uint32
	for i := range width {
		p := startBit + i
		v = (v << 1) | uint32((b[p>>3]>>uint(7-(p&7)))&1)
	}
	return v
}
