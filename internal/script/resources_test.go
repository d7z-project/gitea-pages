package script

import (
	"errors"
	"math"
	"strings"
	"testing"
)

func TestBudgetAdmissionAndPressure(t *testing.T) {
	var l Limits
	if err := l.Prepare(); err != nil || l.LongTasks() != 1024 || l.Tasks() != 1536 {
		t.Fatalf("limits %+v: %v", l, err)
	}
	for _, bad := range []Limits{{MaxStreamsPerInstance: math.MaxInt}, {MaxBufferBytes: -1}, {MaxInflightBytesPerInstance: 1}, {MaxInflightBytes: 1}} {
		if bad.Prepare() == nil {
			t.Errorf("accepted inconsistent limits: %+v", bad)
		}
	}
	l.MaxInflightBytes = l.MaxInflightBytesPerInstance
	pool := NewPool(nil, l, 2, 0)
	r := pool.Resources()
	if err := r.StartTasks(l.LongTasks(), true); err != nil {
		t.Fatal(err)
	}
	if err := r.StartTasks(1, true); !errors.Is(err, ErrTaskLimit) {
		t.Fatal(err)
	}
	if err := r.StartTasks(512, false); err != nil {
		t.Fatal(err)
	}
	r.FinishTasks(512, false)
	r.FinishTasks(l.LongTasks(), true)

	mem := pressureMonitor{limit: 100}
	for range 3 {
		mem.observe(&pool.usage, 91)
	}
	b := r.Buffer()
	if !pool.Stats().MemoryPressure || b.Grow(1<<20) != nil || !errors.Is(b.Grow(1), ErrBusy) {
		t.Fatal("large allocation admitted under pressure")
	}
	for range 4 {
		mem.observe(&pool.usage, 79)
	}
	if !pool.Stats().MemoryPressure {
		t.Fatal("pressure cleared too early")
	}
	mem.observe(&pool.usage, 79)
	if pool.Stats().MemoryPressure || b.Grow(1) != nil {
		t.Fatal("pressure did not clear")
	}
	b.Release()
	if stats := pool.Stats(); stats.InflightBytes != 0 || stats.LongTasks != 0 || stats.ShortTasks != 0 || stats.Rejected != 2 {
		t.Fatalf("accounting: %+v", stats)
	}
}

func TestBufferBoundaries(t *testing.T) {
	l := Limits{MaxBufferBytes: 8, MaxInflightBytesPerInstance: 10, MaxInflightBytes: 12}
	pool := NewPool(nil, l, 2, 0)
	first, second := pool.Resources(), pool.Resources()
	for _, length := range []int64{-1, 3, 8} {
		b := first.Buffer()
		data, err := b.ReadAll(strings.NewReader("12345678"), length, 8)
		if err != nil || string(data) != "12345678" || pool.Stats().InflightBytes != 8 {
			t.Fatalf("length %d: %s %v", length, data, err)
		}
		b.Release()
		if _, err = b.ReadAll(strings.NewReader("123456789"), length, 8); !errors.Is(err, ErrLimit) {
			t.Fatal(err)
		}
		b.Release()
	}
	held, local, other := first.Buffer(), first.Buffer(), second.Buffer()
	if held.Grow(8) != nil || !errors.Is(local.Grow(3), ErrBusy) || local.Grow(2) != nil || !errors.Is(other.Grow(3), ErrBusy) || other.Grow(2) != nil {
		t.Fatal("per-instance or global reservation failed")
	}
	if stats := pool.Stats(); stats.InflightBytes != 12 {
		t.Fatalf("in-flight: %+v", stats)
	}
	held.Release()
	local.Release()
	other.Release()
	if pool.Stats().InflightBytes != 0 {
		t.Fatal("leaked bytes")
	}
}
