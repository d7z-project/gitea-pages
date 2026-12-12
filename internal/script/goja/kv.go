package goja

import (
	"errors"
	"time"

	"github.com/dop251/goja"
	"gopkg.d7z.net/middleware/kv"
	mwutils "gopkg.d7z.net/middleware/utils"
)

func (s *Service) installKV(vm *goja.Runtime, current func() *requestScope) error {
	return vm.Set("kv", map[string]any{
		"repo": func(group ...string) (goja.Value, error) {
			return kvResult(s.host.RepoDB, current, s.active.Load, vm, group...)
		},
		"org": func(group ...string) (goja.Value, error) {
			return kvResult(s.host.OrgDB, current, s.active.Load, vm, group...)
		},
	})
}

func kvTTL(ttl []int) time.Duration {
	if len(ttl) > 0 && ttl[0] > 0 {
		return time.Duration(ttl[0]) * time.Millisecond
	}
	return kv.TTLKeep
}

func kvResult(db kv.KV, scope func() *requestScope, active func() bool, vm *goja.Runtime, group ...string) (goja.Value, error) {
	if len(group) == 0 {
		return goja.Undefined(), errors.New("invalid group")
	}
	if _, err := mwutils.NormalizeChild(group...); err != nil {
		return goja.Undefined(), errors.New("invalid group")
	}
	db = db.Child(group...)
	return vm.ToValue(map[string]any{
		"get": func(key string) (goja.Value, error) {
			get, err := db.Get(scope(), key)
			if err != nil {
				if !errors.Is(err, kv.ErrKeyNotFound) {
					return nil, err
				}
				return goja.Null(), nil
			}
			return vm.ToValue(get), nil
		},
		"set": func(key, value string, ttl ...int) error {
			if !active() {
				return errors.New("KV writes require an active service")
			}
			return db.Put(scope(), key, value, kvTTL(ttl))
		},
		"delete": func(key string) (bool, error) {
			if !active() {
				return false, errors.New("KV writes require an active service")
			}
			return db.Delete(scope(), key)
		},
		"putIfNotExists": func(key, value string, ttl ...int) (bool, error) {
			if !active() {
				return false, errors.New("KV writes require an active service")
			}
			return db.PutIfNotExists(scope(), key, value, kvTTL(ttl))
		},
		"compareAndSwap": func(key, oldValue, newValue string) (bool, error) {
			if !active() {
				return false, errors.New("KV writes require an active service")
			}
			return db.CompareAndSwap(scope(), key, oldValue, newValue)
		},
		"list": func(limit int64, cursor string) (map[string]any, error) {
			if limit <= 0 {
				limit = 100
			}
			list, err := db.ListCurrentCursor(scope(), &kv.ListOptions{Limit: limit, Cursor: cursor})
			if err != nil {
				return nil, err
			}
			keys := make([]string, len(list.Pairs))
			items := make([]map[string]string, len(list.Pairs))
			for i, p := range list.Pairs {
				keys[i] = p.Key
				items[i] = map[string]string{"key": p.Key, "value": p.Value}
			}
			return map[string]any{
				"keys":    keys,
				"items":   items,
				"cursor":  list.Cursor,
				"hasNext": list.HasMore,
			}, nil
		},
	}), nil
}
