package script

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type testEngine struct {
	starts atomic.Int32
	gate   chan struct{}
}

func (*testEngine) Validate(_ context.Context, _ Host, name string) (Plan, error) {
	return Plan{ActivateOnPublish: name == "background"}, nil
}

func (e *testEngine) Start(ctx context.Context, h Host, _ string) (Instance, error) {
	e.starts.Add(1)
	if e.gate != nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-e.gate:
		}
	}
	return &testVM{host: h}, nil
}

type testVM struct{ host Host }

func (*testVM) Activate()                    {}
func (*testVM) Drain()                       {}
func (*testVM) Close()                       {}
func (*testVM) Wait()                        {}
func (*testVM) Serve(*Writer, *http.Request) {}

func TestPoolSharedStartupAndReplacement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := &testEngine{gate: make(chan struct{})}
		p := NewPool(map[string]Engine{"test": e}, Limits{}, 1, time.Hour)
		svc, err := p.Prepare(t.Context(), t.Context(), Host{Runtime: "test"}, "background")
		if err != nil {
			t.Fatal(err)
		}
		go p.Run(t.Context())
		svc.Publish()
		caller, cancel := context.WithCancel(t.Context())
		defer cancel()
		results := make(chan error, 2)
		request := func(ctx context.Context) {
			inst, err := svc.acquire(ctx)
			if err == nil {
				svc.release(inst)
			}
			results <- err
		}
		go request(caller)
		go request(t.Context())
		synctest.Wait()
		if e.starts.Load() != 1 || svc.instance.users != 2 {
			t.Fatal("concurrent activation was not shared")
		}
		cancel()
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatal(err)
		}
		if svc.instance.ctx.Err() != nil {
			t.Fatal("caller canceled shared startup")
		}
		svc.Retire()
		if err := <-results; !errors.Is(err, context.Canceled) {
			t.Fatalf("retirement: %v", err)
		}
		synctest.Wait()
		if st := p.Stats(); st.Instances != 0 || st.Pending != 0 {
			t.Fatalf("retirement: %+v", st)
		}
	})
}

func TestPoolActivationCapacityAndRecovery(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := new(testEngine)
		p := NewPool(map[string]Engine{"test": e}, Limits{}, 1, time.Minute)
		go p.Run(t.Context())
		service := func(name string) *Service {
			svc, err := p.Prepare(t.Context(), t.Context(), Host{Runtime: "test"}, name)
			if err != nil {
				t.Fatal(err)
			}
			svc.Publish()
			t.Cleanup(svc.Close)
			return svc
		}
		first := service("http")
		held, err := first.acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		bg := service("background")
		bg.Publish()
		synctest.Wait()
		if st := p.Stats(); st.Pending != 1 || st.Instances != 1 || st.Background != 0 {
			t.Fatalf("full pool: %+v", st)
		}
		first.release(held)
		synctest.Wait()
		if st := p.Stats(); first.instance != nil || st.Pending != 0 || st.Background != 1 {
			t.Fatalf("idle eviction: %+v", st)
		}
		if _, err = first.acquire(t.Context()); !errors.Is(err, ErrBusy) {
			t.Fatal(err)
		}
		bg.instance.engine.(*testVM).host.OnFailure()
		synctest.Wait()
		if st := p.Stats(); st.Pending != 1 || st.Instances != 0 {
			t.Fatalf("backoff: %+v", st)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		if e.starts.Load() != 3 || p.Stats().Background != 1 {
			t.Fatal("failed activation did not retry once")
		}
		inst, err := bg.acquire(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		bg.release(inst)
		time.Sleep(2 * time.Minute)
		inst.engine.(*testVM).host.BackgroundDone()
		synctest.Wait()
		if st := p.Stats(); st.Pending != 0 || st.Instances != 0 {
			t.Fatalf("background completion extended reuse: %+v", st)
		}
	})
}
