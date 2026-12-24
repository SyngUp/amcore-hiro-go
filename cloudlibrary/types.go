package cloudlibrary

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
)

// Default Apple Cloud Music Library endpoints and protocol constants.
const (
	DefaultEnableURL      = "https://buy.itunes.apple.com/commerce/music/cloudLibrary/enable"
	DefaultUCGovernorBase = "https://genius-3.itunes.apple.com"
	DefaultDAAPBase       = "https://librarydaap.itunes.apple.com"

	DefaultDesktopUserAgent = "Music/1.7.2 (Macintosh; OS X 27.2.1) AppleWebKit/625.2.8.11.9 build/36 (dt:1)"
	DefaultDesktopPlatform  = "Macintosh"
	DefaultDesktopVersion   = "1.7.2.36"
	DefaultDAAPCloudVersion = "1.6/AMPLibraryAgent-1.7.2.36"
	DefaultDAAPVersion      = "3.13"
	DefaultSharingVersion   = "3.15"
	DefaultDAAPFeatures     = "587"
	DefaultLibraryName      = "SyngUp Library"
	DefaultMachineName      = "SyngUp"

	// AppleStrictMetaSize is the exact moov/udta/meta byte size (512 KiB)
	// produced by macOS Music.app prior to uploading clean M4A assets.
	AppleStrictMetaSize = 524288
)

// AudioFormat identifies the container format declared to UCGovernor and MZDaap.
type AudioFormat string

const (
	FormatM4A  AudioFormat = "m4a"
	FormatMP3  AudioFormat = "mp3"
	FormatFLAC AudioFormat = "flac"
)

// AudioCodec FourCC constants (big-endian ASCII 4CC encoded as uint32).
const (
	CodecAAC  uint32 = 0x6d703461 // 'mp4a' (1836069985)
	CodecALAC uint32 = 0x616c6163 // 'alac' (1634492771)
	CodecMP3  uint32 = 0x2e6d7033 // '.mp3' (778924083)
	CodecFLAC uint32 = 0x666c6163 // 'flac' (1718378851)
)

// DeleteMode selects Apple's kStoreDAAPBulkDeleteModeCode (ajDM) semantics for mebr.
// Zero value is intentionally invalid so callers must explicitly choose a delete mode.
type DeleteMode uint8

const (
	// DeleteEverywhere maps to wire ajDM=0 (DeleteCloudTracksEverywhere):
	// removes tracks from the cloud library unconditionally.
	DeleteEverywhere DeleteMode = iota + 1
	// DeleteHonorUserSetting maps to wire ajDM=1 (DeleteCloudTracksHonorUserSetting):
	// honors the account's cloud-library deletion preference.
	DeleteHonorUserSetting
)

// WireValue returns the big-endian u32 ajDM value for m, or ok=false if invalid.
func (m DeleteMode) WireValue() (uint32, bool) {
	switch m {
	case DeleteEverywhere:
		return 0, true
	case DeleteHonorUserSetting:
		return 1, true
	default:
		return 0, false
	}
}

var (
	// ErrNotImplemented is returned by unimplemented stub entrypoints.
	ErrNotImplemented = errors.New("cloudlibrary: not implemented")
	// ErrInvalidRequest reports missing or malformed caller inputs.
	ErrInvalidRequest = errors.New("cloudlibrary: invalid request")
	// ErrProtocolError reports unexpected HTTP, plist, or state-machine responses.
	ErrProtocolError = errors.New("cloudlibrary: protocol error")
	// ErrUploadRejected reports an explicit server-side rejection or non-zero status/error code.
	ErrUploadRejected = errors.New("cloudlibrary: upload rejected")
	// ErrDAAPError reports an MZDaap HTTP or DMAP status failure (e.g. merr or mstt != 200).
	ErrDAAPError = errors.New("cloudlibrary: daap error")
)

// ProtocolError wraps a structured Cloud Library or MZDaap protocol failure so
// callers can inspect the operation, HTTP status, and Apple status/error code
// (e.g. 4002, 4030, 4020, or DMAP mstt) via errors.As while matching sentinel
// categories (ErrUploadRejected, ErrDAAPError, ErrProtocolError) via errors.Is.
type ProtocolError struct {
	Op         string
	HTTPStatus int
	Code       int64
	Message    string
	Err        error
}

func (e *ProtocolError) Error() string {
	if e == nil {
		return "<nil>"
	}
	base := "cloudlibrary"
	if e.Op != "" {
		base += " " + e.Op
	}
	if e.HTTPStatus != 0 {
		base += fmt.Sprintf(" HTTP %d", e.HTTPStatus)
	}
	if e.Code != 0 {
		base += fmt.Sprintf(" code=%d", e.Code)
	}
	if e.Message != "" {
		base += ": " + e.Message
	}
	if e.Err != nil {
		base += " (" + e.Err.Error() + ")"
	}
	return base
}

func (e *ProtocolError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// StoreRequester abstracts the subset of *account.StoreClient used by Client.
// *account.StoreClient satisfies this interface directly.
type StoreRequester interface {
	Profile() *account.DeviceProfile
	ServerNow() time.Time
	LoadBag(ctx context.Context) (map[string]any, error)
	EnsureSAP(ctx context.Context) (*account.SAPSession, error)
	Request(ctx context.Context, session *account.StoreSession, method, rawURL string, extraHeaders map[string]string, body []byte) (int, http.Header, []byte, error)
	RequestWithOptions(ctx context.Context, session *account.StoreSession, method, rawURL string, extraHeaders map[string]string, body []byte, opts account.RequestOptions) (int, http.Header, []byte, error)
}

var _ StoreRequester = (*account.StoreClient)(nil)

// Endpoints optionally overrides default Apple Cloud Music Library base URLs.
// Empty fields fall back to bag values or package defaults.
type Endpoints struct {
	EnableURL      string
	UCGovernorBase string
	DAAPBase       string
}

// Option customizes a Client created by NewClient.
type Option func(*clientConfig)

type clientConfig struct {
	httpClient          *http.Client
	endpoints           Endpoints
	sleepFunc           func(context.Context, time.Duration) error
	clock               func() time.Time
	libraryName         string
	machineName         string
	persistentLibraryID string
	maxPollAttempts     int
	maxCourierRounds    int
}

// WithHTTPClient sets the plain *http.Client used for presigned blobstore.apple.com PUTs
// (which must not send Apple Store cookies or auth headers).
func WithHTTPClient(hc *http.Client) Option {
	return func(cfg *clientConfig) {
		cfg.httpClient = hc
	}
}

// WithEndpoints overrides default Cloud Library endpoints (primarily for testing).
func WithEndpoints(ep Endpoints) Option {
	return func(cfg *clientConfig) {
		cfg.endpoints = ep
	}
}

// WithSleepFunc overrides polling/backoff sleeps (honoring ctx cancellation by default).
func WithSleepFunc(fn func(context.Context, time.Duration) error) Option {
	return func(cfg *clientConfig) {
		cfg.sleepFunc = fn
	}
}

// WithClock overrides the wall clock used for timestamps and Date headers.
func WithClock(fn func() time.Time) Option {
	return func(cfg *clientConfig) {
		cfg.clock = fn
	}
}

// WithLibraryName sets the library-name field sent to UCGovernor/SGCourier.
func WithLibraryName(name string) Option {
	return func(cfg *clientConfig) {
		cfg.libraryName = name
	}
}

// WithMachineName sets the machine-name field sent to UCGovernor/SGCourier.
func WithMachineName(name string) Option {
	return func(cfg *clientConfig) {
		cfg.machineName = name
	}
}

// WithPersistentLibraryID pins the 16-char uppercase hex persistent-library-id.
func WithPersistentLibraryID(id string) Option {
	return func(cfg *clientConfig) {
		cfg.persistentLibraryID = id
	}
}

// WithMaxPollAttempts sets the maximum number of checkCloudUpdateStatus poll attempts.
func WithMaxPollAttempts(n int) Option {
	return func(cfg *clientConfig) {
		cfg.maxPollAttempts = n
	}
}

// WithMaxCourierRounds sets the maximum number of SGCourier request/response rounds.
func WithMaxCourierRounds(n int) Option {
	return func(cfg *clientConfig) {
		cfg.maxCourierRounds = n
	}
}

// CloudIdentity holds the account's cloud-library CUID and TroveID returned by
// POST /commerce/music/cloudLibrary/enable.
type CloudIdentity struct {
	CUID    string
	TroveID string
}

// DAAPSessionInfo reports an active MZDaap session identifier and server revision.
type DAAPSessionInfo struct {
	SessionID uint32
	Revision  uint32
}

// UploadMetadata describes track metadata declared to UCGovernor and committed via MZDaap.
type UploadMetadata struct {
	Title            string
	Artist           string
	Album            string
	AlbumArtist      string
	Genre            string
	Composer         string
	Comment          string
	Year             int
	TrackNumber      int
	TrackCount       int
	DiscNumber       int
	DiscCount        int
	DurationMS       int
	SampleRate       int
	BitRateKbps      int
	Format           AudioFormat
	AudioCodec       uint32
	AudioCodecSub    uint32
	Filename         string
	PersistentID     string
	AlbumID          int64
	Compilation      bool
	AddedAt          time.Time
	ModifiedAt       time.Time
	NormalizedVol    uint32
	GaplessHeuristic uint32
	GaplessDelay     uint32
	GaplessDrain     uint32
	GaplessDuration  uint64
}

// TranscodeRequest is supplied to UploadRequest.Transcode when SGCourier asks
// for upload-type="transcode" (e.g. for ALAC, MP3, or FLAC sources).
// Source always carries the original unmodified UploadRequest.Audio bytes.
type TranscodeRequest struct {
	UploadType  string
	TargetCodec string
	BitRateKbps int
	Source      []byte
	Metadata    UploadMetadata
}

// TranscodeFunc optionally transforms source audio when SGCourier requests transcoding.
// Returning (nil, nil) falls back to uploading Source verbatim (verified live on
// blobstore.apple.com for ALAC 16/44.1, 24/96, 24/192, MP3 320, and FLAC 24/96;
// actual client-side transcoding output has been verified against offline contract
// tests and Apple Music protocol specs).
type TranscodeFunc func(ctx context.Context, req TranscodeRequest) ([]byte, error)

// UploadRequest configures a single-track upload.
type UploadRequest struct {
	Audio    []byte
	Artwork  []byte
	Metadata UploadMetadata
	// Transcode is invoked when SGCourier returns upload-type="transcode" in prepare-track.
	// When nil (or returning nil, nil), Audio is uploaded verbatim.
	Transcode TranscodeFunc
	// StrictAppleMP4Padding rewrites M4A moov/udta/meta into macOS Music.app's
	// 512 KiB padded clean layout (stripping covr/user tags, keeping iTunSMPB,
	// adjusting stco/co64) before uploading. Only valid for FormatM4A (returns
	// ErrInvalidRequest for non-M4A formats). When combined with Transcode,
	// Transcode receives the original Audio bytes and padding is applied to the
	// final M4A payload before prepare-track/upload-track. When gapless fields
	// are zero, defaults are delay=1024, drain=0, totalPCM=DurationMS*SampleRate/1000.
	StrictAppleMP4Padding bool
}

// UploadResult reports the completed cloud library track details.
// UniversalID, MatchStatus, Available, and DAAPRevision are populated by
// refreshing MZDaap items after SGCourier reports all-work-completed=true.
type UploadResult struct {
	CloudID           uint32
	UniversalID       string
	PersistentID      string
	ServerUploadType  string
	ServerTargetCodec string
	ServerTargetBR    int
	UploadedBytes     int
	ArtworkBytes      int
	MatchStatus       uint8
	Available         uint8
	DAAPRevision      uint32
}

// TrackEdit specifies partial metadata updates for MZDaap EditTracks (mebs).
// Nil pointer fields are omitted from the encoded mlit item (Apple's MZDaap mebs
// has live-verified PATCH semantics: omitted fields retain their existing values).
type TrackEdit struct {
	CloudID     uint32
	Title       *string
	Artist      *string
	Album       *string
	AlbumArtist *string
	Genre       *string
	Composer    *string
	Comment     *string
	Year        *uint16
	TrackNumber *uint16
	TrackCount  *uint16
	DiscNumber  *uint16
	DiscCount   *uint16
	Compilation *bool
	Rating      *uint8
}

// TrackItem represents one cloud library song returned by MZDaap ListTracks.
type TrackItem struct {
	CloudID       uint32
	UniversalID   string
	Title         string
	Artist        string
	Album         string
	AlbumArtist   string
	Genre         string
	Composer      string
	Comment       string
	Year          uint16
	TrackNumber   uint16
	TrackCount    uint16
	DiscNumber    uint16
	DiscCount     uint16
	Compilation   bool
	Rating        uint8
	DurationMS    uint32
	FileSize      uint32
	Format        string
	AudioCodec    uint32
	AudioCodecSub uint32
	SampleRate    uint32
	BitRateKbps   uint16
	MatchStatus   uint8
	Available     uint8
	ArtworkToken  string
	AlbumCloudID  string
}

// TrackDelta represents the result of a full or incremental MZDaap items query.
type TrackDelta struct {
	Tracks     []TrackItem
	DeletedIDs []uint32
	Revision   uint32
	IsDelta    bool
}

// PartialUploadError reports an Upload failure that occurred after MZDaap
// committed a track metadata entry (mebs). When AudioUploaded is false, Upload
// automatically attempts DeleteTracks([CloudID], DeleteEverywhere); CleanedUp
// reports whether that cleanup succeeded and CleanupErr records any cleanup
// failure. Unwrap returns Err so callers matching sentinel errors or
// *ProtocolError continue to work unchanged.
type PartialUploadError struct {
	CloudID       uint32
	AudioUploaded bool
	CleanedUp     bool
	CleanupErr    error
	Err           error
}

func (e *PartialUploadError) Error() string {
	if e == nil {
		return "<nil>"
	}
	state := "orphan"
	switch {
	case e.AudioUploaded:
		state = "audio uploaded"
	case e.CleanedUp:
		state = "orphan cleaned up"
	case e.CleanupErr != nil:
		state = fmt.Sprintf("orphan cleanup failed: %v", e.CleanupErr)
	}
	if e.Err != nil {
		return fmt.Sprintf("cloudlibrary upload (cloud_id=%d, %s): %v", e.CloudID, state, e.Err)
	}
	return fmt.Sprintf("cloudlibrary upload (cloud_id=%d, %s)", e.CloudID, state)
}

func (e *PartialUploadError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}
