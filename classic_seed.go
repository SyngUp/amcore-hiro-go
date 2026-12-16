package amcore

import (
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/SyngUp/amcore-hiro-go/account"
	"github.com/SyngUp/amcore-hiro-go/classic"
	"github.com/SyngUp/amcore-hiro-go/fairplay"
)

func loadClassicSeedContext(stateDir string, profile *account.DeviceProfile, override *classic.ClassicSeedContext) *classic.ClassicSeedContext {
	if override != nil {
		return override
	}
	var opts classic.SeedContextOptions
	if stateDir != "" {
		if seed, err := classic.ReadMediaD80File(filepath.Join(stateDir, "media_d80.bin")); err == nil {
			opts.FallbackSeed = seed
		} else if !os.IsNotExist(err) {
			slog.Warn("classic: ignoring invalid media_d80.bin", "error", err)
		}
	}
	if opts.FallbackSeed == nil {
		if seed, _, err := classic.ReadMediaD80Env(); err == nil && seed != nil {
			opts.FallbackSeed = seed
		} else if err != nil {
			slog.Warn("classic: ignoring invalid HIRO_MEDIA_D80 env override", "error", err)
		}
	}
	if stateDir != "" && profile != nil && profile.AndroidID != "" {
		if raw, err := os.ReadFile(filepath.Join(stateDir, "IC-Info.sids")); err == nil {
			if len(profile.State.ProfileData) == 60 {
				opts.AccountMaterial = &classic.AccountMaterial{
					SIDS:      raw,
					AndroidID: profile.AndroidID,
					Mid60:     profile.State.ProfileData,
				}
			}
		} else if !os.IsNotExist(err) {
			slog.Warn("classic: ignoring account seed inputs", "error", err)
		}
	}
	ctx, err := classic.NewClassicSeedContext(opts)
	if err == nil {
		return ctx
	}
	slog.Warn("classic: ignoring account seed inputs", "error", err)
	if fallback, fallbackErr := classic.NewClassicSeedContext(classic.SeedContextOptions{FallbackSeed: opts.FallbackSeed}); fallbackErr == nil {
		return fallback
	}
	return &classic.ClassicSeedContext{}
}

func (c *Client) bindClassicSeedFromSubKeyBag(bag, pkt []byte) bool {
	if c == nil || c.classicSeed == nil || bag == nil || pkt == nil {
		return false
	}
	if c.classicSeed.HasAccountMaterial() {
		return false
	}
	dsid, err := strconv.ParseUint(strings.TrimSpace(c.session.DSID), 10, 64)
	if err != nil {
		return false
	}
	guid := c.EffectiveGUID()
	mid18, err := fairplay.MachineID18FromGUID(guid)
	if err != nil {
		return false
	}
	dec, err := fairplay.DecryptSBSync(pkt, dsid, mid18)
	if err != nil || !dec.MACOK {
		slog.Warn("classic: ignoring subKeyBag from sbsync with invalid MAC")
		return false
	}
	profile := c.store.Profile()
	if profile == nil || len(profile.State.ProfileData) != 60 {
		return false
	}
	bound, err := c.classicSeed.BindSubKeyBag(bag, dec.Plaintext, dsid, mid18, profile.AndroidID, profile.State.ProfileData)
	if err != nil {
		slog.Warn("classic: ignoring subKeyBag account fields", "error", err)
		return false
	}
	if bound {
		slog.Info("classic: imported account fields from subKeyBag")
	}
	return bound
}
