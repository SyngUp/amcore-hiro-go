//go:build js

package jsyield

import (
	"syscall/js"
	"testing"
)

func TestYieldMacrotaskUsesMessageChannelWithoutSetTimeout(t *testing.T) {
	if js.Global().Get("MessageChannel").Type() != js.TypeFunction {
		t.Skip("MessageChannel unavailable")
	}
	// Wrap global setTimeout in pure JS (never js.FuncOf) because Go's Wasm
	// runtime invokes setTimeout from beforeIdle where re-entering Go panics.
	js.Global().Call("eval", `
		globalThis.__origSetTimeout = globalThis.setTimeout;
		globalThis.__zeroDelayTimeouts = 0;
		globalThis.setTimeout = function(fn, ms) {
			if (!ms) globalThis.__zeroDelayTimeouts++;
			return globalThis.__origSetTimeout.apply(this, arguments);
		};
	`)
	defer js.Global().Call("eval", `
		globalThis.setTimeout = globalThis.__origSetTimeout;
		delete globalThis.__origSetTimeout;
		delete globalThis.__zeroDelayTimeouts;
	`)

	for range 3 {
		yieldMacrotask()
	}
	if got := js.Global().Get("__zeroDelayTimeouts").Int(); got != 0 {
		t.Fatalf("yieldMacrotask invoked setTimeout(..., 0) %d times while MessageChannel was available", got)
	}
}
