package amcore

import (
	"errors"
	"time"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
	"github.com/SyngUp/amcore-hiro-go/hls"
)

const (
	// PrefetchAdamID and PrefetchKeyURI identify Apple's shared opening-segment
	// FairPlay key used for connectivity checks and opening segments.
	PrefetchAdamID = "0"
	PrefetchKeyURI = hls.PrefetchKey

	LoginStatusLoggedIn     = "logged_in"
	LoginStatusNeedsTwoStep = "needs_2fa"

	// ErrorCategorySignIn, ErrorCategorySetup, and ErrorCategoryUnavailable are
	// UI-decoupled semantic categories returned by [ErrorCategory].
	ErrorCategorySignIn      = "signIn"
	ErrorCategorySetup       = "setup"
	ErrorCategoryUnavailable = "unavailable"
)

var (
	ErrNoAccount             = errors.New("amcore: no logged-in account")
	ErrAccountNotFound       = errors.New("amcore: account not found")
	ErrAccountExists         = errors.New("amcore: account already exists")
	ErrAlreadyLoggedIn       = errors.New("amcore: account already logged in")
	ErrAccountLimit          = errors.New("amcore: account limit reached")
	ErrCredentialLocked      = account.ErrCredentialLocked
	ErrCredentialCorrupt     = account.ErrCredentialCorrupt
	ErrAuthenticationFailed  = errors.New("amcore: authentication failed")
	ErrInvalidTwoStepCode    = errors.New("amcore: invalid two-step verification code")
	ErrTwoFactorRequired     = account.ErrTwoFactorRequired
	ErrTwoFactorCodeRejected = account.ErrTwoFactorCodeRejected
	ErrLoginSessionNotFound  = errors.New("amcore: login session not found")
	ErrLoginPending          = errors.New("amcore: login already pending for this account")
	ErrLoginSessionBusy      = errors.New("amcore: login session is busy")
	ErrCredentialsUnusable   = errors.New("amcore: credentials contain invalid characters")
	ErrUnauthorized          = errors.New("amcore: unauthorized")
	ErrSessionExpired        = account.ErrSessionExpired
	ErrDeviceLimitReached    = account.ErrDeviceLimitReached
	ErrSubscriptionInactive  = account.ErrSubscriptionInactive
	ErrReauthRequired        = account.ErrReauthRequired
	ErrRegionalUnavailable   = errors.New("amcore: track unavailable in storefront")
	ErrNoHLSPlaylist         = fairplay.ErrNoHLSPlaylist
	ErrNoClassicAssets       = errors.New("amcore: subPlaybackDispatch returned no Classic assets")
)

// ErrorCategory classifies err into a UI-agnostic semantic category:
//   - "signIn": account authentication, session expiry, or 2FA action required
//   - "setup": account configuration or subscription/device-limit issue
//   - "unavailable": track or content unavailable in the selected storefront
//   - "": unclassified / transient / unknown error
func ErrorCategory(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, ErrDeviceLimitReached),
		errors.Is(err, ErrSubscriptionInactive),
		errors.Is(err, ErrCredentialsUnusable),
		errors.Is(err, ErrAccountLimit),
		errors.Is(err, ErrCredentialLocked),
		errors.Is(err, ErrCredentialCorrupt):
		return ErrorCategorySetup
	case errors.Is(err, ErrRegionalUnavailable):
		return ErrorCategoryUnavailable
	case errors.Is(err, ErrSessionExpired),
		errors.Is(err, ErrReauthRequired),
		errors.Is(err, ErrUnauthorized),
		errors.Is(err, ErrNoAccount),
		errors.Is(err, ErrAccountNotFound),
		errors.Is(err, ErrInvalidTwoStepCode),
		errors.Is(err, ErrTwoFactorRequired),
		errors.Is(err, ErrTwoFactorCodeRejected),
		errors.Is(err, ErrLoginSessionNotFound),
		errors.Is(err, ErrAuthenticationFailed):
		return ErrorCategorySignIn
	default:
		return ""
	}
}

// StorageCodec re-exports [account.StorageCodec].
type StorageCodec = account.StorageCodec

// SubscriptionStatus re-exports [account.SubscriptionStatus].
type SubscriptionStatus = account.SubscriptionStatus

// DeviceSlot re-exports [account.DeviceSlot].
type DeviceSlot = account.DeviceSlot

// DeviceSlotList re-exports [account.DeviceSlotList].
type DeviceSlotList = account.DeviceSlotList

// AccountInfo describes one stored Apple Music account managed by [Manager].
type AccountInfo struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Region  string `json:"region"`
	DSID    string `json:"dsid,omitempty"`
	Ready   bool   `json:"ready"`
	Locked  bool   `json:"locked,omitempty"`
	Default bool   `json:"default,omitempty"`
}

// AccountFiles holds standard plaintext credential payloads for single-account
// export and import across hosts.
type AccountFiles struct {
	DeviceJSON   []byte
	SessionJSON  []byte
	IdentityJSON []byte
	SIDS         []byte
}

// WrapperImportResult summarizes an account imported into [Manager] from a
// legacy wrapper data directory.
type WrapperImportResult struct {
	Account     AccountInfo `json:"account"`
	CookieCount int         `json:"cookie_count"`
	Warnings    []string    `json:"warnings"`
}

// LoginResult is returned by [Manager.StartLogin] and [Manager.SubmitTwoFactor].
type LoginResult struct {
	Status  string       `json:"status"`
	LoginID string       `json:"login_id,omitempty"`
	Account *AccountInfo `json:"account,omitempty"`
}

// Token holds a minted Apple Music media-user-token for one account.
type Token struct {
	MusicToken    string    `json:"music_token"`
	Region        string    `json:"region"`
	AccountID     string    `json:"account_id"`
	AccountName   string    `json:"account_name"`
	RefreshedAt   time.Time `json:"refreshed_at"`
	NextRefreshAt time.Time `json:"next_refresh_at"`
}

// CheckResult reports the outcome of a live FairPlay key health check.
type CheckResult struct {
	AccountID string        `json:"account_id"`
	Region    string        `json:"region"`
	Latency   time.Duration `json:"latency"`
}

// LyricsOptions selects optional lyric translation / transliteration variants.
type LyricsOptions struct {
	Language string
	Script   string
}
