package cdnhttp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"time"
)

// CoverIPPoolOptions tunes the direct artwork connection pools. Zero values
// keep slow edges behind healthy peers for 2 minutes and winners for 10 minutes.
type CoverIPPoolOptions struct {
	SoftBadIPTTL   time.Duration
	PreferredIPTTL time.Duration
}

// NewCoverEdgeTransport opts artwork requests into per-IP keep-alives. Use
// NewEdgeTransport for shared playback clients. Opaque transports and proxies
// retain control of their own routing.
func NewCoverEdgeTransport(opts EdgeTransportOptions, pool CoverIPPoolOptions) *EdgeTransport {
	et := NewEdgeTransport(opts)
	if et.transport == nil {
		return et
	}
	if pool.SoftBadIPTTL <= 0 {
		pool.SoftBadIPTTL = 2 * time.Minute
	}
	if pool.PreferredIPTTL <= 0 {
		pool.PreferredIPTTL = 10 * time.Minute
	}
	et.cover = &coverPool{
		CoverIPPoolOptions: pool,
		preferred:          make(map[string]coverWinner),
		soft:               make(map[string]time.Time),
		entries:            make(map[coverPoolKey]*coverPoolEntry),
	}
	return et
}

const maxCoverPools = 24

// All state is protected by EdgeTransport.mu, including the generation check
// and the corresponding learning write. Never close a transport under mu.
type coverPool struct {
	CoverIPPoolOptions
	generation uint64
	preferred  map[string]coverWinner
	soft       map[string]time.Time
	entries    map[coverPoolKey]*coverPoolEntry
	tick       uint64
}

type coverWinner struct {
	ip    string
	until time.Time
}

type coverOrigin struct {
	scheme, host, port string
	generation         uint64
}

type coverPoolKey struct {
	coverOrigin
	ip string
}

type coverPoolEntry struct {
	tr   *http.Transport
	used uint64
}

// A race and its fresh retry share this immutable snapshot. Only the race
// coordinator assigns indexes, so simultaneous dials cannot choose the same IP.
type coverRoute struct {
	coverOrigin
	ips []string
}

func (p *coverPool) reset() []*http.Transport {
	if p == nil {
		return nil
	}
	p.generation++
	clear(p.preferred)
	clear(p.soft)
	return p.remove("", "")
}

func (p *coverPool) remove(host, ip string) []*http.Transport {
	if p == nil {
		return nil
	}
	if p.preferred[host].ip == ip {
		delete(p.preferred, host)
	}
	var retired []*http.Transport
	for k, e := range p.entries {
		if host == "" || (k.host == host && k.ip == ip) {
			delete(p.entries, k)
			retired = append(retired, e.tr)
		}
	}
	return retired
}

func closeCoverPools(retired []*http.Transport) {
	for _, tr := range retired {
		tr.CloseIdleConnections()
	}
}

var errCoverRouteChanged = errors.New("cdnhttp: cover routing changed")

func (et *EdgeTransport) allHardBadCoverRoute(route *coverRoute) bool {
	if et == nil || route == nil || len(route.ips) == 0 {
		return false
	}
	now := et.now()
	et.mu.Lock()
	defer et.mu.Unlock()
	for _, ip := range route.ips {
		if !now.Before(et.badIPs[badIPKey(route.host, ip)]) {
			return false
		}
	}
	return true
}

func (et *EdgeTransport) coverRoute(ctx context.Context, origin coverOrigin) (*coverRoute, error) {
	et.mu.Lock()
	pinned := et.lastPinnedIPs
	now := et.now()
	pinnedAllBad := len(pinned) > 0
	for _, addr := range pinned {
		if !now.Before(et.badIPs[badIPKey(origin.host, addr.String())]) {
			pinnedAllBad = false
			break
		}
	}
	et.mu.Unlock()
	var ips []netip.Addr
	if ip, err := netip.ParseAddr(origin.host); err == nil {
		ips = []netip.Addr{ip.Unmap()}
	} else if len(pinned) > 0 && et.isPinnedHost(origin.host) && !pinnedAllBad {
		ips = pinned
	} else {
		addrs, err := et.lookupIPAddr(ctx, origin.host)
		if err != nil {
			if len(pinned) > 0 && et.isPinnedHost(origin.host) {
				ips = pinned
			} else {
				return nil, err
			}
		} else {
			seen := make(map[netip.Addr]bool, len(addrs)+len(pinned))
			for _, a := range addrs {
				ip, ok := netip.AddrFromSlice(a.IP)
				ip = ip.Unmap()
				if !ok || a.Zone != "" || ip.IsUnspecified() || seen[ip] {
					continue
				}
				seen[ip] = true
				ips = append(ips, ip)
			}
			if len(pinned) > 0 && et.isPinnedHost(origin.host) {
				for _, p := range pinned {
					p = p.Unmap()
					if !seen[p] {
						seen[p] = true
						ips = append(ips, p)
					}
				}
			}
		}
	}
	et.mu.Lock()
	defer et.mu.Unlock()
	p := et.cover
	if origin.generation != p.generation {
		return nil, errCoverRouteChanged
	}
	if len(ips) == 0 {
		delete(p.preferred, origin.host)
		return nil, &net.DNSError{Err: "no usable address", Name: origin.host, IsNotFound: true}
	}
	now = et.now()
	winner := p.preferred[origin.host]
	var healthy, soft, hard []string
	var preferred string
	for _, addr := range ips {
		ip := addr.String()
		key := badIPKey(origin.host, ip)
		switch {
		case now.Before(et.badIPs[key]):
			hard = append(hard, ip)
		case now.Before(p.soft[key]):
			soft = append(soft, ip)
		case ip == winner.ip && now.Before(winner.until):
			preferred = ip
		default:
			healthy = append(healthy, ip)
		}
	}
	if preferred == "" {
		delete(p.preferred, origin.host)
	} else {
		healthy = append([]string{preferred}, healthy...)
	}
	// Keep a healthy alternate address family within reach of the first hedge.
	if len(healthy) > 2 {
		first := netip.MustParseAddr(healthy[0])
		for i, ip := range healthy[1:] {
			if netip.MustParseAddr(ip).Is4() != first.Is4() {
				copy(healthy[2:i+2], healthy[1:i+1])
				healthy[1] = ip
				break
			}
		}
	}
	slices.SortStableFunc(soft, func(a, b string) int {
		return p.soft[badIPKey(origin.host, a)].Compare(p.soft[badIPKey(origin.host, b)])
	})
	ordered := append(healthy, soft...)
	if len(ordered) == 0 {
		ordered = hard
	}
	return &coverRoute{origin, ordered}, nil
}

func (et *EdgeTransport) coverTransport(key coverPoolKey, fresh bool) (*http.Transport, error) {
	et.mu.Lock()
	p := et.cover
	if key.generation != p.generation {
		et.mu.Unlock()
		return nil, errCoverRouteChanged
	}
	p.tick++
	var retired *http.Transport
	if e := p.entries[key]; e != nil {
		if !fresh {
			e.used = p.tick
			et.mu.Unlock()
			return e.tr, nil
		}
		retired = e.tr
		delete(p.entries, key)
	}
	if len(p.entries) >= maxCoverPools {
		var oldest coverPoolKey
		for k, e := range p.entries {
			if p.entries[oldest] == nil || e.used < p.entries[oldest].used {
				oldest = k
				retired = e.tr
			}
		}
		delete(p.entries, oldest)
	}
	tr := et.transport.Clone()
	tr.Proxy = nil
	tr.DisableKeepAlives = false
	et.attachSessionCacheLocked(tr)
	target := net.JoinHostPort(key.ip, key.port)
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		if a := coverAttemptFrom(ctx); a != nil {
			a.dialStarted()
		}
		return et.baseDial(ctx, network, target)
	}
	p.entries[key] = &coverPoolEntry{tr, p.tick}
	et.mu.Unlock()
	if retired != nil {
		retired.CloseIdleConnections()
	}
	return tr, nil
}

// Preserve the original URL, Host and TLS settings. Only the TCP destination
// changes. A redirect to another origin must never inherit a fixed destination.
func (et *EdgeTransport) roundTripCover(req *http.Request, gen uint64, a *coverAttempt) (*http.Response, error) {
	origin := coverOrigin{req.URL.Scheme, canonicalHost(req.URL.Hostname()), req.URL.Port(), gen}
	if origin.port == "" {
		origin.port = "80"
		if origin.scheme == "https" {
			origin.port = "443"
		}
	}
	route, index, fresh := a.selection()
	if route != nil && route.generation != gen {
		return nil, errCoverRouteChanged
	}
	if route != nil && route.coverOrigin != origin {
		// A different host may have a different DNS and proxy policy. Do
		// not attribute its response to the original candidate or race it.
		a.disableRouting()
		a = nil
		route = nil
	}
	if route == nil {
		var err error
		route, err = et.coverRoute(req.Context(), origin)
		if err != nil {
			return nil, err
		}
		index = 0
	}
	ip := route.ips[index]
	a.selected(route, ip)
	tr, err := et.coverTransport(coverPoolKey{origin, ip}, fresh)
	if err != nil {
		return nil, err
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		if !isCallerCanceled(req.Context()) && !a.waitingHeaders() {
			et.markBadIP(origin.host, ip, route)
		}
		return nil, err
	}
	degraded := isEdgeDegradedStatus(resp.StatusCode)
	if degraded {
		et.markBadIP(origin.host, ip, route)
	}
	if resp.Body != nil {
		resp.Body = &WatchingBody{
			ReadCloser: resp.Body, et: et, host: origin.host, peerIP: ip,
			reqCtx: req.Context(), degraded: degraded, route: route,
		}
	}
	return resp, nil
}

func (et *EdgeTransport) learnCover(route *coverRoute, winner string, slow []string) []string {
	et.mu.Lock()
	p := et.cover
	if route.generation != p.generation {
		et.mu.Unlock()
		return nil
	}
	now := et.now()
	var retired []*http.Transport
	var demoted []string
	for _, ip := range slow {
		key := badIPKey(route.host, ip)
		if ip == winner || now.Before(et.badIPs[key]) || now.Before(p.soft[key]) {
			continue
		}
		if len(p.soft) >= maxTrackedBadIPs {
			clear(p.soft)
		}
		p.soft[key] = now.Add(p.SoftBadIPTTL)
		retired = append(retired, p.remove(route.host, ip)...)
		demoted = append(demoted, ip)
	}
	key := badIPKey(route.host, winner)
	if !now.Before(et.badIPs[key]) && !now.Before(p.soft[key]) {
		if len(p.preferred) >= maxTrackedBadIPs {
			clear(p.preferred)
		}
		p.preferred[route.host] = coverWinner{winner, now.Add(p.PreferredIPTTL)}
	}
	et.mu.Unlock()
	closeCoverPools(retired)
	return demoted
}
