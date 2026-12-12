package app

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"
	"gopkg.d7z.net/gitea-pages/internal/httpserver"
	"gopkg.d7z.net/middleware/storage"
)

type serviceConfig struct {
	Runtime string `yaml:"runtime"`
	Entry   string `yaml:"entry"`
}

type staticConfig struct {
	CacheControl string `yaml:"cache_control"`
	Root         string `yaml:"root"`
	Index        string `yaml:"index"`
	NotFound     string `yaml:"not_found"`
	SPA          string `yaml:"spa_fallback"`
}

type route struct {
	Path    string        `yaml:"path"`
	Service string        `yaml:"service"`
	Static  *staticConfig `yaml:"static"`
}

type sitePlan struct {
	Version  int                      `yaml:"version"`
	Services map[string]serviceConfig `yaml:"services"`
	Routes   []route                  `yaml:"routes"`
	Security httpserver.PageSecurity  `yaml:"security"`
}

func readPlan(files storage.Storage) (sitePlan, error) {
	plan := sitePlan{Security: httpserver.DefaultPageSecurity()}
	file, err := files.Open(".pages.yaml")
	if errors.Is(err, os.ErrNotExist) {
		plan.Version = 1
		plan.Routes = []route{{Path: "/", Static: &staticConfig{Root: ".", Index: "index.html", NotFound: "404.html"}}}
		return plan, nil
	}
	if err != nil {
		return plan, err
	}
	defer func() { _ = file.Close() }()
	if err = decodeYAML(file, 128<<10, &plan); err != nil {
		return plan, fmt.Errorf(".pages.yaml: %w", err)
	}
	plan.Security.Normalize()
	if plan.Version != 1 || len(plan.Routes) == 0 || len(plan.Routes) > 128 || len(plan.Services) > 32 {
		return plan, errors.New(".pages.yaml: expected version 1 and valid route/service counts")
	}
	for name, service := range plan.Services {
		if !identity(name) || !identity(service.Runtime) || !safeRelative(service.Entry) {
			return plan, fmt.Errorf("services.%s: expected a runtime and a relative entry", name)
		}
		info, err := files.Stat(service.Entry)
		if err != nil || !info.Mode().IsRegular() {
			return plan, fmt.Errorf("services.%s.entry: entry must be a regular file", name)
		}
	}
	used, prefixes := map[string]bool{}, map[string]bool{}
	for _, rule := range plan.Routes {
		prefix := rule.Path
		if !strings.HasPrefix(prefix, "/") || path.Clean(prefix) != prefix || strings.ContainsAny(prefix, "%?#\\\x00") || reserved(prefix) || prefixes[prefix] || (rule.Service == "") == (rule.Static == nil) {
			return plan, fmt.Errorf("invalid or duplicate route %q", prefix)
		}
		prefixes[prefix] = true
		if rule.Static == nil {
			if _, ok := plan.Services[rule.Service]; !ok {
				return plan, fmt.Errorf("route %s: unknown service %s", prefix, rule.Service)
			}
			used[rule.Service] = true
			continue
		}
		if err := rule.Static.validate(files, plan.Services); err != nil {
			return plan, fmt.Errorf("route %s: %w", prefix, err)
		}
	}
	if len(used) != len(plan.Services) {
		return plan, errors.New(".pages.yaml: service is not mounted")
	}
	slices.SortFunc(plan.Routes, func(left, right route) int { return len(right.Path) - len(left.Path) })
	return plan, nil
}

func (cfg *staticConfig) validate(files storage.Storage, services map[string]serviceConfig) error {
	if !httpguts.ValidHeaderFieldValue(cfg.CacheControl) {
		return errors.New("invalid static.cache_control")
	}
	cfg.CacheControl = strings.TrimSpace(cfg.CacheControl)
	if cfg.Root == "" {
		cfg.Root = "."
	}
	if cfg.Index == "" {
		cfg.Index = "index.html"
	}
	if cfg.Root != "." && !safeRelative(cfg.Root) || !identity(cfg.Index) || reserved(cfg.Index) {
		return errors.New("invalid static root/index")
	}
	info, err := files.Stat(cfg.Root)
	if err != nil || !info.IsDir() {
		return errors.New("static root is not a directory")
	}
	for _, file := range []string{cfg.NotFound, cfg.SPA} {
		if file == "" {
			continue
		}
		if !safeRelative(file) {
			return errors.New("invalid fallback path")
		}
		info, err := files.Stat(path.Join(cfg.Root, file))
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("missing fallback file %s", file)
		}
	}
	for _, service := range services {
		if cfg.Root == "." || boundary(service.Entry, cfg.Root) {
			return errors.New("static root covers script entry")
		}
	}
	return nil
}

func safeRelative(name string) bool {
	return name != "." && fs.ValidPath(name) && !strings.ContainsAny(name, "\\\x00") && !reserved(name)
}

func reserved(name string) bool {
	for part := range strings.SplitSeq(name, "/") {
		switch strings.ToLower(part) {
		case ".git", ".pages.yaml":
			return true
		}
	}
	return false
}

func boundary(value, prefix string) bool {
	return value == prefix || strings.HasPrefix(value, prefix+"/")
}

func (v *activeRelease) mountStatic() error {
	tree := v.dir
	scriptEntries := make([]string, 0, len(v.plan.Services))
	for _, service := range v.plan.Services {
		entry, err := filepath.EvalSymlinks(filepath.Join(tree, service.Entry))
		if err != nil {
			return err
		}
		scriptEntries = append(scriptEntries, entry)
	}
	for _, r := range v.plan.Routes {
		if r.Static == nil {
			continue
		}
		name := r.Static.Root
		if v.static[name] != nil {
			continue
		}
		absolute, err := filepath.EvalSymlinks(filepath.Join(tree, name))
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(tree, absolute)
		if err != nil || !filepath.IsLocal(rel) || reserved(filepath.ToSlash(rel)) {
			return fmt.Errorf("%w: invalid static root %q", errInvalid, name)
		}
		for _, entry := range scriptEntries {
			rel, err := filepath.Rel(absolute, entry)
			if err != nil || filepath.IsLocal(rel) {
				return fmt.Errorf("%w: static root covers script entry", errInvalid)
			}
		}
		if err = filepath.WalkDir(absolute, func(link string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.Type()&os.ModeSymlink == 0 {
				return nil
			}
			resolved, err := filepath.EvalSymlinks(link)
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(tree, resolved)
			if err != nil {
				return err
			}
			if reserved(filepath.ToSlash(rel)) {
				return fmt.Errorf("%w: link points to a reserved path", errInvalid)
			}
			return nil
		}); err != nil {
			return err
		}
		v.static[name], err = openLocalStorage(absolute)
		if err != nil {
			return err
		}
	}
	return nil
}
