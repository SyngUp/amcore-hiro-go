package audio

import _ "embed"

//go:embed pcm-worklet.js
var browserWorklet string

// BrowserWorklet returns the module for UnlockBrowser. Serve the exact
// bytes alongside your Wasm bundle with a JavaScript MIME type.
func BrowserWorklet() string { return browserWorklet }
