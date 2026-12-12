package goja

import (
	"errors"
	"math"
	"time"

	"github.com/dop251/goja"
	"gopkg.d7z.net/gitea-pages/internal/script"
	"gopkg.d7z.net/middleware/kv"
)

func (s *instance) installKV(vm *goja.Runtime) error {
	return vm.Set("kv", map[string]any{
		"repo": func(names ...string) goja.Value { return s.kvGroup(vm, s.host.RepoDB, names) },
		"org":  func(names ...string) goja.Value { return s.kvGroup(vm, s.host.OrgDB, names) },
	})
}

func (s *instance) kvGroup(vm *goja.Runtime, root script.Database, names []string) goja.Value {
	db, err := root.Group(names...)
	if err != nil {
		panic(hostError(vm, err))
	}
	write := func(size int) *script.Buffer {
		if !s.active.Load() {
			panic(argumentError(vm, "KV writes require an active service"))
		}
		if size == 0 {
			return nil
		}
		b := s.host.Resources.Buffer()
		if err := b.Grow(int64(size)); err != nil {
			panic(hostError(vm, err))
		}
		return b
	}
	check := func(err error) {
		if err != nil {
			panic(hostError(vm, err))
		}
	}
	put := func(key, value string, ttl []int64, ifAbsent bool) bool {
		duration := time.Duration(kv.TTLKeep)
		if len(ttl) > 0 && ttl[0] > 0 {
			if ttl[0] > math.MaxInt64/int64(time.Millisecond) {
				panic(hostError(vm, script.ErrInvalid))
			}
			duration = time.Duration(ttl[0]) * time.Millisecond
		}
		defer write(len(value)).Release()
		ok, err := db.Put(s.currentScope(vm), key, value, duration, ifAbsent)
		check(err)
		return ok
	}
	return vm.ToValue(map[string]any{
		"get": func(key string) goja.Value {
			b := s.host.Resources.Buffer()
			defer b.Release()
			value, err := db.Get(s.currentScope(vm), key, b)
			if errors.Is(err, kv.ErrKeyNotFound) {
				return goja.Null()
			}
			check(err)
			return vm.ToValue(value)
		},
		"set":            func(key, value string, ttl ...int64) { put(key, value, ttl, false) },
		"putIfNotExists": func(key, value string, ttl ...int64) bool { return put(key, value, ttl, true) },
		"delete": func(key string) bool {
			write(0)
			ok, err := db.Delete(s.currentScope(vm), key)
			check(err)
			return ok
		},
		"compareAndSwap": func(key, oldValue, newValue string) bool {
			defer write(len(oldValue) + len(newValue)).Release()
			ok, err := db.CompareAndSwap(s.currentScope(vm), key, oldValue, newValue)
			check(err)
			return ok
		},
		"list": func(limit int64, cursor string) map[string]any {
			b := s.host.Resources.Buffer()
			defer b.Release()
			list, err := db.List(s.currentScope(vm), limit, cursor, b)
			check(err)
			keys := make([]string, len(list.Pairs))
			items := make([]map[string]string, len(list.Pairs))
			for i, p := range list.Pairs {
				keys[i] = p.Key
				items[i] = map[string]string{"key": p.Key, "value": p.Value}
			}
			return map[string]any{"keys": keys, "items": items, "cursor": list.Cursor, "hasNext": list.HasMore}
		},
	})
}
