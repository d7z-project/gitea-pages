package goja

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
	"gopkg.d7z.net/middleware/subscribe"
)

const defaultEventPendingLimit = 256

var errEventBacklogOverflow = errors.New("event backlog overflow")

type eventResult struct {
	value string
	err   error
}

type eventStream struct {
	mu       sync.Mutex
	pending  []string
	waiters  []chan eventResult
	closed   error
	overflow bool
	stop     context.CancelFunc
}

type eventSubscriptions struct {
	mu      sync.Mutex
	streams map[string]*eventStream
}

func (s *Service) installEvents(vm *goja.Runtime, current func() *requestScope) error {
	for name, subscriber := range map[string]subscribe.Subscriber{"event": s.host.Event, "versionEvent": s.host.VersionEvent} {
		scopeForEvent := func() *requestScope {
			if !s.active.Load() {
				panic(vm.NewTypeError("events require an active service"))
			}
			return current()
		}
		if err := vm.Set(name, map[string]any{
			"load": func(key string) *goja.Promise {
				scope := scopeForEvent()
				subscriptions := &scope.event
				if name == "versionEvent" {
					subscriptions = &scope.versionEvent
				}
				stream, err := subscriptions.stream(scope, s.runtime, subscriber, key)
				if err != nil {
					return rejectedPromise(vm, err)
				}
				return stream.await(s.loop, vm, s.runtime)
			},
			"put": func(key, value string) *goja.Promise {
				scope := scopeForEvent()
				return asyncVoidPromise(vm, s.loop, s.runtime, func() error { return subscriber.Publish(scope, key, value) })
			},
		}); err != nil {
			return err
		}
	}
	return nil
}

func (events *eventSubscriptions) stream(ctx context.Context, runtime *runtimeState, subscriber subscribe.Subscriber, key string) (*eventStream, error) {
	events.mu.Lock()
	defer events.mu.Unlock()
	if stream := events.streams[key]; stream != nil && !stream.isClosed() {
		return stream, nil
	}
	if !runtime.startTask() {
		return nil, errRuntimeClosing
	}
	initial, err := subscriber.Subscribe(ctx, key)
	if err != nil {
		runtime.finishTask()
		return nil, err
	}
	if events.streams == nil {
		events.streams = make(map[string]*eventStream)
	}
	streamCtx, stop := context.WithCancel(ctx)
	stream := &eventStream{stop: stop}
	events.streams[key] = stream
	go func() {
		defer runtime.finishTask()
		defer stop()
		stream.supervise(streamCtx, subscriber, key, initial)
		events.mu.Lock()
		if events.streams[key] == stream {
			delete(events.streams, key)
		}
		events.mu.Unlock()
	}()
	return stream, nil
}

func (stream *eventStream) supervise(ctx context.Context, subscriber subscribe.Subscriber, key string, sub subscribe.Subscription) {
	const retry = 50 * time.Millisecond
	delay := retry
	for {
		if sub != nil {
			if !consumeEventSubscription(ctx, sub, stream) {
				return
			}
			delay = retry
		}
		select {
		case <-ctx.Done():
			stream.finish(ctx.Err())
			return
		case <-time.After(delay):
		}
		if stream.isClosed() {
			return
		}
		next, err := subscriber.Subscribe(ctx, key)
		if err != nil {
			sub = nil
			delay = min(2*delay, time.Second)
			continue
		}
		sub = next
	}
}

func consumeEventSubscription(ctx context.Context, sub subscribe.Subscription, stream *eventStream) bool {
	defer sub.Close()
	for {
		if stream.isClosed() {
			return false
		}
		select {
		case event, ok := <-sub.Events():
			if !ok {
				return true
			}
			stream.push(event.Value)
		case err := <-sub.Errors():
			if errors.Is(err, subscribe.ErrSubscriptionOverflow) {
				stream.finish(errEventBacklogOverflow)
				return false
			}
			return true
		case <-ctx.Done():
			stream.finish(ctx.Err())
			return false
		}
	}
}

func (stream *eventStream) push(value string) {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if stream.closed != nil {
		return
	}
	if len(stream.waiters) > 0 {
		waiter := stream.waiters[0]
		stream.waiters = stream.waiters[1:]
		waiter <- eventResult{value: value}
		close(waiter)
		return
	}
	if len(stream.pending) >= defaultEventPendingLimit {
		stream.overflow = true
		return
	}
	stream.pending = append(stream.pending, value)
}

func (stream *eventStream) isClosed() bool {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	return stream.closed != nil
}

func (stream *eventStream) finish(err error) {
	if err == nil {
		err = context.Canceled
	}
	stream.mu.Lock()
	if stream.closed != nil {
		stream.mu.Unlock()
		return
	}
	stream.closed = err
	stream.stop()
	waiters := stream.waiters
	stream.waiters = nil
	stream.pending = nil
	stream.mu.Unlock()
	for _, waiter := range waiters {
		waiter <- eventResult{err: err}
		close(waiter)
	}
}

func (stream *eventStream) await(loop *eventloop.EventLoop, vm *goja.Runtime, runtime *runtimeState) *goja.Promise {
	stream.mu.Lock()
	switch {
	case len(stream.pending) > 0:
		value := stream.pending[0]
		stream.pending = stream.pending[1:]
		stream.mu.Unlock()
		return resolvedPromise(vm, vm.ToValue(value))
	case stream.overflow:
		stream.overflow = false
		stream.mu.Unlock()
		stream.finish(errEventBacklogOverflow)
		return rejectedPromise(vm, errEventBacklogOverflow)
	case stream.closed != nil:
		err := stream.closed
		stream.mu.Unlock()
		return rejectedPromise(vm, err)
	}
	if !runtime.startTask() {
		stream.mu.Unlock()
		return rejectedPromise(vm, errRuntimeClosing)
	}
	waiter := make(chan eventResult, 1)
	stream.waiters = append(stream.waiters, waiter)
	stream.mu.Unlock()
	promise, resolve, reject := vm.NewPromise()
	go func() {
		defer runtime.finishTask()
		result := <-waiter
		runtime.runOnLoop(loop, func(vm *goja.Runtime) {
			if result.err != nil {
				_ = reject(vm.ToValue(result.err))
				return
			}
			_ = resolve(vm.ToValue(result.value))
		})
	}()
	return promise
}
