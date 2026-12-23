//go:build js

package jsyield

import (
	"sync"
	"syscall/js"
	"time"
)

var (
	defaultPacer = newTurnPacer(DefaultTurnBudget, yieldMacrotask)

	mcOnce    sync.Once
	mcReady   bool
	mcPort2   js.Value
	mcOnMsg   js.Func
	mcMu      sync.Mutex
	mcWaiters []chan struct{}
)

func initMessageChannel() bool {
	mcOnce.Do(func() {
		ctor := js.Global().Get("MessageChannel")
		if ctor.Type() != js.TypeFunction {
			return
		}
		ch := ctor.New()
		port1 := ch.Get("port1")
		port2 := ch.Get("port2")
		if !port1.Truthy() || !port2.Truthy() {
			return
		}
		mcOnMsg = js.FuncOf(func(js.Value, []js.Value) any {
			mcMu.Lock()
			var w chan struct{}
			if len(mcWaiters) > 0 {
				w = mcWaiters[0]
				mcWaiters[0] = nil
				mcWaiters = mcWaiters[1:]
			}
			mcMu.Unlock()
			if w != nil {
				close(w)
			}
			return nil
		})
		port1.Set("onmessage", mcOnMsg)
		mcPort2 = port2
		mcReady = true
	})
	return mcReady
}

// yieldMacrotask returns on the next browser macrotask. MessageChannel avoids
// background-tab setTimeout(..., 0) clamping (>=1000ms) during track transitions.
func yieldMacrotask() {
	if initMessageChannel() {
		ready := make(chan struct{})
		mcMu.Lock()
		mcWaiters = append(mcWaiters, ready)
		mcPort2.Call("postMessage", nil)
		mcMu.Unlock()
		<-ready
		return
	}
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
