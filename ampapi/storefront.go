package ampapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
)

// StorefrontInfo holds metadata returned by /v1/storefronts/{id}.
type StorefrontInfo struct {
	ID                    string
	Name                  string
	DefaultLanguageTag    string
	SupportedLanguageTags []string
}

// ValidStorefront reports whether sf has the canonical two-lowercase-letter
// Apple Music storefront shape (e.g. "us", "jp", "cn").
func ValidStorefront(sf string) bool {
	return storefrontPattern.MatchString(sf)
}

// Storefront fetches and caches Apple Music storefront metadata from the public
// /v1/storefronts/{id} endpoint, coalescing concurrent misses with a
// waiter-isolated FlightGroup.
func (c *Client) Storefront(ctx context.Context, id string) (StorefrontInfo, error) {
	sf := strings.ToLower(strings.TrimSpace(id))
	if !ValidStorefront(sf) {
		return StorefrontInfo{}, fmt.Errorf("ampapi: invalid storefront %q", id)
	}
	c.accountMu.RLock()
	cached, ok := c.storefronts[sf]
	flight := c.storefrontFlight
	c.accountMu.RUnlock()
	if ok && cached.ID != "" {
		return cloneStorefrontInfo(cached), nil
	}
	if flight == nil {
		c.accountMu.Lock()
		if c.storefrontFlight == nil {
			c.storefrontFlight = NewFlightGroup[string, StorefrontInfo]()
		}
		flight = c.storefrontFlight
		c.accountMu.Unlock()
	}

	info, err := flight.Do(ctx, sf, func(fetchCtx context.Context) (StorefrontInfo, error) {
		c.accountMu.RLock()
		existing, ok := c.storefronts[sf]
		c.accountMu.RUnlock()
		if ok && existing.ID != "" {
			return existing, nil
		}
		var out struct {
			Data []struct {
				ID         string `json:"id"`
				Attributes struct {
					Name                  string   `json:"name"`
					DefaultLanguageTag    string   `json:"defaultLanguageTag"`
					SupportedLanguageTags []string `json:"supportedLanguageTags"`
				} `json:"attributes"`
			} `json:"data"`
		}
		if err := c.DoJSON(fetchCtx, RequestOptions{
			Method:    http.MethodGet,
			PathOrURL: "/v1/storefronts/" + sf,
		}, &out); err != nil {
			return StorefrontInfo{}, fmt.Errorf("read storefront %s: %w", sf, err)
		}
		if len(out.Data) == 0 {
			return StorefrontInfo{}, &RequestError{StatusCode: http.StatusNotFound, Path: "/v1/storefronts/" + sf}
		}
		d := out.Data[0]
		res := StorefrontInfo{
			ID:                    strings.ToLower(strings.TrimSpace(firstNonEmpty(d.ID, sf))),
			Name:                  strings.TrimSpace(d.Attributes.Name),
			DefaultLanguageTag:    strings.TrimSpace(d.Attributes.DefaultLanguageTag),
			SupportedLanguageTags: slices.Clone(d.Attributes.SupportedLanguageTags),
		}
		c.accountMu.Lock()
		if c.storefronts == nil {
			c.storefronts = make(map[string]StorefrontInfo)
		}
		c.storefronts[sf] = res
		if res.DefaultLanguageTag != "" {
			if c.storefrontLangs == nil {
				c.storefrontLangs = make(map[string]string)
			}
			c.storefrontLangs[sf] = res.DefaultLanguageTag
		}
		c.accountMu.Unlock()
		return res, nil
	})
	if err != nil {
		return StorefrontInfo{}, err
	}
	return cloneStorefrontInfo(info), nil
}

func cloneStorefrontInfo(in StorefrontInfo) StorefrontInfo {
	in.SupportedLanguageTags = slices.Clone(in.SupportedLanguageTags)
	return in
}

// StorefrontDefaultLanguage returns Apple Music's defaultLanguageTag for
// storefront (for example "zh-Hans-CN" for "cn" or "ja" for "jp"), coalesced
// and cached for the lifetime of the client.
func (c *Client) StorefrontDefaultLanguage(ctx context.Context, id string) (string, error) {
	sf := strings.ToLower(strings.TrimSpace(id))
	if !ValidStorefront(sf) {
		return "", fmt.Errorf("ampapi: invalid storefront %q", id)
	}
	if cached := c.cachedStorefrontLanguage(sf); cached != "" {
		return cached, nil
	}
	info, err := c.Storefront(ctx, sf)
	if err != nil {
		return "", err
	}
	if info.DefaultLanguageTag == "" {
		return "", fmt.Errorf("read storefront %s default language: Apple returned none", sf)
	}
	return info.DefaultLanguageTag, nil
}

// ResolveLanguage picks the best BCP-47 language tag supported by info for
// preferred: exact (case-insensitive) match -> prefix / parent subtag match ->
// info.DefaultLanguageTag.
func ResolveLanguage(preferred string, info StorefrontInfo) string {
	pref := strings.TrimSpace(strings.ReplaceAll(preferred, "_", "-"))
	if pref == "" {
		return info.DefaultLanguageTag
	}
	candidates := make([]string, 0, len(info.SupportedLanguageTags)+1)
	if info.DefaultLanguageTag != "" {
		candidates = append(candidates, info.DefaultLanguageTag)
	}
	for _, tag := range info.SupportedLanguageTags {
		tag = strings.TrimSpace(tag)
		if tag != "" && !slices.Contains(candidates, tag) {
			candidates = append(candidates, tag)
		}
	}
	if len(candidates) == 0 {
		return info.DefaultLanguageTag
	}

	// 1. Exact case-insensitive match.
	for _, tag := range candidates {
		if strings.EqualFold(tag, pref) {
			return tag
		}
	}

	// Map common Simplified/Traditional Chinese shorthands to Apple's script tags.
	lowerPref := strings.ToLower(pref)
	aliasTargets := []string{pref}
	switch lowerPref {
	case "zh", "zh-cn", "zh-sg", "zh-hans":
		aliasTargets = []string{"zh-Hans-CN", "zh-Hans", pref}
	case "zh-tw", "zh-hk", "zh-mo", "zh-hant":
		aliasTargets = []string{"zh-Hant-TW", "zh-Hant-HK", "zh-Hant", pref}
	}
	for _, target := range aliasTargets {
		for _, tag := range candidates {
			if strings.EqualFold(tag, target) {
				return tag
			}
		}
	}

	// 2. Prefix match (tag starts with target or target + "-"), preferring
	// DefaultLanguageTag (candidates[0]) when it matches.
	for _, target := range aliasTargets {
		if match := matchLanguagePrefix(target, candidates); match != "" {
			return match
		}
	}

	// 3. Progressive parent subtag fallback (e.g. "en-GB" -> "en", "zh-Hans-SG" -> "zh-Hans" -> "zh").
	cur := pref
	for {
		idx := strings.LastIndex(cur, "-")
		if idx <= 0 {
			break
		}
		cur = cur[:idx]
		if match := matchLanguagePrefix(cur, candidates); match != "" {
			return match
		}
	}

	// 4. Storefront default fallback.
	return info.DefaultLanguageTag
}

func matchLanguagePrefix(prefix string, candidates []string) string {
	lp := strings.ToLower(prefix)
	lpDash := lp + "-"
	for _, tag := range candidates {
		lt := strings.ToLower(tag)
		if lt == lp || strings.HasPrefix(lt, lpDash) {
			return tag
		}
	}
	return ""
}

// UserProfile describes the Apple Music user behind a media-user-token.
// ID is populated exclusively from /v1/me/social-profile (SocialID) rather
// than /v1/me/account's constant placeholder ID so multi-account identity
// checks never collide.
type UserProfile struct {
	ID                 string
	SocialID           string
	Name               string
	Handle             string
	AvatarURL          string
	SubscriptionActive bool
}

// UserProfile fetches the signed-in user's social profile and account
// subscription metadata in parallel (/v1/me/social-profile and
// /v1/me/account?meta=subscription). Accounts without a public social profile
// still succeed with AvatarURL and SubscriptionActive from /v1/me/account.
func (c *Client) UserProfile(ctx context.Context, mediaUserToken string) (UserProfile, error) {
	if strings.TrimSpace(mediaUserToken) == "" {
		return UserProfile{}, NonRetryableError("ampapi: UserProfile requires a media-user-token")
	}
	var (
		wg         sync.WaitGroup
		socialDoc  Document
		accountDoc Document
		socialErr  error
		accountErr error
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		socialErr = c.DoJSON(ctx, RequestOptions{
			Method:         http.MethodGet,
			PathOrURL:      "/v1/me/social-profile",
			MediaUserToken: mediaUserToken,
		}, &socialDoc)
	}()
	go func() {
		defer wg.Done()
		accountErr = c.DoJSON(ctx, RequestOptions{
			Method:         http.MethodGet,
			PathOrURL:      "/v1/me/account",
			Query:          url.Values{"meta": {"subscription"}},
			MediaUserToken: mediaUserToken,
		}, &accountDoc)
	}()
	wg.Wait()

	if socialErr != nil && accountErr != nil {
		if IsUserTokenRejected(accountErr) {
			return UserProfile{}, accountErr
		}
		if IsUserTokenRejected(socialErr) {
			return UserProfile{}, socialErr
		}
		return UserProfile{}, errors.Join(socialErr, accountErr)
	}

	var profile UserProfile
	var avatar string
	if socialErr == nil && len(socialDoc.Data) > 0 && socialDoc.Data[0] != nil {
		r := socialDoc.Resolve(socialDoc.Data[0])
		if r == nil {
			r = socialDoc.Data[0]
		}
		a := r.Attrs()
		profile.ID = r.ID
		profile.SocialID = r.ID
		profile.Name = strings.TrimSpace(a.Name)
		profile.Handle = strings.TrimSpace(a.Handle)
		if a.Artwork != nil && a.Artwork.URL != "" {
			avatar = a.Artwork.URL
		}
	}
	if accountErr == nil {
		if accountDoc.Meta != nil && accountDoc.Meta.Subscription != nil {
			profile.SubscriptionActive = accountDoc.Meta.Subscription.Active
		}
		if avatar == "" && len(accountDoc.Data) > 0 && accountDoc.Data[0] != nil {
			r := accountDoc.Resolve(accountDoc.Data[0])
			if r == nil {
				r = accountDoc.Data[0]
			}
			if a := r.Attrs(); a.AvatarArtwork != nil && a.AvatarArtwork.URL != "" {
				avatar = a.AvatarArtwork.URL
			}
		}
	}
	if avatar != "" {
		avatar = strings.Replace(avatar, "{size}x{size}", "300x300", 1)
		profile.AvatarURL = avatar
	}
	return profile, nil
}
