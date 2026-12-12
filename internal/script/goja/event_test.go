package goja

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"gopkg.d7z.net/gitea-pages/internal/script"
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
	defer cancel()
	subscriber := testEventSubscriber{opened: make(chan *testEventSubscription, 1)}
	s := startTestService(t, script.Host{Event: subscriber}, `serve(async () => http.text(await event.load("topic")))`)
	w := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(ctx, http.MethodGet, "/", nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeHTTP(w, request)
	}()
	select {
	case first := <-subscriber.opened:
		first.errors <- errors.New("temporary")
	case <-ctx.Done():
		t.Fatal("subscription was not created")
	}
	select {
	case next := <-subscriber.opened:
		next.events <- subscribe.Event{Value: "ok"}
	case <-ctx.Done():
		t.Fatal("subscription was not renewed")
	}
	select {
	case <-done:
		if w.Code != http.StatusOK || w.Body.String() != "ok" {
			t.Fatalf("resubscribed event: %d %q", w.Code, w.Body.String())
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for resubscribed event")
	}
}
