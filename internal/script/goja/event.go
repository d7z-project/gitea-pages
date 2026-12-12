package goja

import (
	"github.com/dop251/goja"
	"gopkg.d7z.net/gitea-pages/internal/script"
	"gopkg.d7z.net/middleware/subscribe"
)

func (s *instance) installEvents(vm *goja.Runtime) error {
	for name, subscriber := range map[string]subscribe.Subscriber{"event": s.host.Event, "versionEvent": s.host.VersionEvent} {
		scopeForEvent := func() *executionScope {
			if !s.active.Load() || subscriber == nil {
				panic(argumentError(vm, "events require an active service"))
			}
			return s.currentScope(vm)
		}
		if err := vm.Set(name, map[string]any{
			"load": func(key string) *goja.Promise {
				scope := scopeForEvent()
				subscriptions := &scope.event
				if name == "versionEvent" {
					subscriptions = &scope.versionEvent
				}
				promise, resolve, reject := vm.NewPromise()
				event, err := subscriptions.Load(scope, s.host.Resources, subscriber, key, func(event script.Event, err error) {
					s.completeTask(scope, true, event.Buffer, func(vm *goja.Runtime) {
						if err != nil {
							_ = reject(hostError(vm, err))
							return
						}
						_ = resolve(vm.ToValue(event.Value))
					})
				})
				switch {
				case err != nil:
					_ = reject(hostError(vm, err))
				case event != nil:
					event.Buffer.Release()
					_ = resolve(vm.ToValue(event.Value))
				default:
					scope.pending++
				}
				return promise
			},
			"put": func(key, value string) *goja.Promise {
				scope := scopeForEvent()
				b := s.host.Resources.Buffer()
				if err := b.Grow(int64(len(value))); err != nil {
					return rejectedPromise(vm, err)
				}
				return asyncVoidPromise(vm, s, b, func() error { return subscriber.Publish(scope, key, value) })
			},
		}); err != nil {
			return err
		}
	}
	return nil
}
