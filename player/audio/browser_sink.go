package audio

import "strings"

// isWebKitBrowser reports whether a browser runs WebKit (macOS Safari, iPadOS
// Safari, iOS Safari, WKWebView, and iOS third-party browsers). Non-WebKit
// engines (Chromium/Blink, Gecko) return false so they keep direct
// AudioContext.destination routing and AudioContext.setSinkId output selection.
func isWebKitBrowser(vendor, userAgent string) bool {
	if vendor == "Apple Computer, Inc." {
		return true
	}
	return strings.Contains(userAgent, "AppleWebKit/") &&
		!strings.Contains(userAgent, "Chrome/") &&
		!strings.Contains(userAgent, "Chromium/") &&
		!strings.Contains(userAgent, "Edg/") &&
		!strings.Contains(userAgent, "Android")
}
