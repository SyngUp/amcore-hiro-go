package wrapper

import (
	"math"
	"strings"

	"golang.org/x/time/rate"
)

const (
	// unboundedConcurrency is used for totalLimit when the remote wrapper does
	// not advertise data.limits.maxConcurrency, preserving legacy per-lane bounds.
	unboundedConcurrency = 1 << 20
	// defaultIdleConnHeadroom keeps ample keep-alive connections open for high-
	// concurrency relays (e.g. sponsor 16 / unlimited tiers) without mutating
	// http.Transport fields concurrently while requests are in flight.
	defaultIdleConnHeadroom = 32
)

// Limits describes server-declared caller concurrency and rate ceilings
// advertised by GET /status (data.limits) and POST /connect/redeem.
type Limits struct {
	MaxConcurrency        int     `json:"maxConcurrency,omitempty"`
	MaxRequestsPerSecond  float64 `json:"maxRequestsPerSecond,omitempty"`
	MaxRequestsPerMinute  int     `json:"maxRequestsPerMinute,omitempty"`
	EdgeRequestsPerSecond float64 `json:"edgeRequestsPerSecond,omitempty"`
	Tier                  string  `json:"tier,omitempty"`
}

// Clone returns a copy of l, or nil when l is nil.
func (l *Limits) Clone() *Limits {
	if l == nil {
		return nil
	}
	cp := *l
	return &cp
}

// Equal reports whether l and other carry identical limit values.
func (l *Limits) Equal(other *Limits) bool {
	if l == nil || other == nil {
		return l == nil && other == nil
	}
	return *l == *other
}

func sanitizeRPS(rps float64) float64 {
	if math.IsNaN(rps) || math.IsInf(rps, 0) || rps <= 0 {
		return 0
	}
	return rps
}

func normalizeLimits(raw *Limits) *Limits {
	if raw == nil {
		return nil
	}
	out := Limits{
		MaxRequestsPerSecond:  sanitizeRPS(raw.MaxRequestsPerSecond),
		EdgeRequestsPerSecond: sanitizeRPS(raw.EdgeRequestsPerSecond),
		Tier:                  strings.TrimSpace(raw.Tier),
	}
	if raw.MaxConcurrency > 0 {
		out.MaxConcurrency = raw.MaxConcurrency
	}
	if raw.MaxRequestsPerMinute > 0 {
		out.MaxRequestsPerMinute = raw.MaxRequestsPerMinute
	}
	if out == (Limits{}) {
		return nil
	}
	return &out
}

func effectiveRateLimit(userRPS, serverMaxRPS float64) float64 {
	userRPS = sanitizeRPS(userRPS)
	serverMaxRPS = sanitizeRPS(serverMaxRPS)
	if serverMaxRPS > 0 {
		if userRPS > 0 && userRPS < serverMaxRPS {
			return userRPS
		}
		return serverMaxRPS
	}
	return userRPS
}

// Limits returns the last server-declared limits observed from GET /status,
// or nil when the remote backend did not advertise data.limits.
func (c *Client) Limits() *Limits {
	if c == nil {
		return nil
	}
	c.limitsMu.RLock()
	defer c.limitsMu.RUnlock()
	return c.limits.Clone()
}

// ConfiguredRateLimit returns the caller's locally configured requests-per-second
// limit (0 when unlimited), before any server data.limits.maxRequestsPerSecond cap.
func (c *Client) ConfiguredRateLimit() float64 {
	if c == nil {
		return 0
	}
	c.rateMu.Lock()
	rps := c.userRateRPS
	c.rateMu.Unlock()
	return rps
}

// MaxConcurrency returns the active server-declared hard concurrency ceiling,
// or 0 when legacy per-lane defaults are in effect.
func (c *Client) MaxConcurrency() int {
	if c == nil {
		return 0
	}
	c.limitsMu.RLock()
	n := c.serverMaxConcurrency
	c.limitsMu.RUnlock()
	return n
}

func (c *Client) recomputeRateLimiterLocked() {
	eff := effectiveRateLimit(c.userRateRPS, c.serverMaxRPS)
	if eff <= 0 {
		c.limiter = nil
		c.effectiveRPS = 0
	} else if c.limiter == nil {
		c.limiter = rate.NewLimiter(rate.Limit(eff), 1)
		c.effectiveRPS = eff
	} else {
		c.limiter.SetLimit(rate.Limit(eff))
		c.effectiveRPS = eff
	}
	if c.rateWake != nil {
		close(c.rateWake)
		c.rateWake = make(chan struct{})
	}
}

func (c *Client) applyStatusLimits(seq uint64, raw *Limits) *Limits {
	lim := normalizeLimits(raw)

	c.limitsMu.Lock()
	if seq < c.lastLimitsSeq {
		existing := c.limits.Clone()
		c.limitsMu.Unlock()
		return existing
	}
	c.lastLimitsSeq = seq
	c.limits = lim.Clone()

	var maxConc int
	var serverRPS float64
	if lim != nil {
		maxConc = lim.MaxConcurrency
		serverRPS = lim.MaxRequestsPerSecond
	}
	c.serverMaxConcurrency = maxConc
	if maxConc > 0 {
		c.totalLimit.SetLimit(maxConc)
		c.playbackLimit.SetLimit(maxConc)
		c.dataLimit.SetLimit(maxConc)
		manifestCap := 1
		if maxConc >= 2 {
			manifestCap = max(1, maxConc/2)
		}
		c.manifestLimit.SetLimit(manifestCap)
	} else {
		c.totalLimit.SetLimit(unboundedConcurrency)
		c.playbackLimit.SetLimit(DefaultPlaybackLimit)
		baseData := c.baseDataLimit
		if baseData <= 0 {
			baseData = DefaultDataLimit
		}
		c.dataLimit.SetLimit(baseData)
		c.manifestLimit.SetLimit(DefaultManifestLimit)
	}
	c.limitsMu.Unlock()

	c.rateMu.Lock()
	c.serverMaxRPS = sanitizeRPS(serverRPS)
	c.recomputeRateLimiterLocked()
	c.rateMu.Unlock()

	return lim.Clone()
}
