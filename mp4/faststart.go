package mp4

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"
)

type topLevelMP4Box struct {
	typ          string
	start        int64
	size         int64
	headerSize   int64
	extendsToEOF bool
}

var (
	errInvalidTopLevelMP4      = errors.New("mp4: invalid top-level box layout")
	errUnsupportedMP4TagLayout = errors.New("mp4: box layout unsupported by metadata/faststart writer")
)

// ErrInsufficientDiskSpace is returned when the target volume does not have
// enough free space to safely stage a faststart rewrite beside the source file.
var ErrInsufficientDiskSpace = errors.New("mp4: insufficient disk space for faststart migration")

const (
	maxSingleWriteHeadSlotBytes     = 4 << 20
	defaultFaststartFreeSpaceBuffer = 64 << 20
)

var zeroPadBuf [32 << 10]byte

func writeZeroBytes(w io.Writer, n int64) error {
	for n > 0 {
		step := min(n, int64(len(zeroPadBuf)))
		if written, err := w.Write(zeroPadBuf[:step]); err != nil {
			return err
		} else if int64(written) != step {
			return io.ErrShortWrite
		}
		n -= step
	}
	return nil
}

// FaststartState classifies a local M4A/MP4 file's container layout.
type FaststartState string

const (
	// FaststartCompliant means moov already precedes all mdat boxes.
	FaststartCompliant FaststartState = "compliant"
	// FaststartNeedsMigration means a tail moov, or an explicitly requested
	// upgrade of legacy top-level metadata padding.
	FaststartNeedsMigration FaststartState = "needs_migration"
	// FaststartUnsupported means the file should not be rewritten (symlink,
	// fragmented moof, encrypted sample entries, malformed boxes, or non-MP4).
	FaststartUnsupported FaststartState = "unsupported"
)

// FaststartStatus describes one file's container layout without reading media
// payload bytes.
type FaststartStatus struct {
	State    FaststartState
	Reason   string
	FileSize int64
	MdatSize int64
}

// Compliant reports whether the file meets the requested faststart policy.
func (s FaststartStatus) Compliant() bool { return s.State == FaststartCompliant }

// NeedsMigration reports whether the requested faststart policy needs a rewrite.
func (s FaststartStatus) NeedsMigration() bool { return s.State == FaststartNeedsMigration }

// Unsupported reports whether the file is unsuitable for faststart migration.
func (s FaststartStatus) Unsupported() bool { return s.State == FaststartUnsupported }

// FaststartMigrateOptions configures [MigrateFileToFaststartWithOptions].
type FaststartMigrateOptions struct {
	// RepackMetadataPadding also upgrades tagged head-moov files with legacy
	// free/skip space following moov. Disabled by default for v1 callers.
	RepackMetadataPadding bool
	// PreserveModTime restores the source file's modification time after atomic
	// replacement.
	PreserveModTime bool
	// MinFreeSpaceBuffer is the safety margin added on top of the source file
	// size when FreeSpaceFn is set. Zero defaults to 64 MiB.
	MinFreeSpaceBuffer int64
	// FreeSpaceFn optionally returns available free bytes on the volume
	// containing dir before staging a rewrite.
	FreeSpaceFn func(dir string) (uint64, error)
}

// FaststartMigrateResult summarizes the outcome of
// [MigrateFileToFaststartWithOptions].
type FaststartMigrateResult struct {
	Migrated bool
	Status   FaststartStatus
	OldSize  int64
	NewSize  int64
}

type tagWriteMode int

const (
	tagWriteModeUnsupported tagWriteMode = iota
	tagWriteModeInPlaceHead
	tagWriteModeStreamFaststart
)

type progressiveMP4Layout struct {
	eligible    bool
	ftyp        topLevelMP4Box
	moov        topLevelMP4Box
	moovIdx     int
	isHeadSlot  bool
	headSlotEnd int64
}

var pathLocks struct {
	mu      sync.Mutex
	entries map[string]*pathLockEntry
}

type pathLockEntry struct {
	token chan struct{}
	refs  int
}

func lockPathContext(ctx context.Context, path string) (func(), error) {
	key, err := filepath.Abs(path)
	if err != nil {
		key = filepath.Clean(path)
	}
	pathLocks.mu.Lock()
	if pathLocks.entries == nil {
		pathLocks.entries = make(map[string]*pathLockEntry)
	}
	entry := pathLocks.entries[key]
	if entry == nil {
		entry = &pathLockEntry{token: make(chan struct{}, 1)}
		entry.token <- struct{}{}
		pathLocks.entries[key] = entry
	}
	entry.refs++
	pathLocks.mu.Unlock()

	select {
	case <-entry.token:
		return func() {
			entry.token <- struct{}{}
			pathLocks.mu.Lock()
			entry.refs--
			if entry.refs == 0 && pathLocks.entries[key] == entry {
				delete(pathLocks.entries, key)
			}
			pathLocks.mu.Unlock()
		}, nil
	case <-ctx.Done():
		pathLocks.mu.Lock()
		entry.refs--
		if entry.refs == 0 && pathLocks.entries[key] == entry {
			delete(pathLocks.entries, key)
		}
		pathLocks.mu.Unlock()
		return nil, ctx.Err()
	}
}

// WriteTags writes iTunes metadata tags to the progressive MP4/M4A file at path
// in pure Go without external tools or temporary metadata shell files:
//
//  1. When path is a regular file with ftyp -> moov -> [free...] -> mdat layout
//     and the updated moov fits in the leading head slot (0 or >= 8 bytes left),
//     it overwrites the head slot in place via a single contiguous WriteAt with
//     best-effort rollback on failure (zero mdat reads/copies, untouched stco/co64).
//  2. Otherwise (head slot overflow, 1-7 byte gap, symlink, tail moov), it
//     performs a single-pass streaming faststart remux with iterative fixed-point
//     stco <-> co64 chunk offset remapping and atomic rename.
//
// Both paths place spare space immediately after ilst inside moov/udta/meta.
func WriteTags(ctx context.Context, path string, tags TrackTags, opts TagWriteOptions) error {
	_, err := writeTagsWithMode(ctx, path, tags, opts)
	return err
}

func writeTagsWithMode(ctx context.Context, path string, tags TrackTags, opts TagWriteOptions) (mode tagWriteMode, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return tagWriteModeUnsupported, err
	}
	unlock, err := lockPathContext(ctx, path)
	if err != nil {
		return tagWriteModeUnsupported, err
	}
	defer unlock()

	lstat, err := os.Lstat(path)
	if err != nil {
		return tagWriteModeUnsupported, err
	}
	isSymlink := lstat.Mode()&os.ModeSymlink != 0

	openFlags := os.O_RDWR
	if isSymlink {
		openFlags = os.O_RDONLY
	}
	source, err := os.OpenFile(path, openFlags, 0)
	if err != nil {
		return tagWriteModeUnsupported, err
	}
	sourceClosed := false
	defer func() {
		if sourceClosed {
			return
		}
		if closeErr := source.Close(); err == nil && closeErr != nil {
			err = closeErr
		}
	}()

	stat, err := source.Stat()
	if err != nil {
		return tagWriteModeUnsupported, err
	}
	oldModTime := stat.ModTime()
	oldMode := stat.Mode().Perm()

	boxes, err := readTopLevelMP4Boxes(source, stat.Size())
	if err != nil {
		return tagWriteModeUnsupported, err
	}
	layout, err := analyzeProgressiveMP4Layout(boxes)
	if err != nil {
		return tagWriteModeUnsupported, err
	}
	if !layout.eligible {
		return tagWriteModeUnsupported, fmt.Errorf("%w: not a progressive single-moov MP4", errUnsupportedMP4TagLayout)
	}

	ftypBytes := make([]byte, layout.ftyp.size)
	if _, err = io.ReadFull(io.NewSectionReader(source, layout.ftyp.start, layout.ftyp.size), ftypBytes); err != nil {
		return tagWriteModeUnsupported, err
	}
	origMoovBytes := make([]byte, layout.moov.size)
	if _, err = io.ReadFull(io.NewSectionReader(source, layout.moov.start, layout.moov.size), origMoovBytes); err != nil {
		return tagWriteModeUnsupported, err
	}

	plan, err := planMoovTags(origMoovBytes, tags, opts)
	if err != nil {
		return tagWriteModeUnsupported, err
	}
	if err = ctx.Err(); err != nil {
		return tagWriteModeUnsupported, err
	}

	// Fast path 1: head-moov with adjacent free padding where newMoov fits with
	// 0 or >= 8 bytes left (and target is not a symlink).
	if !isSymlink && layout.isHeadSlot {
		slotSize := layout.headSlotEnd - layout.moov.start
		rem := slotSize - plan.size()
		// Don't turn an arbitrarily large legacy free box into a moov that
		// subsequent editors would have to load entirely into memory.
		maxPad := int64(maxHeadReserveBytes)
		if opts.MaxFreePaddingBytes > 0 && int64(opts.MaxFreePaddingBytes) < maxPad {
			maxPad = int64(opts.MaxFreePaddingBytes)
		}
		if rem == 0 || (rem >= minMP4FreeBoxBytes && rem <= maxPad && slotSize <= math.MaxUint32) {
			if err = writeHeadSlotInPlace(source, layout, boxes, origMoovBytes, plan, rem); err != nil {
				return tagWriteModeInPlaceHead, err
			}
			sourceClosed = true
			if err = source.Close(); err != nil {
				return tagWriteModeInPlaceHead, err
			}
			if opts.PreserveModTime {
				_ = os.Chtimes(path, oldModTime, oldModTime)
			}
			return tagWriteModeInPlaceHead, nil
		}
	}

	// Fast path 2: pure-Go single-pass streaming faststart remux.
	if err = ctx.Err(); err != nil {
		return tagWriteModeUnsupported, err
	}
	hasIloc, err := hasTopLevelMetaIloc(source, boxes)
	if err != nil {
		return tagWriteModeUnsupported, err
	}
	if hasIloc {
		return tagWriteModeUnsupported, fmt.Errorf("%w: top-level meta/iloc box uses absolute file offsets", errUnsupportedMP4TagLayout)
	}
	keptBoxes := keptBoxesForFaststart(boxes)
	patchedMoov, err := plan.faststartHead(layout.ftyp.size, keptBoxes)
	if err != nil {
		return tagWriteModeUnsupported, err
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), stagingTempPattern(path))
	if err != nil {
		return tagWriteModeUnsupported, err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	bw := bufio.NewWriterSize(tmp, progressiveMuxWriteBufSize)
	if _, err = bw.Write(ftypBytes); err != nil {
		_ = tmp.Close()
		return tagWriteModeUnsupported, err
	}
	if _, err = bw.Write(patchedMoov); err != nil {
		_ = tmp.Close()
		return tagWriteModeUnsupported, err
	}
	copyBuf := make([]byte, progressiveMuxWriteBufSize)
	for _, b := range keptBoxes {
		if _, err = copyWithContext(ctx, bw, io.NewSectionReader(source, b.start, b.size), copyBuf); err != nil {
			_ = tmp.Close()
			return tagWriteModeUnsupported, err
		}
	}
	if err = bw.Flush(); err != nil {
		_ = tmp.Close()
		return tagWriteModeUnsupported, err
	}
	if err = tmp.Chmod(oldMode); err != nil {
		_ = tmp.Close()
		return tagWriteModeUnsupported, err
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return tagWriteModeUnsupported, err
	}
	if err = tmp.Close(); err != nil {
		return tagWriteModeUnsupported, err
	}
	if err = ctx.Err(); err != nil {
		return tagWriteModeUnsupported, err
	}

	// Close source before rename so Windows can replace path atomically.
	sourceClosed = true
	if err = source.Close(); err != nil {
		return tagWriteModeUnsupported, err
	}
	if err = os.Rename(tmpPath, path); err != nil {
		return tagWriteModeUnsupported, err
	}
	cleanupTmp = false
	if opts.PreserveModTime {
		_ = os.Chtimes(path, oldModTime, oldModTime)
	}
	return tagWriteModeStreamFaststart, nil
}

// ProbeFaststart inspects path's top-level MP4 boxes without reading mdat
// payload bytes and classifies whether it is already faststart-compliant,
// needs migration, or is unsupported.
func ProbeFaststart(path string) (FaststartStatus, error) {
	return ProbeFaststartWithOptions(path, FaststartMigrateOptions{})
}

// ProbeFaststartWithOptions uses the same eligibility rules as migration.
// Only RepackMetadataPadding affects scanning; no disk-space callback runs.
func ProbeFaststartWithOptions(path string, opts FaststartMigrateOptions) (FaststartStatus, error) {
	lstat, err := os.Lstat(path)
	if err != nil {
		return FaststartStatus{}, err
	}
	if lstat.Mode()&os.ModeSymlink != 0 {
		return FaststartStatus{
			State:    FaststartUnsupported,
			Reason:   "symlink",
			FileSize: lstat.Size(),
		}, nil
	}
	if !lstat.Mode().IsRegular() {
		return FaststartStatus{
			State:    FaststartUnsupported,
			Reason:   "not_regular_file",
			FileSize: lstat.Size(),
		}, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return FaststartStatus{}, err
	}
	defer func() { _ = f.Close() }()
	stat, err := f.Stat()
	if err != nil {
		return FaststartStatus{}, err
	}
	res, _, _, err := probeFaststartFile(f, stat.Size(), opts.RepackMetadataPadding)
	return res, err
}

func probeFaststartFile(f *os.File, fileSize int64, repack bool) (FaststartStatus, []topLevelMP4Box, progressiveMP4Layout, error) {
	boxes, err := readTopLevelMP4Boxes(f, fileSize)
	if err != nil {
		if errors.Is(err, errInvalidTopLevelMP4) {
			return FaststartStatus{
				State:    FaststartUnsupported,
				Reason:   "not_mp4",
				FileSize: fileSize,
			}, nil, progressiveMP4Layout{}, nil
		}
		return FaststartStatus{}, nil, progressiveMP4Layout{}, err
	}

	var mdatPayload int64
	var hasMoof bool
	for _, b := range boxes {
		switch b.typ {
		case "mdat":
			mdatPayload += b.size - b.headerSize
		case "moof":
			hasMoof = true
		}
	}
	if hasMoof {
		return FaststartStatus{
			State:    FaststartUnsupported,
			Reason:   "fragmented",
			FileSize: fileSize,
			MdatSize: mdatPayload,
		}, boxes, progressiveMP4Layout{}, nil
	}

	layout, err := analyzeProgressiveMP4Layout(boxes)
	if err != nil {
		if errors.Is(err, errUnsupportedMP4TagLayout) {
			return FaststartStatus{
				State:    FaststartUnsupported,
				Reason:   "unsupported_header",
				FileSize: fileSize,
				MdatSize: mdatPayload,
			}, boxes, progressiveMP4Layout{}, nil
		}
		return FaststartStatus{}, nil, progressiveMP4Layout{}, err
	}
	if !layout.eligible {
		return FaststartStatus{
			State:    FaststartUnsupported,
			Reason:   "invalid_layout",
			FileSize: fileSize,
			MdatSize: mdatPayload,
		}, boxes, progressiveMP4Layout{}, nil
	}

	head := allMdatAfterMoov(boxes, layout.moov)
	compliant := FaststartStatus{State: FaststartCompliant, FileSize: fileSize, MdatSize: mdatPayload}
	if head && (!repack || !layout.isHeadSlot || layout.headSlotEnd-(layout.moov.start+layout.moov.size) <= minMP4FreeBoxBytes ||
		layout.headSlotEnd-layout.moov.start > maxHeadReserveBytes+8) {
		return compliant, boxes, layout, nil
	}
	if !head {
		hasIloc, err := hasTopLevelMetaIloc(f, boxes)
		if err != nil {
			return FaststartStatus{}, nil, progressiveMP4Layout{}, err
		}
		if hasIloc {
			return FaststartStatus{
				State:    FaststartUnsupported,
				Reason:   "meta_iloc",
				FileSize: fileSize,
				MdatSize: mdatPayload,
			}, boxes, layout, nil
		}
	}

	moov := io.NewSectionReader(f, layout.moov.start, layout.moov.size)
	encrypted, err := containerHasEncryptedStsd(moov, 8, layout.moov.size, "trak", "mdia", "minf", "stbl", "stsd")
	if err != nil {
		return FaststartStatus{}, nil, progressiveMP4Layout{}, err
	}
	if encrypted {
		return FaststartStatus{
			State: FaststartUnsupported, Reason: "encrypted",
			FileSize: fileSize, MdatSize: mdatPayload,
		}, boxes, layout, nil
	}
	if head {
		slot, err := findMetadataSlotAt(moov, int(layout.moov.size))
		if errors.Is(err, errUnsupportedMP4TagLayout) {
			// Opaque trees use the legacy top-level slot, including files
			// just migrated from a tail moov with extended metadata headers.
			return compliant, boxes, layout, nil
		}
		if err != nil {
			return FaststartStatus{}, nil, progressiveMP4Layout{}, err
		}
		if slot.ilstEnd-slot.ilst <= 8 {
			return compliant, boxes, layout, nil
		}
		return FaststartStatus{
			State: FaststartNeedsMigration, Reason: "legacy_metadata_padding",
			FileSize: fileSize, MdatSize: mdatPayload,
		}, boxes, layout, nil
	}

	return FaststartStatus{
		State:    FaststartNeedsMigration,
		FileSize: fileSize,
		MdatSize: mdatPayload,
	}, boxes, layout, nil
}

// MigrateFileToFaststart losslessly rewrites a tail-moov M4A/MP4 file into
// faststart layout (16 KiB free after ilst, or after moov without ilst) via atomic
// replacement while preserving the file's modification time and verbatim mdat
// payload. Files already faststart-compliant or unsupported are left untouched
// and return (false, nil).
func MigrateFileToFaststart(ctx context.Context, path string) (bool, error) {
	res, err := MigrateFileToFaststartWithOptions(ctx, path, FaststartMigrateOptions{
		PreserveModTime: true,
	})
	return res.Migrated, err
}

// MigrateFileToFaststartWithOptions is the configurable form of
// [MigrateFileToFaststart], supporting optional disk-space guards and detailed
// size/status reporting.
func MigrateFileToFaststartWithOptions(ctx context.Context, path string, opts FaststartMigrateOptions) (FaststartMigrateResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return FaststartMigrateResult{}, err
	}
	unlock, err := lockPathContext(ctx, path)
	if err != nil {
		return FaststartMigrateResult{}, err
	}
	defer unlock()

	lstat, err := os.Lstat(path)
	if err != nil {
		return FaststartMigrateResult{}, err
	}
	if lstat.Mode()&os.ModeSymlink != 0 {
		return FaststartMigrateResult{
			Status: FaststartStatus{
				State:    FaststartUnsupported,
				Reason:   "symlink",
				FileSize: lstat.Size(),
			},
			OldSize: lstat.Size(),
			NewSize: lstat.Size(),
		}, nil
	}
	if !lstat.Mode().IsRegular() {
		return FaststartMigrateResult{
			Status: FaststartStatus{
				State:    FaststartUnsupported,
				Reason:   "not_regular_file",
				FileSize: lstat.Size(),
			},
			OldSize: lstat.Size(),
			NewSize: lstat.Size(),
		}, nil
	}

	source, err := os.Open(path)
	if err != nil {
		return FaststartMigrateResult{}, err
	}
	sourceClosed := false
	defer func() {
		if !sourceClosed {
			_ = source.Close()
		}
	}()

	stat, err := source.Stat()
	if err != nil {
		return FaststartMigrateResult{}, err
	}
	oldSize := stat.Size()
	oldMode := stat.Mode().Perm()
	oldModTime := stat.ModTime()

	probe, boxes, layout, err := probeFaststartFile(source, oldSize, opts.RepackMetadataPadding)
	if err != nil {
		return FaststartMigrateResult{}, err
	}
	if probe.State != FaststartNeedsMigration {
		return FaststartMigrateResult{
			Migrated: false,
			Status:   probe,
			OldSize:  oldSize,
			NewSize:  oldSize,
		}, nil
	}

	if opts.FreeSpaceFn != nil {
		buf := opts.MinFreeSpaceBuffer
		if buf <= 0 {
			buf = defaultFaststartFreeSpaceBuffer
		}
		freeBytes, ferr := opts.FreeSpaceFn(filepath.Dir(path))
		if ferr == nil {
			needed := uint64(oldSize) + uint64(buf)
			if freeBytes < needed {
				return FaststartMigrateResult{}, fmt.Errorf("%w: need %d bytes, available %d bytes", ErrInsufficientDiskSpace, needed, freeBytes)
			}
		}
	}

	if err := ctx.Err(); err != nil {
		return FaststartMigrateResult{}, err
	}

	ftypBytes := make([]byte, layout.ftyp.size)
	if _, err := io.ReadFull(io.NewSectionReader(source, layout.ftyp.start, layout.ftyp.size), ftypBytes); err != nil {
		return FaststartMigrateResult{}, err
	}
	origMoovBytes := make([]byte, layout.moov.size)
	if _, err := io.ReadFull(io.NewSectionReader(source, layout.moov.start, layout.moov.size), origMoovBytes); err != nil {
		return FaststartMigrateResult{}, err
	}

	patchedMoov, keptBoxes, err := migrationHead(origMoovBytes, boxes, layout)
	if err != nil {
		return FaststartMigrateResult{}, fmt.Errorf("mp4: remap chunk offsets: %w", err)
	}

	tmp, err := os.CreateTemp(filepath.Dir(path), stagingTempPattern(path))
	if err != nil {
		return FaststartMigrateResult{}, err
	}
	tmpPath := tmp.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	bw := bufio.NewWriterSize(tmp, progressiveMuxWriteBufSize)
	if _, err := bw.Write(ftypBytes); err != nil {
		_ = tmp.Close()
		return FaststartMigrateResult{}, err
	}
	if _, err := bw.Write(patchedMoov); err != nil {
		_ = tmp.Close()
		return FaststartMigrateResult{}, err
	}
	copyBuf := make([]byte, progressiveMuxWriteBufSize)
	for _, b := range keptBoxes {
		if _, err := copyWithContext(ctx, bw, io.NewSectionReader(source, b.start, b.size), copyBuf); err != nil {
			_ = tmp.Close()
			return FaststartMigrateResult{}, err
		}
	}
	if err := bw.Flush(); err != nil {
		_ = tmp.Close()
		return FaststartMigrateResult{}, err
	}
	if err := tmp.Chmod(oldMode); err != nil {
		_ = tmp.Close()
		return FaststartMigrateResult{}, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return FaststartMigrateResult{}, err
	}
	tmpStat, err := tmp.Stat()
	if err != nil {
		_ = tmp.Close()
		return FaststartMigrateResult{}, err
	}
	newSize := tmpStat.Size()
	if err := tmp.Close(); err != nil {
		return FaststartMigrateResult{}, err
	}
	if err := ctx.Err(); err != nil {
		return FaststartMigrateResult{}, err
	}

	// Pre-rename structural verification: confirm moov precedes mdat and total
	// mdat payload bytes match the source file byte-for-byte.
	verifyProbe, err := ProbeFaststartWithOptions(tmpPath, opts)
	if err != nil {
		return FaststartMigrateResult{}, fmt.Errorf("mp4: verify staged faststart file: %w", err)
	}
	if verifyProbe.State != FaststartCompliant || verifyProbe.MdatSize != probe.MdatSize || (layout.isHeadSlot && newSize != oldSize) {
		return FaststartMigrateResult{}, fmt.Errorf("mp4: staged faststart verification failed: state=%s mdat=%d want=%d",
			verifyProbe.State, verifyProbe.MdatSize, probe.MdatSize)
	}

	if opts.PreserveModTime {
		_ = os.Chtimes(tmpPath, oldModTime, oldModTime)
	}

	// Close source before rename so Windows can replace path atomically.
	sourceClosed = true
	if err := source.Close(); err != nil {
		return FaststartMigrateResult{}, err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return FaststartMigrateResult{}, err
	}
	cleanupTmp = false
	if opts.PreserveModTime {
		_ = os.Chtimes(path, oldModTime, oldModTime)
	}
	return FaststartMigrateResult{
		Migrated: true,
		Status:   verifyProbe,
		OldSize:  oldSize,
		NewSize:  newSize,
	}, nil
}

func migrationHead(moov []byte, boxes []topLevelMP4Box, layout progressiveMP4Layout) ([]byte, []topLevelMP4Box, error) {
	slot, err := findMetadataSlot(moov)
	if errors.Is(err, errUnsupportedMP4TagLayout) && !layout.isHeadSlot {
		// Older versions migrated extended or non-iTunes trees as opaque
		// bytes. Keep that behavior instead of patching 64-bit size fields.
		kept := keptBoxesForFaststart(boxes)
		patched, err := remapMoovChunkOffsetsForFaststart(moov, layout.ftyp.size, faststartFreePaddingBytes, kept)
		if err != nil {
			return nil, nil, err
		}
		return append(patched, makeRawMP4Box("free", make([]byte, faststartFreePaddingBytes-8))...), kept, nil
	}
	if err != nil {
		return nil, nil, err
	}
	compact, err := slot.compact(moov)
	if err != nil {
		return nil, nil, err
	}
	if layout.isHeadSlot {
		// Repack only the contiguous slot. Keep every later box, even a
		// non-adjacent free, and never convert co64 or change any offset.
		i := layout.moovIdx + 1
		for i < len(boxes) && boxes[i].start < layout.headSlotEnd {
			i++
		}
		padded, err := paddedMoov(compact, int(layout.headSlotEnd-layout.moov.start)-len(compact))
		return padded, boxes[i:], err
	}
	kept := keptBoxesForFaststart(boxes)
	patched, err := faststartHead(compact, layout.ftyp.size, kept)
	return patched, kept, err
}

func stagingTempPattern(path string) string {
	base := filepath.Base(path)
	if len(base) > 120 {
		base = base[:120]
	}
	return "." + base + ".*.part"
}

func allMdatAfterMoov(boxes []topLevelMP4Box, moov topLevelMP4Box) bool {
	moovEnd := moov.start + moov.size
	for _, b := range boxes {
		if b.typ == "mdat" && b.start < moovEnd {
			return false
		}
	}
	return true
}

// Walk all tracks, reading only box headers and sample descriptions. Loading
// moov here would multiply the cost of large covers by the scan concurrency.
func containerHasEncryptedStsd(r io.ReaderAt, start, end int64, path ...string) (bool, error) {
	for start < end {
		a, b, hdr, ok, err := findMP4ChildBoxAt(r, start, end, path[0])
		if err != nil || !ok {
			return false, err
		}
		if len(path) > 1 {
			if encrypted, err := containerHasEncryptedStsd(r, a+hdr, b, path[1:]...); err != nil || encrypted {
				return encrypted, err
			}
		} else {
			if b-a > maxHeadReserveBytes {
				return false, fmt.Errorf("%w: oversized stsd", errUnsupportedMP4TagLayout)
			}
			stsd := make([]byte, b-a)
			if _, err := r.ReadAt(stsd, a); err != nil {
				return false, err
			}
			if encrypted, err := stsdHasEncryptedEntry(stsd, int(hdr)); err != nil || encrypted {
				return encrypted, err
			}
		}
		start = b
	}
	return false, nil
}

func stsdHasEncryptedEntry(stsd []byte, header int) (bool, error) {
	cur := header + 8 // skip version/flags(4) + entry_count(4)
	if cur > len(stsd) {
		return false, errInvalidTopLevelMP4
	}
	count := binary.BigEndian.Uint32(stsd[cur-4 : cur])
	for range count {
		typ, end, hdr, err := nextMP4Box(stsd, cur, len(stsd))
		if err != nil || binary.BigEndian.Uint32(stsd[cur:]) == 0 {
			return false, errInvalidTopLevelMP4
		}
		if typ == "enca" || typ == "encv" || bytes.Contains(stsd[cur+hdr:end], []byte("sinf")) {
			return true, nil
		}
		cur = end
	}
	if cur != len(stsd) {
		return false, errInvalidTopLevelMP4
	}
	return false, nil
}

func encodeTopLevelBoxHeader(b topLevelMP4Box) []byte {
	if b.headerSize == 16 {
		var hdr [16]byte
		binary.BigEndian.PutUint32(hdr[0:4], 1)
		copy(hdr[4:8], b.typ)
		binary.BigEndian.PutUint64(hdr[8:16], uint64(b.size))
		return hdr[:]
	}
	var hdr [8]byte
	binary.BigEndian.PutUint32(hdr[0:4], uint32(b.size))
	copy(hdr[4:8], b.typ)
	return hdr[:]
}

type writeAtSeeker interface {
	io.WriterAt
	io.WriteSeeker
}

// writeHeadSlotInPlace overwrites the slot with one WriteAt for ordinary heads.
// Large heads stream the padding and any suffix separately. On failure restore
// the original moov and adjacent free box headers as a best effort.
func writeHeadSlotInPlace(dst writeAtSeeker, layout progressiveMP4Layout, boxes []topLevelMP4Box, origMoovBytes []byte, plan *tagPlan, rem int64) error {
	slotSize := layout.headSlotEnd - layout.moov.start
	rollback := func() {
		_, _ = dst.WriteAt(origMoovBytes, layout.moov.start)
		for i := layout.moovIdx + 1; i < len(boxes); i++ {
			b := boxes[i]
			if b.start >= layout.headSlotEnd {
				break
			}
			_, _ = dst.WriteAt(encodeTopLevelBoxHeader(b), b.start)
		}
	}

	buf, at, err := plan.encode(rem, slotSize > maxSingleWriteHeadSlotBytes)
	if err != nil {
		return err
	}
	if at == 0 {
		if err := writeAtOrSeek(dst, buf, layout.moov.start); err != nil {
			rollback()
			return err
		}
		return nil
	}

	// Only the zero run was omitted. Siblings after ilst belong after it.
	if err := writeAtOrSeek(dst, buf[:at], layout.moov.start); err != nil {
		rollback()
		return err
	}
	zeroOff := layout.moov.start + int64(at)
	if _, err := dst.Seek(zeroOff, io.SeekStart); err != nil {
		rollback()
		return err
	}
	zeros := rem - minMP4FreeBoxBytes
	if err := writeZeroBytes(dst, zeros); err != nil {
		rollback()
		return err
	}
	if at < len(buf) {
		if err := writeAtOrSeek(dst, buf[at:], zeroOff+zeros); err != nil {
			rollback()
			return err
		}
	}
	return nil
}

func copyWithContext(ctx context.Context, dst io.Writer, src io.Reader, buf []byte) (int64, error) {
	var written int64
	for {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		nr, rerr := src.Read(buf)
		if nr > 0 {
			if err := ctx.Err(); err != nil {
				return written, err
			}
			nw, werr := dst.Write(buf[:nr])
			if nw > 0 {
				written += int64(nw)
			}
			if werr != nil {
				return written, werr
			}
			if nr != nw {
				return written, io.ErrShortWrite
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return written, nil
			}
			return written, rerr
		}
	}
}

func analyzeProgressiveMP4Layout(boxes []topLevelMP4Box) (progressiveMP4Layout, error) {
	var (
		ftyp      topLevelMP4Box
		moov      topLevelMP4Box
		ftypCount int
		moovCount int
		moovIdx   int
		mdatCount int
		moofCount int
	)
	for i, box := range boxes {
		switch box.typ {
		case "ftyp":
			ftyp, ftypCount = box, ftypCount+1
		case "moov":
			moov, moovCount, moovIdx = box, moovCount+1, i
		case "mdat":
			mdatCount++
		case "moof":
			moofCount++
		}
	}
	if moofCount > 0 || ftypCount != 1 || moovCount != 1 || mdatCount == 0 || ftyp.start != 0 {
		return progressiveMP4Layout{}, nil
	}
	if ftyp.extendsToEOF || ftyp.headerSize != 8 {
		return progressiveMP4Layout{}, fmt.Errorf("%w: top-level ftyp uses a non-32-bit size", errUnsupportedMP4TagLayout)
	}
	if moov.extendsToEOF || moov.headerSize != 8 {
		return progressiveMP4Layout{}, fmt.Errorf("%w: top-level moov uses a non-32-bit size", errUnsupportedMP4TagLayout)
	}
	out := progressiveMP4Layout{
		eligible: true,
		ftyp:     ftyp,
		moov:     moov,
		moovIdx:  moovIdx,
	}
	if moovIdx == 1 {
		allMdatAfter := true
		for _, box := range boxes {
			if box.typ == "mdat" && box.start < moov.start+moov.size {
				allMdatAfter = false
				break
			}
		}
		if allMdatAfter {
			out.isHeadSlot = true
			end := moov.start + moov.size
			for i := moovIdx + 1; i < len(boxes); i++ {
				b := boxes[i]
				if (b.typ == "free" || b.typ == "skip") && !b.extendsToEOF {
					end = b.start + b.size
					continue
				}
				break
			}
			out.headSlotEnd = end
		}
	}
	return out, nil
}

// keptBoxesForFaststart returns the non-ftyp, non-moov top-level boxes in their
// original relative order, stripping leading free/skip padding before the first
// mdat.
func keptBoxesForFaststart(boxes []topLevelMP4Box) []topLevelMP4Box {
	firstMdat := -1
	for i, b := range boxes {
		if b.typ == "mdat" {
			firstMdat = i
			break
		}
	}
	kept := make([]topLevelMP4Box, 0, len(boxes))
	for i, b := range boxes {
		if b.typ == "ftyp" || b.typ == "moov" {
			continue
		}
		if (b.typ == "free" || b.typ == "skip") && (firstMdat < 0 || i < firstMdat) {
			continue
		}
		kept = append(kept, b)
	}
	return kept
}

type boxOffsetSpan struct {
	oldStart int64
	oldEnd   int64
	newStart int64
}

// Remap just the tracks and opaque movie siblings. An empty udta marks
// the insertion point even when a preceding stco changes width. Count the
// omitted body and cushion in each iteration, then encode the artwork once.
func (p tagPlan) faststartHead(ftypSize int64, kept []topLevelMP4Box) ([]byte, error) {
	size := len(p.beforeUdta) + 8 + len(p.afterUdta)
	movie := appendTagHeader(make([]byte, 0, size), "moov", int64(size))
	movie = append(movie, p.beforeUdta[8:]...)
	movie = appendTagHeader(movie, "udta", 8)
	movie = append(movie, p.afterUdta...)
	patched, err := remapMoovChunkOffsetsForFaststart(movie, ftypSize, p.udtaSize-8+faststartFreePaddingBytes, kept)
	if err != nil {
		return nil, err
	}
	start, end, _, ok, err := findMP4ChildBox(patched, 8, len(patched), "udta")
	if err != nil || !ok || end-start != 8 {
		return nil, errInvalidTopLevelMP4
	}
	p.beforeUdta, p.afterUdta = patched[:start], patched[end:]
	out, _, err := p.encode(faststartFreePaddingBytes, false)
	return out, err
}

// Account for the cushion exactly once, then insert it only after stco/co64
// widths have converged, so offset remapping never copies padding.
func faststartHead(moov []byte, ftypSize int64, kept []topLevelMP4Box) ([]byte, error) {
	patched, err := remapMoovChunkOffsetsForFaststart(moov, ftypSize, faststartFreePaddingBytes, kept)
	if err != nil {
		return nil, err
	}
	return paddedMoov(patched, faststartFreePaddingBytes)
}

// remapMoovChunkOffsetsForFaststart shifts every track's stco/co64 chunk
// offsets from the source file's box positions to their new positions in
// [ftyp][moov + padding][keptBoxes...]. It automatically upgrades
// stco -> co64 when any offset crosses 0xFFFFFFFF and downgrades co64 -> stco
// when all offsets fit in 32 bits, iterating to a fixed point when box sizes
// change.
func remapMoovChunkOffsetsForFaststart(origMoov []byte, ftypSize, freePadding int64, keptBoxes []topLevelMP4Box) ([]byte, error) {
	assumedMoovLen := int64(len(origMoov))
	maxIters := max(8, countChunkOffsetTables(origMoov)+4)
	for range maxIters {
		spans := make([]boxOffsetSpan, len(keptBoxes))
		cursor := ftypSize + assumedMoovLen + freePadding
		for i, b := range keptBoxes {
			spans[i] = boxOffsetSpan{
				oldStart: b.start,
				oldEnd:   b.start + b.size,
				newStart: cursor,
			}
			cursor += b.size
		}
		rebuilt, err := rebuildMoovWithRemappedOffsets(origMoov, spans)
		if err != nil {
			return nil, err
		}
		if int64(len(rebuilt)) == assumedMoovLen {
			return rebuilt, nil
		}
		assumedMoovLen = int64(len(rebuilt))
	}
	return nil, errors.New("mp4: chunk offset table failed to converge during faststart remux")
}

func countChunkOffsetTables(box []byte) int {
	if len(box) < 8 {
		return 0
	}
	count := 0
	var walk func(buf []byte, start, end int)
	walk = func(buf []byte, start, end int) {
		for off := start; off < end; {
			typ, childEnd, hdr, err := nextMP4Box(buf, off, end)
			if err != nil {
				return
			}
			switch typ {
			case "stco", "co64":
				count++
			case "trak", "mdia", "minf", "stbl":
				walk(buf, off+hdr, childEnd)
			}
			off = childEnd
		}
	}
	walk(box, 8, len(box))
	return count
}

func mapChunkOffset(oldOff uint64, spans []boxOffsetSpan) (uint64, error) {
	if oldOff > math.MaxInt64 {
		return 0, fmt.Errorf("mp4: chunk offset %d overflows int64", oldOff)
	}
	off := int64(oldOff)
	for _, sp := range spans {
		if off >= sp.oldStart && off < sp.oldEnd {
			mapped := sp.newStart + (off - sp.oldStart)
			if mapped < 0 {
				return 0, fmt.Errorf("mp4: remapped chunk offset %d underflow", mapped)
			}
			return uint64(mapped), nil
		}
	}
	for _, sp := range spans {
		if off == sp.oldEnd {
			mapped := sp.newStart + (off - sp.oldStart)
			if mapped >= 0 {
				return uint64(mapped), nil
			}
		}
	}
	return 0, fmt.Errorf("mp4: chunk offset %d lies outside kept boxes", oldOff)
}

func rebuildMoovWithRemappedOffsets(moov []byte, spans []boxOffsetSpan) ([]byte, error) {
	if len(moov) < 8 {
		return nil, errInvalidTopLevelMP4
	}
	out := make([]byte, 8, len(moov))
	copy(out[4:8], "moov")
	for off := 8; off < len(moov); {
		typ, childEnd, hdr, err := nextMP4Box(moov, off, len(moov))
		if err != nil {
			return nil, err
		}
		if typ == "trak" {
			if hdr != 8 {
				return nil, fmt.Errorf("%w: non-32-bit trak box", errUnsupportedMP4TagLayout)
			}
			rebuiltTrak, err := rebuildContainerWithRemappedChild(moov[off:childEnd], "mdia", func(mdia []byte) ([]byte, error) {
				return rebuildContainerWithRemappedChild(mdia, "minf", func(minf []byte) ([]byte, error) {
					return rebuildContainerWithRemappedChild(minf, "stbl", func(stbl []byte) ([]byte, error) {
						return rebuildStblChunkOffsets(stbl, spans)
					})
				})
			})
			if err != nil {
				return nil, err
			}
			out = append(out, rebuiltTrak...)
		} else {
			out = append(out, moov[off:childEnd]...)
		}
		off = childEnd
	}
	if int64(len(out)) > math.MaxUint32 {
		return nil, errors.New("mp4: moov exceeds 4 GiB after offset remap")
	}
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	return out, nil
}

func rebuildContainerWithRemappedChild(box []byte, targetType string, transform func([]byte) ([]byte, error)) ([]byte, error) {
	if len(box) < 8 {
		return nil, errInvalidTopLevelMP4
	}
	out := make([]byte, 8, len(box))
	copy(out[4:8], box[4:8])
	for off := 8; off < len(box); {
		typ, childEnd, hdr, err := nextMP4Box(box, off, len(box))
		if err != nil {
			return nil, err
		}
		if typ == targetType {
			if hdr != 8 {
				return nil, fmt.Errorf("%w: non-32-bit %s box", errUnsupportedMP4TagLayout, targetType)
			}
			transformed, err := transform(box[off:childEnd])
			if err != nil {
				return nil, err
			}
			out = append(out, transformed...)
		} else {
			out = append(out, box[off:childEnd]...)
		}
		off = childEnd
	}
	if int64(len(out)) > math.MaxUint32 {
		return nil, fmt.Errorf("mp4: %s exceeds 4 GiB after offset remap", string(box[4:8]))
	}
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	return out, nil
}

func rebuildStblChunkOffsets(stbl []byte, spans []boxOffsetSpan) ([]byte, error) {
	if len(stbl) < 8 {
		return nil, errInvalidTopLevelMP4
	}
	out := make([]byte, 8, len(stbl))
	copy(out[4:8], "stbl")
	for off := 8; off < len(stbl); {
		typ, childEnd, hdr, err := nextMP4Box(stbl, off, len(stbl))
		if err != nil {
			return nil, err
		}
		if typ == "stco" || typ == "co64" {
			if hdr != 8 || off+16 > childEnd {
				return nil, errInvalidTopLevelMP4
			}
			count := binary.BigEndian.Uint32(stbl[off+12 : off+16])
			entryWidth := int64(4)
			if typ == "co64" {
				entryWidth = 8
			}
			if int64(off)+16+int64(count)*entryWidth > int64(childEnd) {
				return nil, errInvalidTopLevelMP4
			}
			mapped := make([]uint64, count)
			var maxOff uint64
			for i := uint32(0); i < count; i++ {
				pos := off + 16 + int(i)*int(entryWidth)
				var oldOff uint64
				if typ == "stco" {
					oldOff = uint64(binary.BigEndian.Uint32(stbl[pos : pos+4]))
				} else {
					oldOff = binary.BigEndian.Uint64(stbl[pos : pos+8])
				}
				newOff, err := mapChunkOffset(oldOff, spans)
				if err != nil {
					return nil, err
				}
				mapped[i] = newOff
				if newOff > maxOff {
					maxOff = newOff
				}
			}
			if maxOff > math.MaxUint32 {
				boxSize := int64(16) + int64(count)*8
				if boxSize > math.MaxUint32 {
					return nil, errors.New("mp4: co64 box exceeds 4 GiB")
				}
				co64 := make([]byte, boxSize)
				binary.BigEndian.PutUint32(co64[0:4], uint32(boxSize))
				copy(co64[4:8], "co64")
				copy(co64[8:12], stbl[off+8:off+12])
				binary.BigEndian.PutUint32(co64[12:16], count)
				for i, v := range mapped {
					binary.BigEndian.PutUint64(co64[16+i*8:24+i*8], v)
				}
				out = append(out, co64...)
			} else {
				boxSize := int64(16) + int64(count)*4
				if boxSize > math.MaxUint32 {
					return nil, errors.New("mp4: stco box exceeds 4 GiB")
				}
				stco := make([]byte, boxSize)
				binary.BigEndian.PutUint32(stco[0:4], uint32(boxSize))
				copy(stco[4:8], "stco")
				copy(stco[8:12], stbl[off+8:off+12])
				binary.BigEndian.PutUint32(stco[12:16], count)
				for i, v := range mapped {
					binary.BigEndian.PutUint32(stco[16+i*4:20+i*4], uint32(v))
				}
				out = append(out, stco...)
			}
		} else {
			out = append(out, stbl[off:childEnd]...)
		}
		off = childEnd
	}
	if int64(len(out)) > math.MaxUint32 {
		return nil, errors.New("mp4: stbl exceeds 4 GiB after offset remap")
	}
	binary.BigEndian.PutUint32(out[0:4], uint32(len(out)))
	return out, nil
}

func readTopLevelMP4Boxes(r io.ReaderAt, fileSize int64) ([]topLevelMP4Box, error) {
	if fileSize < 0 {
		return nil, errInvalidTopLevelMP4
	}
	var boxes []topLevelMP4Box
	for offset := int64(0); offset < fileSize; {
		if fileSize-offset < 8 {
			return nil, errInvalidTopLevelMP4
		}
		var header [16]byte
		if _, err := r.ReadAt(header[:8], offset); err != nil {
			return nil, err
		}
		rawSize := binary.BigEndian.Uint32(header[:4])
		size := int64(rawSize)
		headerSize := int64(8)
		switch size {
		case 0:
			size = fileSize - offset
		case 1:
			if fileSize-offset < 16 {
				return nil, errInvalidTopLevelMP4
			}
			if _, err := r.ReadAt(header[8:16], offset+8); err != nil {
				return nil, err
			}
			extended := binary.BigEndian.Uint64(header[8:16])
			if extended > uint64(^uint64(0)>>1) {
				return nil, errInvalidTopLevelMP4
			}
			size = int64(extended)
			headerSize = 16
		}
		if size < headerSize || size > fileSize-offset {
			return nil, errInvalidTopLevelMP4
		}
		boxes = append(boxes, topLevelMP4Box{
			typ:          string(header[4:8]),
			start:        offset,
			size:         size,
			headerSize:   headerSize,
			extendsToEOF: rawSize == 0,
		})
		offset += size
	}
	return boxes, nil
}

func findMP4ChildBox(buf []byte, start, end int, target string) (boxStart, boxEnd, headerSize int, ok bool, err error) {
	for off := start; off < end; {
		typ, childEnd, hdr, err := nextMP4Box(buf, off, end)
		if err != nil {
			return 0, 0, 0, false, err
		}
		if typ == target {
			return off, childEnd, hdr, true, nil
		}
		off = childEnd
	}
	return 0, 0, 0, false, nil
}

func nextMP4Box(buf []byte, off, end int) (typ string, boxEnd, headerSize int, err error) {
	if off+8 > end {
		return "", 0, 0, errInvalidTopLevelMP4
	}
	rawSize := binary.BigEndian.Uint32(buf[off : off+4])
	typ = string(buf[off+4 : off+8])
	switch rawSize {
	case 0:
		return typ, end, 8, nil
	case 1:
		if off+16 > end {
			return "", 0, 0, errInvalidTopLevelMP4
		}
		ext := binary.BigEndian.Uint64(buf[off+8 : off+16])
		if ext < 16 || ext > uint64(end-off) {
			return "", 0, 0, errInvalidTopLevelMP4
		}
		return typ, off + int(ext), 16, nil
	default:
		if rawSize < 8 || int64(rawSize) > int64(end-off) {
			return "", 0, 0, errInvalidTopLevelMP4
		}
		return typ, off + int(rawSize), 8, nil
	}
}

func nextMP4BoxAt(r io.ReaderAt, off, end int64) (boxStart, boxEnd, headerSize int64, ok bool, err error) {
	if off >= end {
		return 0, 0, 0, false, nil
	}
	if end-off < 8 {
		return 0, 0, 0, false, errInvalidTopLevelMP4
	}
	var hdr [16]byte
	if _, err := r.ReadAt(hdr[:8], off); err != nil {
		return 0, 0, 0, false, err
	}
	rawSize := binary.BigEndian.Uint32(hdr[:4])
	switch rawSize {
	case 0:
		return off, end, 8, true, nil
	case 1:
		if end-off < 16 {
			return 0, 0, 0, false, errInvalidTopLevelMP4
		}
		if _, err := r.ReadAt(hdr[8:16], off+8); err != nil {
			return 0, 0, 0, false, err
		}
		ext := binary.BigEndian.Uint64(hdr[8:16])
		if ext < 16 || ext > uint64(end-off) {
			return 0, 0, 0, false, errInvalidTopLevelMP4
		}
		return off, off + int64(ext), 16, true, nil
	default:
		if rawSize < 8 || int64(rawSize) > end-off {
			return 0, 0, 0, false, errInvalidTopLevelMP4
		}
		return off, off + int64(rawSize), 8, true, nil
	}
}

func findMP4ChildBoxAt(r io.ReaderAt, start, end int64, target string) (boxStart, boxEnd, headerSize int64, ok bool, err error) {
	boxStart, boxEnd, headerSize, ok, _, err = findMP4ChildBoxAtOptions(r, start, end, target, false)
	return boxStart, boxEnd, headerSize, ok, err
}

// findMP4UdtaChildBoxAt walks udta children, tolerating QuickTime's optional
// 4-byte zero terminator (00 00 00 00) at the end of a udta container.
func findMP4UdtaChildBoxAt(r io.ReaderAt, start, end int64, target string) (boxStart, boxEnd, headerSize int64, ok, trailingNull bool, err error) {
	return findMP4ChildBoxAtOptions(r, start, end, target, true)
}

func findMP4ChildBoxAtOptions(r io.ReaderAt, start, end int64, target string, allowTrailingNull bool) (boxStart, boxEnd, headerSize int64, ok, trailingNull bool, err error) {
	for off := start; off < end; {
		if end-off < 8 {
			if allowTrailingNull && end-off == 4 {
				var tail [4]byte
				if _, err := r.ReadAt(tail[:], off); err != nil {
					return 0, 0, 0, false, false, err
				}
				if tail == [4]byte{} {
					return 0, 0, 0, false, true, nil
				}
			}
			return 0, 0, 0, false, false, errInvalidTopLevelMP4
		}
		var hdr [16]byte
		if _, err := r.ReadAt(hdr[:8], off); err != nil {
			return 0, 0, 0, false, false, err
		}
		rawSize := binary.BigEndian.Uint32(hdr[:4])
		typ := string(hdr[4:8])
		switch rawSize {
		case 0:
			boxEnd = end
			headerSize = 8
		case 1:
			if end-off < 16 {
				return 0, 0, 0, false, false, errInvalidTopLevelMP4
			}
			if _, err := r.ReadAt(hdr[8:16], off+8); err != nil {
				return 0, 0, 0, false, false, err
			}
			ext := binary.BigEndian.Uint64(hdr[8:16])
			if ext < 16 || ext > uint64(end-off) {
				return 0, 0, 0, false, false, errInvalidTopLevelMP4
			}
			boxEnd = off + int64(ext)
			headerSize = 16
		default:
			if rawSize < 8 || int64(rawSize) > end-off {
				return 0, 0, 0, false, false, errInvalidTopLevelMP4
			}
			boxEnd = off + int64(rawSize)
			headerSize = 8
		}
		if typ == target {
			return off, boxEnd, headerSize, true, false, nil
		}
		off = boxEnd
	}
	return 0, 0, 0, false, false, nil
}

// hasTopLevelMetaIloc reports whether any top-level ISO BMFF meta box carries
// an iloc (Item Location) child whose absolute file offsets would be
// invalidated by shifting non-moov top-level boxes.
func hasTopLevelMetaIloc(r io.ReaderAt, boxes []topLevelMP4Box) (bool, error) {
	for _, b := range boxes {
		if b.typ != "meta" {
			continue
		}
		end := b.start + b.size
		childStart := b.start + b.headerSize
		if childStart+4 <= end {
			var probe [4]byte
			if childStart+8 <= end {
				if _, err := r.ReadAt(probe[:], childStart+4); err != nil {
					return false, err
				}
			}
			if string(probe[:]) != "hdlr" {
				childStart += 4
			}
		}
		if childStart >= end {
			continue
		}
		_, _, _, ok, err := findMP4ChildBoxAt(r, childStart, end, "iloc")
		if err != nil {
			if errors.Is(err, errInvalidTopLevelMP4) {
				// Conservative: refuse to shift boxes around an opaque top-level meta.
				return true, nil
			}
			return false, err
		}
		if ok {
			return true, nil
		}
	}
	return false, nil
}
