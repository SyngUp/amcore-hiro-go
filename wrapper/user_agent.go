package wrapper

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
)

const wrapperModulePath = "github.com/SyngUp/amcore-hiro-go"

var (
	defaultUAOnce sync.Once
	defaultUAVal  string
)

// DefaultUserAgent returns the fallback HTTP User-Agent sent by [Client] and
// [RedeemConnectTicket] when the caller does not supply a custom User-Agent.
func DefaultUserAgent() string {
	defaultUAOnce.Do(func() {
		bi, _ := debug.ReadBuildInfo()
		defaultUAVal = formatDefaultUserAgent(bi, runtime.GOOS, runtime.GOARCH, runtime.Version())
	})
	return defaultUAVal
}

func formatDefaultUserAgent(bi *debug.BuildInfo, goos, goarch, goVersion string) string {
	ver := "dev"
	if bi != nil {
		if v := moduleVersion(bi, wrapperModulePath); v != "" {
			ver = normalizeProductVersion(v)
		}
	}
	parts := make([]string, 0, 2)
	if platform := formatPlatformToken(goos, goarch); platform != "" {
		parts = append(parts, platform)
	}
	if gv := sanitizeUserAgent(goVersion); gv != "" {
		parts = append(parts, gv)
	}
	if len(parts) == 0 {
		return "amcore-hiro-go/" + ver
	}
	return fmt.Sprintf("amcore-hiro-go/%s (%s)", ver, strings.Join(parts, "; "))
}

func moduleVersion(bi *debug.BuildInfo, path string) string {
	if bi == nil {
		return ""
	}
	if bi.Main.Path == path {
		if v := cleanModuleVersion(bi.Main.Version); v != "" {
			return v
		}
	}
	for _, dep := range bi.Deps {
		if dep == nil || dep.Path != path {
			continue
		}
		if dep.Replace != nil {
			if v := cleanModuleVersion(dep.Replace.Version); v != "" {
				return v
			}
		}
		if v := cleanModuleVersion(dep.Version); v != "" {
			return v
		}
	}
	return ""
}

func cleanModuleVersion(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || v == "(devel)" {
		return ""
	}
	return v
}

func normalizeProductVersion(v string) string {
	v = sanitizeUserAgent(v)
	if len(v) >= 2 && (v[0] == 'v' || v[0] == 'V') && v[1] >= '0' && v[1] <= '9' {
		return v[1:]
	}
	if v == "" {
		return "dev"
	}
	return v
}

func formatPlatformToken(goos, goarch string) string {
	goos = sanitizeUserAgent(goos)
	goarch = sanitizeUserAgent(goarch)
	switch {
	case goos != "" && goarch != "":
		return goos + "/" + goarch
	case goos != "":
		return goos
	case goarch != "":
		return goarch
	default:
		return ""
	}
}

// sanitizeUserAgent normalizes a caller-supplied User-Agent into a safe single-line
// printable ASCII header value. Any CR/LF line break truncates the value so
// header injection is impossible.
func sanitizeUserAgent(raw string) string {
	if idx := strings.IndexAny(raw, "\r\n"); idx >= 0 {
		raw = raw[:idx]
	}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(raw))
	prevSpace := false
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == ' ' || c == '\t' {
			if b.Len() > 0 && !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		if c < 0x21 || c > 0x7e {
			continue
		}
		b.WriteByte(c)
		prevSpace = false
	}
	return strings.TrimSpace(b.String())
}
