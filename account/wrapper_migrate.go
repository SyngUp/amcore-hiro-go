package account

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

const (
	appleCoreDataEpochOffset = 978307200.0
	defaultCookieDomain      = ".apple.com"
)

var (
	wrapperRequiredFiles = []string{
		"ANDROID_ID",
		"STOREFRONT_ID",
		"DEV_TOKEN",
		"adi.pb",
		"IC-Info.sids",
		"mpl_db/accounts.sqlitedb",
		"mpl_db/cookies.sqlitedb",
		"mpl_db/kvs.sqlitedb",
	}

	wrapperAIDRe        = regexp.MustCompile(`^[0-9a-f]{16}$`)
	wrapperStorefrontRe = regexp.MustCompile(`^[0-9]{6}(?:-[0-9]+(?:,[0-9]+)*)?$`)
	wrapperDigitsRe     = regexp.MustCompile(`^[0-9]+$`)

	// Package-internal test hooks (never exported).
	wrapperDecodeFlow = wrapperRunFlow
	wrapperRenamePath = os.Rename
)

// WrapperData holds the validated contents read from a complete legacy wrapper
// data directory without modifying the source directory.
type WrapperData struct {
	AndroidID     string
	Storefront    string
	DSID          string
	APIToken      string
	APITokenIAT   float64
	APITokenExp   float64
	MediaToken    string
	PasswordToken string
	AccountFlags  map[string]any
	Cookies       []Cookie
	Container     []byte
	SIDS          []byte
	Warnings      []string
}

// WrapperBundle holds the converted Hiro/amcore-compatible profile, session,
// serialized JSON documents, and FairPlay SIDS blob produced from a wrapper
// directory.
type WrapperBundle struct {
	Profile      *DeviceProfile
	Session      *StoreSession
	DeviceJSON   []byte
	IdentityJSON []byte
	SessionJSON  []byte
	StoreJSON    []byte
	SIDS         []byte
	CookieCount  int
	Warnings     []string
}

// WrapperMigrateOptions configures MigrateWrapper.
type WrapperMigrateOptions struct {
	// Overwrite replaces an existing target state directory atomically.
	Overwrite bool
	// StorageCodec optionally seals device.json, session.json, and store.json.
	// When nil, plaintext JSON is written with 0600 permissions and existing
	// encrypted credential envelopes are never overwritten.
	StorageCodec StorageCodec
	// Now optionally overrides the wall clock for DEV_TOKEN expiration warnings
	// and verification checks. Defaults to time.Now().
	Now time.Time
}

// WrapperPrecheckResult summarizes the offline subscription precheck on the
// migrated session.
type WrapperPrecheckResult struct {
	State  string `json:"state"`
	Source string `json:"source"`
}

// WrapperMigrateResult is the credential-free summary returned by MigrateWrapper.
type WrapperMigrateResult struct {
	State                      string                `json:"state"`
	Verified                   bool                  `json:"verified"`
	Files                      []string              `json:"files"`
	Profile                    string                `json:"profile"`
	GUIDF2                     string                `json:"guid_f2"`
	SubscriptionStatusInferred bool                  `json:"subscription_status_inferred"`
	Precheck                   WrapperPrecheckResult `json:"precheck"`
	CookieCount                int                   `json:"cookie_count"`
	Warnings                   []string              `json:"warnings"`
}

type wrapperJWTClaims struct {
	DSID string
	IAT  float64
	EXP  float64
}

type wrapperIdentityDoc struct {
	Username  string `json:"username"`
	AndroidID string `json:"android_id"`
	GUID      string `json:"guid"`
	DeviceID  string `json:"device_id"`
}

// ReadWrapperDir reads and validates a complete legacy wrapper data directory
// without modifying the source directory. When dir is a wrapper parent
// directory rather than the data directory itself, it automatically checks
// data/ and rootfs/data/ subdirectories.
func ReadWrapperDir(dir string) (*WrapperData, error) {
	return readWrapperDirAt(dir, time.Now())
}

func resolveWrapperDataDir(root string) string {
	hasAll := func(dir string) bool {
		for _, rel := range wrapperRequiredFiles {
			if !isRegularFile(filepath.Join(dir, filepath.FromSlash(rel))) {
				return false
			}
		}
		return true
	}
	hasAny := func(dir string) bool {
		for _, rel := range wrapperRequiredFiles {
			if isRegularFile(filepath.Join(dir, filepath.FromSlash(rel))) {
				return true
			}
		}
		return false
	}
	if hasAny(root) {
		return root
	}
	candidates := []string{
		filepath.Join(root, "data"),
		filepath.Join(root, "rootfs", "data"),
	}
	for _, cand := range candidates {
		if hasAll(cand) {
			return cand
		}
	}
	for _, cand := range candidates {
		if hasAny(cand) {
			return cand
		}
	}
	return root
}

func readWrapperDirAt(dir string, now time.Time) (*WrapperData, error) {
	if now.IsZero() {
		now = time.Now()
	}
	root := resolveWrapperDataDir(expandWrapperPath(dir))

	var missing []string
	for _, rel := range wrapperRequiredFiles {
		if !isRegularFile(filepath.Join(root, filepath.FromSlash(rel))) {
			missing = append(missing, rel)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("account: incomplete wrapper data directory; missing: %s", strings.Join(missing, ", "))
	}

	mediaPath, err := findWrapperMediaTokenFile(root)
	if err != nil {
		return nil, err
	}

	aid, err := readWrapperTextFile(filepath.Join(root, "ANDROID_ID"), "ANDROID_ID")
	if err != nil {
		return nil, err
	}
	if !wrapperAIDRe.MatchString(aid) {
		return nil, errors.New("account: ANDROID_ID must contain 16 lowercase hex characters")
	}

	storefront, err := readWrapperTextFile(filepath.Join(root, "STOREFRONT_ID"), "STOREFRONT_ID")
	if err != nil {
		return nil, err
	}
	if !wrapperStorefrontRe.MatchString(storefront) {
		return nil, errors.New("account: invalid STOREFRONT_ID")
	}

	apiToken, err := readWrapperTextFile(filepath.Join(root, "DEV_TOKEN"), "DEV_TOKEN")
	if err != nil {
		return nil, err
	}
	claims, err := parseWrapperJWTClaims(apiToken)
	if err != nil {
		return nil, err
	}

	mediaToken, err := readWrapperTextFile(mediaPath, filepath.Base(mediaPath))
	if err != nil {
		return nil, err
	}

	accountsDB, err := openSQLiteReadOnly(filepath.Join(root, "mpl_db", "accounts.sqlitedb"))
	if err != nil {
		return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	accountRows, accountCols, err := accountsDB.readTableRowsWithColumns("account")
	if err != nil || !sqliteHasColumns(accountCols, "dsid", "storeFront", "accountFlags", "id", "active") {
		return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	var activeRows []map[string]any
	for _, row := range accountRows {
		v, _ := sqliteRowField(row, "active")
		if n, ok := sqliteAsInt64(v); ok && n == 1 {
			activeRows = append(activeRows, row)
		}
	}
	candidates := activeRows
	if len(candidates) == 0 {
		candidates = accountRows
	}
	if len(candidates) != 1 {
		return nil, errors.New("account: wrapper accounts must identify exactly one active account")
	}
	acctRow := candidates[0]
	rawDSID, _ := sqliteRowField(acctRow, "dsid")
	dsid, ok := wrapperFormatDSID(rawDSID)
	if !ok {
		return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	if dsid != claims.DSID {
		return nil, errors.New("account: DEV_TOKEN dsid does not match wrapper account dsid")
	}

	rawFlags, _ := sqliteRowField(acctRow, "accountFlags")
	flags, err := parseWrapperAccountFlags(rawFlags)
	if err != nil {
		return nil, err
	}

	kvsDB, err := openSQLiteReadOnly(filepath.Join(root, "mpl_db", "kvs.sqlitedb"))
	if err != nil {
		return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	kvsRows, kvsCols, err := kvsDB.readTableRowsWithColumns("value")
	if err != nil || !sqliteHasColumns(kvsCols, "key", "value") {
		return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	var xtokenRows []map[string]any
	var matchingRows []map[string]any
	wantKey := "Account.XToken:" + dsid
	for _, row := range kvsRows {
		kRaw, okK := sqliteRowField(row, "key")
		_, okV := sqliteRowField(row, "value")
		if !okK || !okV {
			return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
		}
		ks, ok := kRaw.(string)
		if !ok || !strings.HasPrefix(ks, "Account.XToken:") {
			continue
		}
		xtokenRows = append(xtokenRows, row)
		if ks == wantKey {
			matchingRows = append(matchingRows, row)
		}
	}
	if len(matchingRows) == 0 && len(xtokenRows) == 1 {
		matchingRows = xtokenRows
	}
	if len(matchingRows) != 1 {
		return nil, errors.New("account: wrapper account requires one 52-character Account.XToken password token")
	}
	rawPwd, _ := sqliteRowField(matchingRows[0], "value")
	passwordToken, ok := rawPwd.(string)
	if !ok || len(passwordToken) != 52 {
		return nil, errors.New("account: wrapper account requires one 52-character Account.XToken password token")
	}

	cookiesDB, err := openSQLiteReadOnly(filepath.Join(root, "mpl_db", "cookies.sqlitedb"))
	if err != nil {
		return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	cookieRows, cookieCols, err := cookiesDB.readTableRowsWithColumns("cookies")
	if err != nil || !sqliteHasColumns(cookieCols, "name", "value", "domain", "path", "expire_time") {
		return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	cookies := make([]Cookie, 0, len(cookieRows))
	for _, row := range cookieRows {
		nameRaw, ok1 := sqliteRowField(row, "name")
		valRaw, ok2 := sqliteRowField(row, "value")
		domRaw, ok3 := sqliteRowField(row, "domain")
		pathRaw, ok4 := sqliteRowField(row, "path")
		expRaw, ok5 := sqliteRowField(row, "expire_time")
		if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
			return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
		}
		exp, err := parseWrapperCookieExpiry(expRaw)
		if err != nil {
			return nil, err
		}
		domStr, _ := domRaw.(string)
		pathStr, _ := pathRaw.(string)
		cookies = append(cookies, Cookie{
			Name:    wrapperAnyToString(nameRaw),
			Value:   wrapperAnyToString(valRaw),
			Domain:  domStr,
			Path:    pathStr,
			Expires: exp,
		})
	}

	containerBytes, err := os.ReadFile(filepath.Join(root, "adi.pb"))
	if err != nil {
		return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	sidsBytes, err := os.ReadFile(filepath.Join(root, "IC-Info.sids"))
	if err != nil {
		return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}

	warnings := []string{}
	nowSec := float64(now.UnixNano()) / 1e9
	if claims.EXP <= nowSec {
		warnings = append(warnings, "DEV_TOKEN has expired; migrated credentials may require refresh")
	}

	return &WrapperData{
		AndroidID:     aid,
		Storefront:    storefront,
		DSID:          dsid,
		APIToken:      apiToken,
		APITokenIAT:   claims.IAT,
		APITokenExp:   claims.EXP,
		MediaToken:    mediaToken,
		PasswordToken: passwordToken,
		AccountFlags:  flags,
		Cookies:       cookies,
		Container:     containerBytes,
		SIDS:          sidsBytes,
		Warnings:      warnings,
	}, nil
}

// ConvertWrapperDir reads, authenticates, and converts a legacy wrapper data
// directory into Hiro/amcore-compatible DeviceProfile, StoreSession, JSON
// documents, and IC-Info.sids bytes without writing anything to disk.
func ConvertWrapperDir(dir string) (*WrapperBundle, error) {
	return convertWrapperDirAt(dir, time.Now())
}

func convertWrapperDirAt(dir string, now time.Time) (*WrapperBundle, error) {
	data, err := readWrapperDirAt(dir, now)
	if err != nil {
		return nil, err
	}
	return convertWrapperData(data)
}

func convertWrapperData(data *WrapperData) (*WrapperBundle, error) {
	if data == nil {
		return nil, errors.New("account: nil wrapper data")
	}
	fields, err := wrapperDecodeFlow(data.Container, data.AndroidID)
	if err != nil {
		return nil, errors.New("account: wrapper container authentication or state decoding failed")
	}
	if fields.f1 != ProfileStore {
		return nil, errors.New("account: wrapper container must contain a store profile")
	}

	aid := data.AndroidID
	guid, err := fairplay.BuildGUID(aid, "", "")
	if err != nil {
		return nil, errors.New("account: wrapper container authentication or state decoding failed")
	}
	agent := fairplay.AndroidUserAgent(aid)
	deviceID := fairplay.DeviceIDFromAndroidID(aid)
	storeGUID := fairplay.StoreGUIDFromAndroidID(aid)

	profile := &DeviceProfile{
		AndroidID:     aid,
		GUID:          guid,
		Storefront:    data.Storefront,
		StoreGUID:     storeGUID,
		DeviceID:      deviceID,
		Agent:         agent,
		PlatformName:  "store",
		LocalUserHash: "",
		RoutingInfo:   "",
		State: StateBody{
			Profile:       fields.f1,
			ProfileData:   bytes.Clone(fields.f2),
			Secondary:     bytes.Clone(fields.f3),
			EncryptedSeed: bytes.Clone(fields.f4),
			ExtraData:     bytes.Clone(fields.f5),
		},
	}
	if err := profile.State.Validate(); err != nil {
		return nil, errors.New("account: wrapper container authentication or state decoding failed")
	}

	deviceJSON, err := profile.MarshalJSON()
	if err != nil {
		return nil, err
	}
	deviceJSON = append(deviceJSON, '\n')

	identityDoc := wrapperIdentityDoc{
		Username:  "",
		AndroidID: aid,
		GUID:      guid,
		DeviceID:  deviceID,
	}
	identityJSON, err := json.MarshalIndent(identityDoc, "", "  ")
	if err != nil {
		return nil, err
	}
	identityJSON = append(identityJSON, '\n')

	normalizedCookies := normalizeWrapperCookies(data.Cookies)
	machineID := base64.StdEncoding.EncodeToString(profile.State.ProfileData)

	// The wrapper source has no subscription response. Keep the inference explicit
	// in persisted metadata (aligned with Hiro wrapper_migrate).
	subscription := map[string]any{
		"music": map[string]any{
			"status": "Enabled",
		},
	}
	sanitizedFlags := sanitizeAccountFlags(data.AccountFlags)

	sessionDoc := map[string]any{
		"dsid":               data.DSID,
		"passwordToken":      data.PasswordToken,
		"storefront":         data.Storefront,
		"cookies":            normalizedCookies,
		"userAgent":          agent,
		"guid":               guid,
		"machine_id":         machineID,
		"subscriptionStatus": subscription,
		"mediaUserToken":     data.MediaToken,
		"apiToken":           data.APIToken,
		"migration": map[string]any{
			"source":                     "wrapper",
			"subscriptionStatusInferred": true,
		},
	}
	if len(sanitizedFlags) > 0 {
		sessionDoc["accountFlags"] = sanitizedFlags
	}
	if data.APITokenExp > 0 {
		sessionDoc["apiTokenExpiresAt"] = data.APITokenExp
	}
	if data.APITokenIAT > 0 {
		sessionDoc["mediaUserTokenAcquiredAt"] = data.APITokenIAT
	}
	sessionJSON, err := json.MarshalIndent(sessionDoc, "", "  ")
	if err != nil {
		return nil, err
	}
	sessionJSON = append(sessionJSON, '\n')

	storeAcct := map[string]any{
		"dsPersonId":         data.DSID,
		"passwordToken":      data.PasswordToken,
		"subscriptionStatus": subscription,
	}
	if len(sanitizedFlags) > 0 {
		storeAcct["accountFlags"] = sanitizedFlags
	}
	storeDoc := map[string]any{
		"guid":       guid,
		"user_agent": agent,
		"machine_id": machineID,
		"storefront": data.Storefront,
		"cookies":    normalizedCookies,
		"account":    storeAcct,
	}
	storeJSON, err := json.MarshalIndent(storeDoc, "", "  ")
	if err != nil {
		return nil, err
	}
	storeJSON = append(storeJSON, '\n')

	sess, err := UnmarshalStoreSession(sessionJSON)
	if err != nil {
		return nil, err
	}

	warnings := make([]string, len(data.Warnings))
	copy(warnings, data.Warnings)

	return &WrapperBundle{
		Profile:      profile,
		Session:      sess,
		DeviceJSON:   deviceJSON,
		IdentityJSON: identityJSON,
		SessionJSON:  sessionJSON,
		StoreJSON:    storeJSON,
		SIDS:         bytes.Clone(data.SIDS),
		CookieCount:  len(data.Cookies),
		Warnings:     warnings,
	}, nil
}

// MigrateWrapper atomically publishes a verified complete Hiro/amcore state
// directory from a legacy wrapper data directory, returning a credential-free
// summary. Existing target directories are preserved on any failure and rolled
// back if atomic publish fails.
func MigrateWrapper(srcDir, dstDir string, opts WrapperMigrateOptions) (*WrapperMigrateResult, error) {
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}

	srcExpanded := expandWrapperPath(srcDir)
	dstExpanded := expandWrapperPath(dstDir)

	srcAbs, err := filepath.Abs(srcExpanded)
	if err != nil {
		return nil, fmt.Errorf("account: resolve wrapper source path: %w", err)
	}
	dstAbs, err := filepath.Abs(dstExpanded)
	if err != nil {
		return nil, fmt.Errorf("account: resolve target state path: %w", err)
	}

	// Reject symlink destination before resolving symlinks.
	dstInfo, lstatErr := os.Lstat(dstAbs)
	if lstatErr == nil && dstInfo.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("account: target state directory must not be a symbolic link")
	}

	srcResolved := resolvePathWithSymlinks(srcAbs)
	dataDir := resolveWrapperDataDir(srcResolved)
	dataResolved := resolvePathWithSymlinks(dataDir)
	dstResolved := resolvePathWithSymlinks(dstAbs)
	if pathsOverlap(srcResolved, dstResolved) || pathsOverlap(dataResolved, dstResolved) {
		return nil, errors.New("account: wrapper source and target state directories must not overlap")
	}

	if lstatErr == nil {
		if !opts.Overwrite || !dstInfo.IsDir() {
			return nil, errors.New("account: target state directory already exists; choose a new --state or use --overwrite")
		}
		if opts.StorageCodec == nil {
			if err := checkWrapperDirNilCodecOverwrite(dstAbs); err != nil {
				return nil, err
			}
		}
	} else if !errors.Is(lstatErr, os.ErrNotExist) {
		return nil, errors.New("account: could not publish migrated state directory")
	}

	bundle, err := convertWrapperDirAt(dataResolved, now)
	if err != nil {
		return nil, err
	}

	devOut, err := sealCredentialPayload(PurposeDevice, bundle.DeviceJSON, opts.StorageCodec)
	if err != nil {
		return nil, fmt.Errorf("account: seal device.json: %w", err)
	}
	sessOut, err := sealCredentialPayload(PurposeSession, bundle.SessionJSON, opts.StorageCodec)
	if err != nil {
		return nil, fmt.Errorf("account: seal session.json: %w", err)
	}
	storeOut, err := sealCredentialPayload(PurposeSession, bundle.StoreJSON, opts.StorageCodec)
	if err != nil {
		return nil, fmt.Errorf("account: seal store.json: %w", err)
	}

	parentDir := filepath.Dir(dstAbs)
	if err := os.MkdirAll(parentDir, 0o700); err != nil {
		return nil, errors.New("account: could not publish migrated state directory")
	}
	staging, err := os.MkdirTemp(parentDir, ".amcore-migrate-*")
	if err != nil {
		return nil, errors.New("account: could not publish migrated state directory")
	}
	cleanupStaging := true
	defer func() {
		if cleanupStaging {
			_ = os.RemoveAll(staging)
		}
	}()
	_ = os.Chmod(staging, 0o700)

	type stagedItem struct {
		name string
		data []byte
	}
	items := []stagedItem{
		{name: "device.json", data: devOut},
		{name: "identity.json", data: bundle.IdentityJSON},
		{name: "session.json", data: sessOut},
		{name: "store.json", data: storeOut},
		{name: "IC-Info.sids", data: bundle.SIDS},
	}
	for _, it := range items {
		if err := writePrivateFileExclusive(filepath.Join(staging, it.name), it.data, 0o600); err != nil {
			return nil, errors.New("account: could not publish migrated state directory")
		}
	}

	if err := verifyMigratedStagingDir(staging, opts.StorageCodec, now); err != nil {
		return nil, err
	}
	syncDir(staging)

	var backup string
	if st, statErr := os.Lstat(dstAbs); statErr == nil {
		if st.Mode()&os.ModeSymlink != 0 {
			return nil, errors.New("account: target state directory must not be a symbolic link")
		}
		if !opts.Overwrite || !st.IsDir() {
			return nil, errors.New("account: target state directory appeared during migration; use --overwrite")
		}
		if opts.StorageCodec == nil {
			if err := checkWrapperDirNilCodecOverwrite(dstAbs); err != nil {
				return nil, err
			}
		}
		tmpBackup, berr := os.MkdirTemp(parentDir, ".amcore-migrate-old-*")
		if berr != nil {
			return nil, errors.New("account: could not publish migrated state directory")
		}
		if rerr := os.Remove(tmpBackup); rerr != nil {
			return nil, errors.New("account: could not publish migrated state directory")
		}
		if rerr := wrapperRenamePath(dstAbs, tmpBackup); rerr != nil {
			return nil, errors.New("account: could not publish migrated state directory")
		}
		backup = tmpBackup
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return nil, errors.New("account: could not publish migrated state directory")
	}

	if err := wrapperRenamePath(staging, dstAbs); err != nil {
		if backup != "" {
			_ = wrapperRenamePath(backup, dstAbs)
		}
		return nil, errors.New("account: could not publish migrated state directory")
	}
	cleanupStaging = false
	syncDir(parentDir)
	if backup != "" {
		_ = os.RemoveAll(backup)
	}

	warnings := make([]string, len(bundle.Warnings))
	copy(warnings, bundle.Warnings)
	return &WrapperMigrateResult{
		State:                      dstAbs,
		Verified:                   true,
		Files:                      []string{"device.json", "identity.json", "session.json", "store.json", "IC-Info.sids"},
		Profile:                    "store",
		GUIDF2:                     fairplay.DefaultF2,
		SubscriptionStatusInferred: true,
		Precheck: WrapperPrecheckResult{
			State:  "active",
			Source: "session",
		},
		CookieCount: bundle.CookieCount,
		Warnings:    warnings,
	}, nil
}

func verifyMigratedStagingDir(staging string, codec StorageCodec, now time.Time) error {
	prof, err := LoadProfileWithCodec(filepath.Join(staging, "device.json"), codec)
	if err != nil {
		return errors.New("account: migrated device failed verification")
	}
	if err := prof.State.Validate(); err != nil || prof.State.Profile != ProfileStore {
		return errors.New("account: migrated device failed verification")
	}
	if !wrapperAIDRe.MatchString(prof.AndroidID) {
		return errors.New("account: migrated device failed verification")
	}
	if ok, err := fairplay.VerifyGUID(prof.GUID, prof.AndroidID); err != nil || !ok {
		return errors.New("account: migrated device failed verification")
	}
	if _, err := prof.StoreID(); err != nil {
		return errors.New("account: migrated device failed verification")
	}
	if _, err := prof.StoreDeviceID(); err != nil {
		return errors.New("account: migrated device failed verification")
	}
	if _, err := prof.OTPHeader(now.Unix()); err != nil {
		return errors.New("account: migrated device failed verification")
	}

	rawID, err := os.ReadFile(filepath.Join(staging, "identity.json"))
	if err != nil {
		return errors.New("account: migrated device failed verification")
	}
	var idDoc wrapperIdentityDoc
	if err := json.Unmarshal(rawID, &idDoc); err != nil {
		return errors.New("account: migrated device failed verification")
	}
	if idDoc.AndroidID != prof.AndroidID || idDoc.GUID != prof.GUID || idDoc.DeviceID != prof.DeviceID {
		return errors.New("account: migrated device failed verification")
	}

	sess, err := LoadStoreSessionWithCodec(filepath.Join(staging, "session.json"), codec)
	if err != nil {
		return errors.New("account: migrated session failed subscription precheck")
	}
	sub := EvaluateSubscriptionStatus(sess.Account, now, "session")
	if sub.State != "active" {
		return errors.New("account: migrated session failed subscription precheck")
	}

	storeSess, err := LoadStoreSessionWithCodec(filepath.Join(staging, "store.json"), codec)
	if err != nil || storeSess.DSID != sess.DSID || storeSess.PasswordToken != sess.PasswordToken {
		return errors.New("account: migrated store session failed verification")
	}
	return nil
}

func checkWrapperDirNilCodecOverwrite(dir string) error {
	for _, name := range []string{"device.json", "session.json", "store.json"} {
		if err := checkNilCodecOverwrite(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

func writePrivateFileExclusive(path string, data []byte, perm os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(perm); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

func expandWrapperPath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			return filepath.Join(home, p[2:])
		}
	}
	return p
}

func resolvePathWithSymlinks(absPath string) string {
	cleaned := filepath.Clean(absPath)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	// Resolve deepest existing ancestor so non-existent targets under symlinked
	// parents (e.g. /var -> /private/var) are compared consistently.
	var tail []string
	cur := cleaned
	for {
		parent := filepath.Dir(cur)
		if parent == cur {
			return cleaned
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			parts := make([]string, 0, 1+len(tail))
			parts = append(parts, resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				parts = append(parts, tail[i])
			}
			return filepath.Clean(filepath.Join(parts...))
		}
	}
}

func pathsOverlap(a, b string) bool {
	if a == b {
		return true
	}
	return isPathWithin(a, b) || isPathWithin(b, a)
}

func isPathWithin(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func isRegularFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular()
}

func findWrapperMediaTokenFile(root string) (string, error) {
	entries, err := os.ReadDir(root)
	if err != nil {
		return "", errors.New("account: wrapper data directory must contain exactly one media *_TOKEN file besides DEV_TOKEN")
	}
	var matches []string
	for _, entry := range entries {
		name := entry.Name()
		if name == "DEV_TOKEN" || !strings.HasSuffix(name, "_TOKEN") {
			continue
		}
		full := filepath.Join(root, name)
		if isRegularFile(full) {
			matches = append(matches, full)
		}
	}
	sort.Strings(matches)
	if len(matches) != 1 {
		return "", errors.New("account: wrapper data directory must contain exactly one media *_TOKEN file besides DEV_TOKEN")
	}
	return matches[0], nil
}

func readWrapperTextFile(path, displayName string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	if !utf8.Valid(raw) {
		return "", errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	val := strings.TrimSpace(string(raw))
	if val == "" {
		return "", fmt.Errorf("account: wrapper file is empty: %s", displayName)
	}
	return val, nil
}

func parseWrapperJWTClaims(token string) (wrapperJWTClaims, error) {
	errBad := errors.New("account: DEV_TOKEN must be a JWT with dsid, iat and exp claims")
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return wrapperJWTClaims{}, errBad
	}
	seg := parts[1]
	if rem := len(seg) % 4; rem != 0 {
		seg += strings.Repeat("=", 4-rem)
	}
	raw, err := base64.URLEncoding.DecodeString(seg)
	if err != nil {
		return wrapperJWTClaims{}, errBad
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil || doc == nil {
		return wrapperJWTClaims{}, errBad
	}
	dsid, ok := wrapperFormatDSID(doc["dsid"])
	if !ok || !wrapperDigitsRe.MatchString(dsid) {
		return wrapperJWTClaims{}, errBad
	}
	iat, ok := wrapperFiniteNumber(doc["iat"])
	if !ok {
		return wrapperJWTClaims{}, errBad
	}
	exp, ok := wrapperFiniteNumber(doc["exp"])
	if !ok {
		return wrapperJWTClaims{}, errBad
	}
	return wrapperJWTClaims{
		DSID: dsid,
		IAT:  iat,
		EXP:  exp,
	}, nil
}

func wrapperFormatDSID(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		if x == "" {
			return "", false
		}
		return x, true
	case json.Number:
		s := x.String()
		if s == "" {
			return "", false
		}
		return s, true
	case int64:
		return strconv.FormatInt(x, 10), true
	case int:
		return strconv.Itoa(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || math.Trunc(x) != x {
			return "", false
		}
		return strconv.FormatInt(int64(x), 10), true
	default:
		return "", false
	}
}

func wrapperFiniteNumber(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	default:
		return 0, false
	}
}

func parseWrapperAccountFlags(raw any) (map[string]any, error) {
	if raw == nil {
		return map[string]any{}, nil
	}
	s, ok := raw.(string)
	if !ok {
		return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	if s == "" {
		return map[string]any{}, nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(s), &parsed); err != nil {
		return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	obj, ok := parsed.(map[string]any)
	if !ok || obj == nil {
		return nil, errors.New("account: wrapper accountFlags must be a JSON object")
	}
	return obj, nil
}

func parseWrapperCookieExpiry(raw any) (*float64, error) {
	if raw == nil {
		return nil, nil
	}
	var seconds float64
	switch x := raw.(type) {
	case float64:
		seconds = x
	case int64:
		seconds = float64(x)
	case int:
		seconds = float64(x)
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
		}
		seconds = f
	default:
		return nil, errors.New("account: could not read wrapper data: invalid file, SQLite schema, or account metadata")
	}
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) {
		return nil, errors.New("account: invalid wrapper cookie expiry")
	}
	if seconds <= 0 {
		return nil, nil
	}
	if seconds <= 1e10 {
		seconds += appleCoreDataEpochOffset
	}
	return &seconds, nil
}

func wrapperAnyToString(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case []byte:
		return string(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	default:
		return fmt.Sprint(x)
	}
}

func normalizeWrapperCookies(cookies []Cookie) []Cookie {
	out := make([]Cookie, 0, len(cookies))
	for _, c := range cookies {
		if c.Name == "" {
			continue
		}
		dom := c.Domain
		if dom == "" {
			dom = defaultCookieDomain
		}
		p := c.Path
		if p == "" {
			p = "/"
		}
		var exp *float64
		if c.Expires != nil {
			v := *c.Expires
			exp = &v
		}
		out = append(out, Cookie{
			Name:    c.Name,
			Value:   c.Value,
			Domain:  dom,
			Path:    p,
			Expires: exp,
		})
	}
	return out
}
