package script

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestEventOverflowDuringContinuousDelivery(t *testing.T) {
	var limits Limits
	if err := limits.Prepare(); err != nil {
		t.Fatal(err)
	}
	pool := NewPool(nil, limits, 1, 0)
	for _, tc := range []struct{ count, size int }{{maxEventCount, 4}, {2, maxEventBytes / 2}} {
		ctx, cancel := context.WithCancel(t.Context())
		stream := eventStream{stop: cancel, resources: pool.Resources()}
		value := strings.Repeat("x", tc.size)
		for range tc.count {
			stream.push(value)
		}
		stream.push("overflow")
		if got := pool.Stats().InflightBytes; got != int64(tc.count*tc.size) {
			t.Fatalf("queued bytes %d", got)
		}
		for range tc.count {
			event, err := stream.next(nil)
			if err != nil || event == nil || event.Value != value {
				t.Fatalf("read event: %v %v", event, err)
			}
			event.Buffer.Release()
			stream.push("later")
		}
		if _, err := stream.next(nil); !errors.Is(err, ErrOverflow) || ctx.Err() == nil {
			t.Errorf("overflow: %v, subscription context: %v", err, ctx.Err())
		}
		cancel()
		if pool.Stats().InflightBytes != 0 {
			t.Fatal("queue retained data")
		}
	}
}
