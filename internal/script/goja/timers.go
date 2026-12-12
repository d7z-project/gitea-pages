package goja

import (
	"fmt"

	"github.com/dop251/goja"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

const maxScopeTimers = 1024

func (s *instance) installTimers(vm *goja.Runtime) error {
	// Both indexes are used only on the VM loop. Clearing a returned handle
	// can happen in another request scope.
	owners := make(map[*goja.Object]*executionScope)
	for _, names := range [...]struct{ start, stop string }{
		{"setTimeout", "clearTimeout"},
		{"setInterval", "clearInterval"},
		{"setImmediate", "clearImmediate"},
	} {
		schedule, scheduleOK := goja.AssertFunction(vm.Get(names.start))
		cancel, cancelOK := goja.AssertFunction(vm.Get(names.stop))
		if !scheduleOK || !cancelOK {
			return fmt.Errorf("missing timer functions %s/%s", names.start, names.stop)
		}
		if err := vm.Set(names.start, func(call goja.FunctionCall) goja.Value {
			scope := s.scopes.current
			if scope == nil || !s.active.Load() || scope.Err() != nil {
				panic(argumentError(vm, "timers require an active service"))
			}
			if len(scope.timers) >= maxScopeTimers || len(owners) >= 16384 {
				panic(hostError(vm, fmt.Errorf("timer limit exceeded: %w", script.ErrLimit)))
			}
			fn := requireCallback(vm, "timer", call.Argument(0))
			var handle *goja.Object
			args := append([]goja.Value(nil), call.Arguments...)
			args[0] = vm.ToValue(func(c goja.FunctionCall) goja.Value {
				if names.start != "setInterval" {
					delete(scope.timers, handle)
					delete(owners, handle)
				}
				if scope.Err() == nil {
					s.run(scope, func() {
						scope.invokeCallback(vm, names.start, fn, c.This, c.Arguments...)
					})
				}
				return goja.Undefined()
			})
			value, err := schedule(call.This, args...)
			if err != nil {
				panic(hostError(vm, err))
			}
			handle = value.ToObject(vm)
			if scope.timers == nil {
				scope.timers = make(map[*goja.Object]func())
				scope.closers.AddCloser(func() error {
					s.loop.RunOnLoop(func(*goja.Runtime) {
						for handle, stop := range scope.timers {
							stop()
							delete(owners, handle)
						}
						clear(scope.timers)
					})
					return nil
				})
			}
			scope.timers[handle] = func() { _, _ = cancel(goja.Undefined(), value) }
			owners[handle] = scope
			return value
		}); err != nil {
			return err
		}
		if err := vm.Set(names.stop, func(call goja.FunctionCall) goja.Value {
			if handle, ok := call.Argument(0).(*goja.Object); ok {
				if scope := owners[handle]; scope != nil {
					scope.timers[handle]()
					delete(scope.timers, handle)
					delete(owners, handle)
				}
			}
			return goja.Undefined()
		}); err != nil {
			return err
		}
	}
	return nil
}
