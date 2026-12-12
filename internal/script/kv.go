package script

import (
	"context"
	"fmt"
	"io/fs"
	"time"

	"gopkg.d7z.net/middleware/kv"
	"gopkg.d7z.net/middleware/utils"
)

// Database only exposes the operations available to scripts.
type Database struct {
	db       kv.KV
	readOnly bool
}

func NewDatabase(db kv.KV) Database { return Database{db: db} }

func (d Database) Group(names ...string) (Database, error) {
	if _, err := utils.NormalizeChild(names...); err != nil || len(names) == 0 {
		return Database{}, fmt.Errorf("%w: invalid group", ErrInvalid)
	}
	d.db = d.db.Child(names...)
	return d, nil
}

func (d Database) Get(ctx context.Context, key string, b *Buffer) (string, error) {
	value, err := d.db.Get(ctx, key)
	if err == nil {
		err = b.Grow(int64(len(value)))
	}
	return value, err
}

func (d Database) List(ctx context.Context, limit int64, cursor string, b *Buffer) (*kv.ListResponse, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > MaxEntries {
		return nil, ErrLimit
	}
	list, err := d.db.ListCurrentCursor(ctx, &kv.ListOptions{Limit: limit, Cursor: cursor})
	if err != nil {
		return nil, err
	}
	if len(list.Pairs) > MaxEntries {
		return nil, ErrLimit
	}
	n := int64(len(list.Cursor))
	for _, pair := range list.Pairs {
		n += int64(len(pair.Key)) + int64(len(pair.Value))
	}
	if err := b.Grow(n); err != nil {
		return nil, err
	}
	return list, nil
}

func (d Database) Put(ctx context.Context, key, value string, ttl time.Duration, ifAbsent bool) (bool, error) {
	if d.readOnly {
		return false, fs.ErrPermission
	}
	if ifAbsent {
		return d.db.PutIfNotExists(ctx, key, value, ttl)
	}
	err := d.db.Put(ctx, key, value, ttl)
	return err == nil, err
}

func (d Database) Delete(ctx context.Context, key string) (bool, error) {
	if d.readOnly {
		return false, fs.ErrPermission
	}
	return d.db.Delete(ctx, key)
}

func (d Database) CompareAndSwap(ctx context.Context, key, oldValue, newValue string) (bool, error) {
	if d.readOnly {
		return false, fs.ErrPermission
	}
	return d.db.CompareAndSwap(ctx, key, oldValue, newValue)
}
