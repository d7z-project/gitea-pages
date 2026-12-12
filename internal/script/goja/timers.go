package goja

import (
	"fmt"
	"log/slog"

	"github.com/dop251/goja"
)

const maxScopeTimers = 1024

func (s *Service) installTimers(vm *goja.Runtime) error {
	// Both indexes are used only on the VM loop. Clearing a returned handle
	// can happen in another request scope.
	owners := make(map[*goja.Object]*requestScope)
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
			scope := s.runtime.current
			if scope == nil || !s.active.Load() || scope.Err() != nil {
				panic(vm.NewTypeError("timers require an active service"))
			}
			if len(scope.timers) >= maxScopeTimers {
				panic(vm.NewTypeError("timer limit exceeded"))
			}
			fn, ok := goja.AssertFunction(call.Argument(0))
			if !ok {
				panic(vm.NewTypeError("timer requires a function"))
			}
			var handle *goja.Object
			args := append([]goja.Value(nil), call.Arguments...)
			args[0] = vm.ToValue(func(c goja.FunctionCall) goja.Value {
				if names.start != "setInterval" {
					delete(scope.timers, handle)
					delete(owners, handle)
				}
				if scope.Err() == nil {
					s.run(scope, func() {
						if _, err := fn(c.This, c.Arguments...); err != nil {
							slog.Warn("script timer failed", "error", err)
						}
					})
				}
				return goja.Undefined()
			})
			value, err := schedule(call.This, args...)
			if err != nil {
				panic(vm.NewGoError(err))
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
			value, err := cancel(call.This, call.Arguments...)
			if err != nil {
				panic(vm.NewGoError(err))
			}
			if handle, ok := call.Argument(0).(*goja.Object); ok {
				if scope := owners[handle]; scope != nil {
					delete(scope.timers, handle)
					delete(owners, handle)
				}
			}
			return value
		}); err != nil {
			return err
		}
	}
	return nil
}
