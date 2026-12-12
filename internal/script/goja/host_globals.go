package goja

import (
	"cmp"
	"errors"
	"time"

	"github.com/dop251/goja"
	"gopkg.d7z.net/gitea-pages/internal/script"
	mwutils "gopkg.d7z.net/middleware/utils"
)

func (s *instance) installPage(vm *goja.Runtime) error {
	// Capture the intrinsic before the application runs. Status snapshots are built later.
	freeze, ok := goja.AssertFunction(vm.Get("Object").ToObject(vm).Get("freeze"))
	if !ok {
		return errors.New("Object.freeze is unavailable")
	}
	frozen := func(values map[string]any) (*goja.Object, error) {
		object := vm.NewObject()
		for key, value := range values {
			if err := object.Set(key, value); err != nil {
				return nil, err
			}
		}
		_, err := freeze(goja.Undefined(), object)
		return object, err
	}
	host := s.host
	meta, err := frozen(map[string]any{
		"org": host.Owner, "repo": host.Repo, "repoId": nullableString(host.RepoID),
		"version": host.Version, "preview": host.Preview,
	})
	if err != nil {
		return err
	}
	service, err := frozen(map[string]any{
		"name": host.ServiceName, "runtime": host.Runtime,
	})
	if err != nil {
		return err
	}
	l := host.Resources.Limits
	limits, err := frozen(map[string]any{
		"maxRequestBodyBytes": host.MaxBody,
		"maxRequests":         l.MaxRequestsPerInstance,
		"maxStreams":          l.MaxStreamsPerInstance,
		"maxBufferBytes":      l.MaxBufferBytes,
		"maxInflightBytes":    l.MaxInflightBytesPerInstance,
		"maxTasks":            l.Tasks(),
		"maxLongTasks":        l.LongTasks(),
	})
	if err != nil {
		return err
	}
	page, err := frozen(map[string]any{
		"meta": meta, "service": service, "limits": limits,
		"status": func() (*goja.Object, error) {
			status := script.SiteStatus{State: "unavailable"}
			if host.Status != nil {
				status = host.Status()
			}
			published, err := frozen(map[string]any{"default": status.Default, "custom": status.Custom})
			if err != nil {
				return nil, err
			}
			var checked any
			if !status.LastSuccessfulSync.IsZero() {
				checked = status.LastSuccessfulSync.UTC().Format(time.RFC3339Nano)
			}
			return frozen(map[string]any{
				"state": status.State, "version": nullableString(status.Version),
				"desiredVersion": nullableString(status.DesiredVersion), "current": status.Current,
				"published": published, "lastSuccessfulSync": checked, "failure": nullableString(status.Failure),
			})
		},
		"onActivate": func(fn goja.Callable) error {
			if fn == nil || s.initialized || s.onActivate != nil {
				return errors.New("register one activation callback during startup")
			}
			s.onActivate = fn
			return nil
		},
	})
	if err != nil {
		return err
	}
	return vm.Set("page", page)
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func (s *instance) installFiles(vm *goja.Runtime) error {
	files := s.host.Files
	if err := vm.Set("fs", map[string]any{
		"list": func(names ...string) goja.Value {
			target := ""
			if len(names) > 0 {
				target = names[0]
			}
			target, err := mwutils.NormalizePath(target)
			if err != nil {
				panic(argumentError(vm, "%s", err))
			}
			b := s.host.Resources.Buffer()
			defer b.Release()
			list, err := b.ReadDir(files, cmp.Or(target, "."), false)
			if err != nil {
				panic(hostError(vm, err))
			}
			items := make([]map[string]any, len(list))
			for i, item := range list {
				kind := "file"
				if item.Mode.IsDir() {
					kind = "dir"
				}
				items[i] = map[string]any{
					"name": item.Name,
					"path": item.Path,
					"type": kind,
					"size": item.Size,
				}
			}
			return vm.ToValue(items)
		},
		"read":         func(name string) *goja.Promise { return s.readFileAsync(vm, files, name, false) },
		"readText":     func(name string) *goja.Promise { return s.readFileAsync(vm, files, name, true) },
		"readSync":     func(name string) goja.Value { return s.readFileSync(vm, files, name, false) },
		"readTextSync": func(name string) goja.Value { return s.readFileSync(vm, files, name, true) },
		"openReadable": func(name string, options goja.Value) *goja.Object {
			return s.fileReadStream(vm, files, name, options)
		},
	}); err != nil {
		return err
	}
	return vm.Set("storage", s.newStorageAPI(vm, s.host.Storage))
}
