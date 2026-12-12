package goja

import (
	"context"
	"errors"
	"testing"
	"time"

	"gopkg.d7z.net/middleware/subscribe"
)

type testEventSubscriber struct {
	subscribe.Subscriber
	opened chan *testEventSubscription
}

func (subscriber testEventSubscriber) Subscribe(ctx context.Context, _ string) (subscribe.Subscription, error) {
	sub := &testEventSubscription{events: make(chan subscribe.Event, 1), errors: make(chan error, 1)}
	select {
	case subscriber.opened <- sub:
		return sub, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type testEventSubscription struct {
	events chan subscribe.Event
	errors chan error
}

func (sub *testEventSubscription) Events() <-chan subscribe.Event { return sub.events }
func (sub *testEventSubscription) Errors() <-chan error           { return sub.errors }
func (sub *testEventSubscription) Close() error                   { close(sub.events); close(sub.errors); return nil }

func TestEventStreamResubscribesAfterSubscriptionError(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	runtime := &runtimeState{}
	defer runtime.tasks.Wait()
	defer cancel()
	subscriber := testEventSubscriber{opened: make(chan *testEventSubscription, 1)}
	var events eventSubscriptions
	stream, err := events.stream(ctx, runtime, subscriber, "topic")
	if err != nil {
		t.Fatal(err)
	}
	waiter := make(chan eventResult, 1)
	stream.mu.Lock()
	stream.waiters = append(stream.waiters, waiter)
	stream.mu.Unlock()
	first := <-subscriber.opened
	first.errors <- errors.New("temporary")
	select {
	case next := <-subscriber.opened:
		next.events <- subscribe.Event{Value: "ok"}
	case <-ctx.Done():
		t.Fatal("subscription was not renewed")
	}
	select {
	case result := <-waiter:
		if result.err != nil || result.value != "ok" {
			t.Fatalf("resubscribed event: %+v", result)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for resubscribed event")
	}
}
