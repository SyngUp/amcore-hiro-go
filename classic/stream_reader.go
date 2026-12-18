package classic

import (
	"container/list"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
)

const (
	defaultInitialProbeBytes int64 = 256 << 10
	defaultRandomBlockSize   int64 = 512 << 10
	defaultMaxCachedBlocks         = 16
	defaultMaxRandomFetch    int64 = 64 << 20
	maxTopLevelBoxScans            = 1024
)

// RangeSource fetches arbitrary byte ranges from a Classic MP4 container
// (for example, an Apple CDN HTTP Range client or local file reader).
type RangeSource interface {
	ReadRange(ctx context.Context, offset, length int64) ([]byte, error)
}

type readerAtSource struct {
	r io.ReaderAt
}

func (s readerAtSource) ReadRange(ctx context.Context, offset, length int64) ([]byte, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if offset < 0 || length < 0 {
		return nil, fmt.Errorf("classic: invalid range [%d, +%d)", offset, length)
	}
	if length == 0 {
		return nil, nil
	}
	buf := make([]byte, length)
	n, err := s.r.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

// ReaderAtSource adapts an io.ReaderAt into a RangeSource.
func ReaderAtSource(r io.ReaderAt) RangeSource {
	if r == nil {
		return nil
	}
	return readerAtSource{r: r}
}

// RandomAccessOptions configures [OpenRandomAccess].
type RandomAccessOptions struct {
	// InitialProbeBytes controls the initial prefix Range fetch used to read
	// ftyp and moov in one round-trip on faststart assets (default 256 KiB).
	InitialProbeBytes int64
	// MaxMoovBytes bounds the maximum moov box size loaded into memory (default 64 MiB).
	MaxMoovBytes int64
	// BlockSize sets the cleartext cache block size used for coalescing reads
	// and sample-aligned upstream fetches (default 512 KiB).
	BlockSize int64
	// MaxCachedBlocks caps the number of decrypted blocks retained in memory
	// (default 16).
	MaxCachedBlocks int
	// MaxFetchBytes bounds a single sample-aligned upstream Range fetch
	// (default max(BlockSize*4, 64 MiB)).
	MaxFetchBytes int64
	// KeepEncryptedBoxes leaves sample entry tags (drms/drmi/p608), sinf, and
	// ftyp brands untouched instead of patching them to cleartext MP4 boxes.
	KeepEncryptedBoxes bool
}

type patchedRegion struct {
	start int64
	end   int64
	data  []byte
}

type classicHeaderLayout struct {
	ftypStart     int64
	ftypBytes     []byte
	moovStart     int64
	moovBytes     []byte
	headFaststart bool
}

func readRangeExact(ctx context.Context, src RangeSource, fileSize, offset, length int64) ([]byte, error) {
	if offset < 0 || length < 0 || offset > fileSize || length > fileSize-offset {
		return nil, fmt.Errorf("classic: range [%d, +%d) out of container bounds (size=%d)", offset, length, fileSize)
	}
	if length == 0 {
		return nil, nil
	}
	out := make([]byte, 0, length)
	cur := offset
	rem := length
	for rem > 0 {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
		}
		chunk, err := src.ReadRange(ctx, cur, rem)
		if len(chunk) > 0 {
			if int64(len(chunk)) > rem {
				chunk = chunk[:rem]
			}
			out = append(out, chunk...)
			cur += int64(len(chunk))
			rem -= int64(len(chunk))
		}
		if err != nil {
			if errors.Is(err, io.EOF) && rem == 0 {
				break
			}
			return nil, err
		}
		if len(chunk) == 0 {
			return nil, io.ErrUnexpectedEOF
		}
	}
	return out, nil
}

func locateClassicHeaders(ctx context.Context, src RangeSource, fileSize, initialProbeBytes, maxMoovBytes int64) (*classicHeaderLayout, error) {
	if src == nil {
		return nil, errors.New("classic: nil RangeSource")
	}
	if fileSize <= 0 {
		return nil, fmt.Errorf("classic: invalid container size %d", fileSize)
	}
	if initialProbeBytes <= 0 {
		initialProbeBytes = defaultInitialProbeBytes
	}
	if maxMoovBytes <= 0 {
		maxMoovBytes = defaultMaxMoovBytes
	}

	probeLen := initialProbeBytes
	if probeLen > fileSize {
		probeLen = fileSize
	}
	prefix, err := readRangeExact(ctx, src, fileSize, 0, probeLen)
	if err != nil {
		return nil, fmt.Errorf("classic: probe header: %w", err)
	}

	readSpan := func(off, n int64) ([]byte, error) {
		if off >= 0 && off+n <= int64(len(prefix)) {
			return append([]byte(nil), prefix[off:off+n]...), nil
		}
		if off >= 0 && off < int64(len(prefix)) && off+n > int64(len(prefix)) {
			have := int64(len(prefix)) - off
			tail, rerr := readRangeExact(ctx, src, fileSize, int64(len(prefix)), n-have)
			if rerr != nil {
				return nil, rerr
			}
			out := make([]byte, 0, n)
			out = append(out, prefix[off:]...)
			out = append(out, tail...)
			return out, nil
		}
		return readRangeExact(ctx, src, fileSize, off, n)
	}

	layout := &classicHeaderLayout{ftypStart: -1, moovStart: -1}
	var pos int64
	var sawMdat bool

	for scans := 0; pos+8 <= fileSize && scans < maxTopLevelBoxScans; scans++ {
		hdrLen := int64(8)
		if pos+16 <= fileSize {
			hdrLen = 16
		}
		hdr, herr := readSpan(pos, hdrLen)
		if herr != nil {
			return nil, fmt.Errorf("classic: read top-level box header at %d: %w", pos, herr)
		}
		sz := uint64(binary.BigEndian.Uint32(hdr[0:4]))
		typ := string(hdr[4:8])
		minHdr := uint64(8)
		if sz == 1 {
			if len(hdr) < 16 {
				return nil, fmt.Errorf("classic: truncated 64-bit box header %q at %d", typ, pos)
			}
			sz = binary.BigEndian.Uint64(hdr[8:16])
			minHdr = 16
		} else if sz == 0 {
			sz = uint64(fileSize - pos)
		}
		if sz < minHdr || sz > uint64(fileSize-pos) {
			return nil, fmt.Errorf("classic: invalid top-level box %q size %d at %d (fileSize=%d)", typ, sz, pos, fileSize)
		}
		boxSize := int64(sz)

		switch typ {
		case "ftyp":
			if layout.ftypBytes == nil && boxSize <= maxMoovBytes {
				b, ferr := readSpan(pos, boxSize)
				if ferr != nil {
					return nil, fmt.Errorf("classic: read ftyp: %w", ferr)
				}
				layout.ftypStart = pos
				layout.ftypBytes = b
			}
		case "mdat":
			sawMdat = true
		case "moov":
			if boxSize > maxMoovBytes {
				return nil, fmt.Errorf("classic: moov size %d exceeds limit %d", boxSize, maxMoovBytes)
			}
			b, merr := readSpan(pos, boxSize)
			if merr != nil {
				return nil, fmt.Errorf("classic: read moov: %w", merr)
			}
			layout.moovStart = pos
			layout.moovBytes = b
			layout.headFaststart = !sawMdat
			return layout, nil
		}
		pos += boxSize
	}

	return nil, errors.New("classic: no moov box in classic media container")
}

type cachedBlock struct {
	index int64
	data  []byte
}

// RandomAccessReader provides on-demand, byte-exact cleartext random access
// over a Classic FairPlay encrypted MP4/M4V/M4P container backed by a
// [RangeSource]. Only the ftyp/moov header is loaded up front; media bytes are
// fetched from upstream via sample-aligned Range requests and decrypted in
// memory as requested.
//
// RandomAccessReader is safe for concurrent use by multiple goroutines.
type RandomAccessReader struct {
	src           RangeSource
	fileSize      int64
	blockSize     int64
	maxBlocks     int
	maxFetchBytes int64
	samples       []streamSample
	patched       []patchedRegion
	trackCodecs   map[string][]string
	headFaststart bool

	mu    sync.Mutex
	cache map[int64]*list.Element
	lru   *list.List
}

// OpenRandomAccess probes the ftyp/moov headers from src, builds the Classic
// per-sample decryption index, patches cleartext header metadata in memory,
// and returns a [RandomAccessReader] ready for arbitrary random reads and
// HTTP Range serving.
func OpenRandomAccess(ctx context.Context, src RangeSource, fileSize int64, keysByTrack map[string]TrackKey, opts RandomAccessOptions) (*RandomAccessReader, error) {
	layout, err := locateClassicHeaders(ctx, src, fileSize, opts.InitialProbeBytes, opts.MaxMoovBytes)
	if err != nil {
		return nil, err
	}

	samples, decryptedTrackStarts, hasAudio, _, err := buildStreamDecryptionPlan(layout.moovBytes, keysByTrack, uint64(fileSize))
	if err != nil {
		return nil, err
	}

	moovPatched := append([]byte(nil), layout.moovBytes...)
	var ftypPatched []byte
	if layout.ftypBytes != nil {
		ftypPatched = append([]byte(nil), layout.ftypBytes...)
	}
	if !opts.KeepEncryptedBoxes {
		patchClassicCodecBoxes(moovPatched, nil, decryptedTrackStarts)
		if hasAudio && ftypPatched != nil {
			patchClassicFtyp(ftypPatched)
		}
	}

	var patched []patchedRegion
	if ftypPatched != nil && layout.ftypStart >= 0 {
		patched = append(patched, patchedRegion{
			start: layout.ftypStart,
			end:   layout.ftypStart + int64(len(ftypPatched)),
			data:  ftypPatched,
		})
	}
	patched = append(patched, patchedRegion{
		start: layout.moovStart,
		end:   layout.moovStart + int64(len(moovPatched)),
		data:  moovPatched,
	})
	sort.Slice(patched, func(i, j int) bool {
		return patched[i].start < patched[j].start
	})

	// Validate that every encrypted sample lies completely within container
	// bounds and does not overlap the ftyp/moov header regions.
	for _, s := range samples {
		if s.offset < 0 || s.size < 0 || s.offset > fileSize || s.size > fileSize-s.offset {
			return nil, fmt.Errorf("classic: sample [%d,+%d) out of container bounds (size=%d)", s.offset, s.size, fileSize)
		}
		sEnd := s.offset + s.size
		for _, reg := range patched {
			if s.size > 0 && s.offset < reg.end && sEnd > reg.start {
				return nil, fmt.Errorf("classic: sample [%d,+%d) overlaps header region [%d,%d)", s.offset, s.size, reg.start, reg.end)
			}
		}
	}

	blockSize := opts.BlockSize
	if blockSize <= 0 {
		blockSize = defaultRandomBlockSize
	}
	maxBlocks := opts.MaxCachedBlocks
	if maxBlocks <= 0 {
		maxBlocks = defaultMaxCachedBlocks
	}
	maxFetch := opts.MaxFetchBytes
	if maxFetch <= 0 {
		maxFetch = defaultMaxRandomFetch
		if blockSize*4 > maxFetch {
			maxFetch = blockSize * 4
		}
	}

	return &RandomAccessReader{
		src:           src,
		fileSize:      fileSize,
		blockSize:     blockSize,
		maxBlocks:     maxBlocks,
		maxFetchBytes: maxFetch,
		samples:       samples,
		patched:       patched,
		trackCodecs:   InspectTrackCodecs(moovPatched),
		headFaststart: layout.headFaststart,
		cache:         make(map[int64]*list.Element, maxBlocks),
		lru:           list.New(),
	}, nil
}

// Size returns the exact cleartext container size in bytes (identical to the
// encrypted Classic container size).
func (r *RandomAccessReader) Size() int64 {
	return r.fileSize
}

// HeadFaststart reports whether the container places moov before mdat.
func (r *RandomAccessReader) HeadFaststart() bool {
	return r.headFaststart
}

// TrackCodecs returns a copy of the decrypted container's track codec tags
// grouped by handler (for example "vide": ["avc1"], "soun": ["mp4a"]).
func (r *RandomAccessReader) TrackCodecs() map[string][]string {
	out := make(map[string][]string, len(r.trackCodecs))
	for k, v := range r.trackCodecs {
		out[k] = append([]string(nil), v...)
	}
	return out
}

// ReadAt satisfies [io.ReaderAt] using a background context.
func (r *RandomAccessReader) ReadAt(p []byte, off int64) (int, error) {
	return r.ReadAtContext(context.Background(), p, off)
}

// ReadAtContext reads len(p) cleartext bytes starting at container offset off,
// honoring ctx cancellation for any upstream Range requests.
func (r *RandomAccessReader) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("classic: negative offset")
	}
	if len(p) == 0 {
		if off >= r.fileSize {
			return 0, io.EOF
		}
		return 0, nil
	}
	if off >= r.fileSize {
		return 0, io.EOF
	}

	want := int64(len(p))
	hitEOF := false
	if off+want > r.fileSize {
		want = r.fileSize - off
		hitEOF = true
	}

	// Fast path: serve header reads completely inside patched ftyp/moov without
	// touching the block cache or upstream network.
	if r.copyIfFullyPatched(p[:want], off) {
		if hitEOF {
			return int(want), io.EOF
		}
		return int(want), nil
	}

	written := int64(0)
	for written < want {
		cur := off + written
		blkIdx := cur / r.blockSize
		blkStart := blkIdx * r.blockSize
		blk, err := r.getBlock(ctx, blkIdx)
		if err != nil {
			return int(written), err
		}
		rel := cur - blkStart
		avail := int64(len(blk)) - rel
		if avail <= 0 {
			return int(written), io.ErrUnexpectedEOF
		}
		take := want - written
		if take > avail {
			take = avail
		}
		copy(p[written:written+take], blk[rel:rel+take])
		written += take
	}

	if hitEOF {
		return int(written), io.EOF
	}
	return int(written), nil
}

func (r *RandomAccessReader) copyIfFullyPatched(dst []byte, off int64) bool {
	end := off + int64(len(dst))
	cur := off
	for _, reg := range r.patched {
		if reg.end <= cur {
			continue
		}
		if reg.start > cur {
			return false
		}
		takeEnd := reg.end
		if takeEnd > end {
			takeEnd = end
		}
		copy(dst[cur-off:takeEnd-off], reg.data[cur-reg.start:takeEnd-reg.start])
		cur = takeEnd
		if cur >= end {
			return true
		}
	}
	return cur >= end
}

func (r *RandomAccessReader) getBlock(ctx context.Context, blkIdx int64) ([]byte, error) {
	r.mu.Lock()
	if el, ok := r.cache[blkIdx]; ok {
		r.lru.MoveToFront(el)
		data := el.Value.(*cachedBlock).data
		r.mu.Unlock()
		return data, nil
	}
	r.mu.Unlock()

	blkStart := blkIdx * r.blockSize
	blkEnd := blkStart + r.blockSize
	if blkEnd > r.fileSize {
		blkEnd = r.fileSize
	}

	blk, err := r.loadDecryptedWindow(ctx, blkStart, blkEnd)
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	if el, ok := r.cache[blkIdx]; ok {
		r.lru.MoveToFront(el)
		data := el.Value.(*cachedBlock).data
		r.mu.Unlock()
		return data, nil
	}
	el := r.lru.PushFront(&cachedBlock{index: blkIdx, data: blk})
	r.cache[blkIdx] = el
	for r.lru.Len() > r.maxBlocks {
		oldest := r.lru.Back()
		if oldest == nil {
			break
		}
		r.lru.Remove(oldest)
		delete(r.cache, oldest.Value.(*cachedBlock).index)
	}
	r.mu.Unlock()
	return blk, nil
}

func (r *RandomAccessReader) loadDecryptedWindow(ctx context.Context, winStart, winEnd int64) ([]byte, error) {
	// Locate all encrypted samples overlapping [winStart, winEnd).
	lo := sort.Search(len(r.samples), func(i int) bool {
		return r.samples[i].offset+r.samples[i].size > winStart
	})
	hi := sort.Search(len(r.samples), func(i int) bool {
		return r.samples[i].offset >= winEnd
	})

	fetchStart := winStart
	fetchEnd := winEnd
	if lo < hi {
		if r.samples[lo].offset < fetchStart {
			fetchStart = r.samples[lo].offset
		}
		last := r.samples[hi-1]
		if lastEnd := last.offset + last.size; lastEnd > fetchEnd {
			fetchEnd = lastEnd
		}
	}

	if fetchEnd-fetchStart > r.maxFetchBytes {
		return nil, fmt.Errorf("classic: aligned window [%d,%d) (%d bytes) exceeds fetch limit %d", fetchStart, fetchEnd, fetchEnd-fetchStart, r.maxFetchBytes)
	}

	raw, err := readRangeExact(ctx, r.src, r.fileSize, fetchStart, fetchEnd-fetchStart)
	if err != nil {
		return nil, err
	}

	var ctBuf []byte
	for i := lo; i < hi; i++ {
		s := r.samples[i]
		rel := s.offset - fetchStart
		sampleBuf := raw[rel : rel+s.size]
		decryptStreamSampleInPlace(sampleBuf, s.cipher, &ctBuf)
	}

	var out []byte
	if winStart == fetchStart && winEnd == fetchEnd {
		out = raw
	} else {
		out = make([]byte, winEnd-winStart)
		copy(out, raw[winStart-fetchStart:winEnd-fetchStart])
	}

	// Overlay any patched header regions intersecting [winStart, winEnd).
	for _, reg := range r.patched {
		if reg.end <= winStart || reg.start >= winEnd {
			continue
		}
		ovStart := reg.start
		if ovStart < winStart {
			ovStart = winStart
		}
		ovEnd := reg.end
		if ovEnd > winEnd {
			ovEnd = winEnd
		}
		copy(out[ovStart-winStart:ovEnd-winStart], reg.data[ovStart-reg.start:ovEnd-reg.start])
	}

	return out, nil
}

func decryptStreamSampleInPlace(sampleBuf []byte, sc *streamSampleCipher, ctBuf *[]byte) {
	if sc == nil {
		return
	}
	if sc.isVideo {
		decryptOneVideoSample(sampleBuf, sc.blk, sc.iv, ctBuf)
		return
	}
	nblk := (int64(len(sampleBuf)) / aes.BlockSize) * aes.BlockSize
	if nblk > 0 {
		cipher.NewCBCDecrypter(sc.blk, sc.iv).CryptBlocks(sampleBuf[:nblk], sampleBuf[:nblk])
	}
}

// NewReadSeeker returns a context-bound [io.ReadSeeker] over r suitable for
// direct use with [net/http.ServeContent]. Canceling ctx aborts in-flight
// upstream Range fetches.
func (r *RandomAccessReader) NewReadSeeker(ctx context.Context) io.ReadSeeker {
	if ctx == nil {
		ctx = context.Background()
	}
	return &randomAccessSeeker{r: r, ctx: ctx}
}

type randomAccessSeeker struct {
	r   *RandomAccessReader
	ctx context.Context
	pos int64
}

func (s *randomAccessSeeker) Read(p []byte) (int, error) {
	n, err := s.r.ReadAtContext(s.ctx, p, s.pos)
	s.pos += int64(n)
	return n, err
}

func (s *randomAccessSeeker) Seek(offset int64, whence int) (int64, error) {
	var base int64
	switch whence {
	case io.SeekStart:
		base = 0
	case io.SeekCurrent:
		base = s.pos
	case io.SeekEnd:
		base = s.r.fileSize
	default:
		return 0, errors.New("classic: invalid seek whence")
	}
	next := base + offset
	if next < 0 {
		return 0, errors.New("classic: negative seek position")
	}
	s.pos = next
	return next, nil
}
