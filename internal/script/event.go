package script

import (
	"context"
	"errors"
	"sync"
	"time"

	"gopkg.d7z.net/middleware/subscribe"
)

const (
	maxEventCount = 256
	maxEventBytes = 16 << 20
)

type Event struct {
	Value  string
	Buffer *Buffer
}

type (
	eventWaiter func(Event, error)
	eventStream struct {
		mu        sync.Mutex
		resources *Resources
		pending   []Event
		bytes     int
		waiters   []eventWaiter
		closed    error
		overflow  bool
		stop      context.CancelFunc
	}
)

// Subscriptions belongs to a single execution scope. Load is serialized by
// the caller. A queued event can be consumed even when all tasks are busy.
type Subscriptions map[string]*eventStream

// Load returns a buffered event immediately, or reserves a long task until
// the caller delivers the asynchronous result to the runtime.
func (events *Subscriptions) Load(ctx context.Context, r *Resources, subscriber subscribe.Subscriber, key string, deliver eventWaiter) (*Event, error) {
	if stream := (*events)[key]; stream != nil {
		event, err := stream.next(deliver)
		if err != nil && !errors.Is(err, ErrTaskLimit) {
			delete(*events, key)
		}
		return event, err
	}
	if err := r.StartTasks(2, true); err != nil {
		return nil, err
	}
	streamCtx, stop := context.WithCancel(ctx)
	initial, err := RunOperation(func() (subscribe.Subscription, error) { return subscriber.Subscribe(streamCtx, key) })
	if err != nil {
		stop()
		r.FinishTasks(2, true)
		return nil, err
	}
	if *events == nil {
		*events = make(Subscriptions)
	}
	stream := &eventStream{resources: r, stop: stop, waiters: []eventWaiter{deliver}}
	(*events)[key] = stream
	go func() {
		defer r.FinishTasks(1, true)
		defer stop()
		_, err := RunOperation(func() (struct{}, error) {
			stream.supervise(streamCtx, subscriber, key, initial)
			return struct{}{}, nil
		})
		if err != nil {
			stream.finish(err)
		}
	}()
	return nil, nil
}

func (stream *eventStream) supervise(ctx context.Context, subscriber subscribe.Subscriber, key string, sub subscribe.Subscription) {
	const retry = 50 * time.Millisecond
	delay := retry
	for {
		if sub != nil {
			err := stream.consume(ctx, sub)
			if err != nil {
				stream.finish(err)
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
		next, err := subscriber.Subscribe(ctx, key)
		if err != nil {
			sub = nil
			delay = min(2*delay, time.Second)
			continue
		}
		sub = next
	}
}

func (stream *eventStream) consume(ctx context.Context, sub subscribe.Subscription) error {
	defer sub.Close()
	for {
		select {
		case event, ok := <-sub.Events():
			if !ok {
				select {
				case err := <-sub.Errors():
					if errors.Is(err, subscribe.ErrSubscriptionOverflow) {
						return ErrOverflow
					}
				default:
				}
				return nil
			}
			stream.push(event.Value)
		case err := <-sub.Errors():
			if errors.Is(err, subscribe.ErrSubscriptionOverflow) {
				return ErrOverflow
			}
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (stream *eventStream) push(value string) {
	stream.mu.Lock()
	if stream.closed != nil || stream.overflow {
		stream.mu.Unlock()
		return
	}
	b := stream.resources.Buffer()
	if len(stream.waiters) > 0 {
		deliver := stream.waiters[0]
		stream.waiters[0] = nil
		stream.waiters = stream.waiters[1:]
		// Delivery may immediately register the next waiter on this stream.
		stream.mu.Unlock()
		if err := b.Grow(int64(len(value))); err != nil {
			deliver(Event{}, err)
		} else {
			deliver(Event{Value: value, Buffer: b}, nil)
		}
		return
	}
	defer stream.mu.Unlock()
	if len(stream.pending) >= maxEventCount || len(value) > maxEventBytes-stream.bytes || b.Grow(int64(len(value))) != nil {
		stream.overflow = true
		return
	}
	stream.bytes += len(value)
	stream.pending = append(stream.pending, Event{Value: value, Buffer: b})
}

func (stream *eventStream) finish(err error) {
	stream.mu.Lock()
	if stream.closed != nil {
		stream.mu.Unlock()
		return
	}
	stream.closed = err
	stream.stop()
	waiters := stream.waiters
	stream.waiters = nil
	for _, event := range stream.pending {
		event.Buffer.Release()
	}
	stream.pending = nil
	stream.bytes = 0
	stream.mu.Unlock()
	for _, deliver := range waiters {
		deliver(Event{}, err)
	}
}

func (stream *eventStream) next(deliver eventWaiter) (*Event, error) {
	stream.mu.Lock()
	defer stream.mu.Unlock()
	switch {
	case stream.closed != nil:
		return nil, stream.closed
	case len(stream.pending) > 0:
		event := stream.pending[0]
		stream.pending[0] = Event{}
		stream.pending = stream.pending[1:]
		stream.bytes -= len(event.Value)
		return &event, nil
	case stream.overflow:
		stream.stop()
		return nil, ErrOverflow
	}
	if err := stream.resources.StartTasks(1, true); err != nil {
		return nil, err
	}
	stream.waiters = append(stream.waiters, deliver)
	return nil, nil
}
