package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

func TestServerConfigExampleCoversAllOptions(t *testing.T) {
	const file = "../../configs/gitea-pages.example.yaml"

	cfg, err := LoadConfig(file)
	if err != nil {
		t.Fatal(err)
	}
	if err = cfg.prepare(false); err != nil {
		t.Fatal(err)
	}
	sample, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	schema, err := yaml.Marshal(Config{})
	if err != nil {
		t.Fatal(err)
	}

	var want, got map[string]any
	if err := yaml.Unmarshal(schema, &want); err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(sample, &got); err != nil {
		t.Fatal(err)
	}

	var checkKeys func(string, map[string]any, map[string]any)
	checkKeys = func(prefix string, want, got map[string]any) {
		for key, schemaValue := range want {
			value, ok := got[key]
			if !ok {
				t.Errorf("example is missing %s%s", prefix, key)
				continue
			}
			if section, ok := schemaValue.(map[string]any); ok {
				exampleSection, _ := value.(map[string]any)
				checkKeys(prefix+key+".", section, exampleSection)
			}
		}
	}
	checkKeys("", want, got)
}

func TestConfigPathsAndSize(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "server.yaml")
	config := "server:\n  error_page: templates/error.html\n  assets:\n    directory: public\ngitea:\n  instance_token_file: token\ndata:\n  directory: releases\n"
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Assets.Directory != filepath.Join(dir, "public") || cfg.Server.ErrorPage != filepath.Join(dir, "templates", "error.html") ||
		cfg.Gitea.InstanceTokenFile != filepath.Join(dir, "token") || cfg.Data.Directory != filepath.Join(dir, "releases") {
		t.Fatalf("paths were not resolved relative to %s: %+v", dir, cfg)
	}
	if err := os.WriteFile(path, []byte(config+strings.Repeat(" ", 1<<20)+"\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized configuration: %v", err)
	}
}

func TestConfigRejectsNegativeLimits(t *testing.T) {
	for name, cfg := range map[string]Config{
		"server.static_cache.ttl":        {Server: ServerConfig{StaticCache: StaticCacheConfig{TTL: -1}}},
		"scripts.idle_timeout":           {Scripts: ScriptConfig{IdleTimeout: new(-time.Nanosecond)}},
		"data.max_release_storage_bytes": {Data: DataConfig{MaxReleaseStorageBytes: -1}},
		"server.drain_timeout":           {Server: ServerConfig{DrainTimeout: -1}},
		"server.max_request_body_bytes":  {Server: ServerConfig{MaxRequestBodyBytes: -1}},
		"gitea.sync_interval":            {Gitea: GiteaConfig{SyncInterval: -1}},
		"gitea.offline_grace_period":     {Gitea: GiteaConfig{OfflineGracePeriod: -1}},
	} {
		cfg.Gitea.DataNamespace = "test"
		cfg.Data.Directory = t.TempDir()
		if err := cfg.prepare(true); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestScriptIdleTimeoutDefaults(t *testing.T) {
	for _, tc := range []struct {
		scripts string
		want    time.Duration
	}{{"{}", 15 * time.Minute}, {"{idle_timeout: 0s}", 0}} {
		var cfg Config
		if err := yaml.Unmarshal([]byte("scripts: "+tc.scripts), &cfg); err != nil {
			t.Fatal(err)
		}
		cfg.Gitea.DataNamespace = "test"
		cfg.Data.Directory = t.TempDir()
		if err := cfg.prepare(true); err != nil {
			t.Fatal(err)
		}
		if got := *cfg.Scripts.IdleTimeout; got != tc.want {
			t.Fatalf("%s: got %s, want %s", tc.scripts, got, tc.want)
		}
	}
}
