package goja

import (
	"github.com/dop251/goja"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

// Goja switches the current scope when resuming an async function. All
// access, including pending counts, stays on the instance's event loop.
type asyncScopes struct{ current, resumed *executionScope }

func (s *asyncScopes) Grab() any { return s.current }
func (s *asyncScopes) Resumed(value any) {
	s.resumed = s.current
	s.current, _ = value.(*executionScope)
}
func (s *asyncScopes) Exited() { s.current, s.resumed = s.resumed, nil }

func (s *instance) currentScope(vm *goja.Runtime) *executionScope {
	scope := s.scopes.current
	if scope == nil || scope.Err() != nil {
		panic(hostError(vm, script.ErrStopped))
	}
	return scope
}

// Delivery and the continuation run in one turn. Free the capacity before
// resolving so a continuation may immediately submit another operation.
func (s *instance) completeTask(scope *executionScope, long bool, b *script.Buffer, settle func(*goja.Runtime)) {
	if scope.Err() != nil || s.host.Resources.Closing() || !s.loop.RunOnLoop(func(vm *goja.Runtime) {
		b.Release()
		s.host.Resources.FinishTasks(1, long)
		scope.pending--
		if !s.host.Resources.Closing() && scope.Err() == nil {
			s.run(scope, func() { settle(vm) })
		}
	}) {
		b.Release()
		s.host.Resources.FinishTasks(1, long)
	}
}

func rejectedPromise(vm *goja.Runtime, err error) *goja.Promise {
	promise, _, reject := vm.NewPromise()
	_ = reject(hostError(vm, err))
	return promise
}

func resolvedPromise(vm *goja.Runtime, value goja.Value) *goja.Promise {
	promise, resolve, _ := vm.NewPromise()
	_ = resolve(value)
	return promise
}

func syncVoidPromise(vm *goja.Runtime, work func() error) *goja.Promise {
	if err := work(); err != nil {
		return rejectedPromise(vm, err)
	}
	return resolvedPromise(vm, goja.Undefined())
}

func asyncValuePromise[T any](
	vm *goja.Runtime,
	s *instance,
	budget *script.Buffer,
	work func() (T, error),
	toValue func(*goja.Runtime, T) (goja.Value, error),
) *goja.Promise {
	scope := s.scopes.current
	if scope == nil || scope.Err() != nil {
		budget.Release()
		return rejectedPromise(vm, script.ErrStopped)
	}
	if err := s.host.Resources.StartTasks(1, false); err != nil {
		budget.Release()
		return rejectedPromise(vm, err)
	}
	scope.pending++
	promise, resolve, reject := vm.NewPromise()
	go func() {
		var result T
		err := scope.Err()
		if err == nil {
			result, err = script.RunOperation(work)
		}
		s.completeTask(scope, false, budget, func(vm *goja.Runtime) {
			var value goja.Value
			if err == nil {
				if ex := vm.Try(func() { value, err = toValue(vm, result) }); ex != nil {
					_ = reject(ex.Value())
					return
				}
			}
			if err != nil {
				_ = reject(hostError(vm, err))
				return
			}
			_ = resolve(value)
		})
	}()
	return promise
}

func asyncVoidPromise(
	vm *goja.Runtime,
	s *instance,
	budget *script.Buffer,
	work func() error,
) *goja.Promise {
	return asyncValuePromise(vm, s, budget, func() (struct{}, error) {
		return struct{}{}, work()
	}, func(*goja.Runtime, struct{}) (goja.Value, error) {
		return goja.Undefined(), nil
	})
}
