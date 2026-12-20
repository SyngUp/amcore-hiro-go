//go:build !js

package jsyield

import "time"

// BeforeWork is a no-op outside js/wasm.
func BeforeWork() {}

// AfterWork is a no-op outside js/wasm.
func AfterWork(time.Duration) {}
