//go:build js

package jsyield

import (
	"syscall/js"
	"time"
)

var defaultPacer = newTurnPacer(DefaultTurnBudget, yieldMacrotask)

func yieldMacrotask() {
	setTimeout := js.Global().Get("setTimeout")
	if setTimeout.Type() != js.TypeFunction {
		time.Sleep(time.Millisecond)
		return
	}
	ready := make(chan struct{})
	cb := js.FuncOf(func(js.Value, []js.Value) any {
		close(ready)
		return nil
	})
	setTimeout.Invoke(cb, 0)
	<-ready
	cb.Release()
}

// BeforeWork yields to a fresh browser macrotask if another decode goroutine
// has already spent the current turn's decode budget.
func BeforeWork() { defaultPacer.beforeWork() }

// AfterWork records d of decode or preroll work and yields to a fresh browser
// macrotask once the current turn's budget is reached.
func AfterWork(d time.Duration) { defaultPacer.afterWork(d) }
