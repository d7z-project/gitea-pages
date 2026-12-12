package app

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/idna"
	"gopkg.d7z.net/gitea-pages/internal/artifact"
	"gopkg.d7z.net/gitea-pages/internal/script"
)

var archiveLimits = artifact.Limits{MaxTarGzBytes: 256 << 20, MaxSiteBytes: 512 << 20, MaxFileBytes: 128 << 20, MaxEntries: 20000}

type ServerConfig struct {
	Listen              string            `yaml:"listen"`
	AdminListen         string            `yaml:"admin_listen"`
	TrustedProxies      []string          `yaml:"trusted_proxies"`
	MaxRequestBodyBytes int64             `yaml:"max_request_body_bytes"`
	DrainTimeout        time.Duration     `yaml:"drain_timeout"`
	ErrorPage           string            `yaml:"error_page"`
	Assets              AssetConfig       `yaml:"assets"`
	StaticCache         StaticCacheConfig `yaml:"static_cache"`
}

type AssetConfig struct {
	Directory    string `yaml:"directory"`
	CacheControl string `yaml:"cache_control"`
}

type StaticCacheConfig struct {
	MaxEntries   int           `yaml:"max_entries"`
	MaxBytes     uint64        `yaml:"max_bytes"`
	MaxFileBytes int64         `yaml:"max_file_bytes"`
	TTL          time.Duration `yaml:"ttl"`
}

type GiteaConfig struct {
	URL                string        `yaml:"url"`
	PagesURL           string        `yaml:"pages_url"`
	InstanceTokenFile  string        `yaml:"instance_token_file"`
	DataNamespace      string        `yaml:"data_namespace"`
	SyncInterval       time.Duration `yaml:"sync_interval"`
	OfflineGracePeriod time.Duration `yaml:"offline_grace_period"`
}

type ScriptConfig struct {
	script.Limits       `yaml:",inline"`
	MaxInstances        int            `yaml:"max_instances"`
	IdleTimeout         *time.Duration `yaml:"idle_timeout"`
	AllowedHosts        []string       `yaml:"allowed_hosts"`
	AllowPrivateNetwork bool           `yaml:"allow_private_network"`
	KVURL               string         `yaml:"kv_url"`
	StorageURL          string         `yaml:"storage_url"`
	EventsURL           string         `yaml:"events_url"`
}

type DataConfig struct {
	Directory              string `yaml:"directory"`
	MaxReleaseStorageBytes int64  `yaml:"max_release_storage_bytes"`
}

type Config struct {
	Server  ServerConfig `yaml:"server"`
	Gitea   GiteaConfig  `yaml:"gitea"`
	Scripts ScriptConfig `yaml:"scripts"`
	Data    DataConfig   `yaml:"data"`
}

func (c *Config) prepare(preview bool) error {
	if c.Data.Directory == "" || !identity(c.Gitea.DataNamespace) {
		return errors.New("data.directory and a valid gitea.data_namespace are required")
	}
	if !preview {
		if c.Gitea.InstanceTokenFile == "" {
			return errors.New("gitea.instance_token_file is required")
		}
		root, err := validateRoot(c.Gitea.PagesURL)
		if err != nil {
			return err
		}
		c.Gitea.PagesURL = root.String()
	}
	c.Gitea.SyncInterval = cmp.Or(c.Gitea.SyncInterval, 30*time.Second)
	c.Gitea.OfflineGracePeriod = cmp.Or(c.Gitea.OfflineGracePeriod, 24*time.Hour)
	c.Server.DrainTimeout = cmp.Or(c.Server.DrainTimeout, 30*time.Second)
	c.Server.MaxRequestBodyBytes = cmp.Or(c.Server.MaxRequestBodyBytes, 64<<20)
	c.Scripts.MaxInstances = cmp.Or(c.Scripts.MaxInstances, 128)
	if c.Scripts.IdleTimeout == nil {
		c.Scripts.IdleTimeout = new(15 * time.Minute)
	}
	if err := c.Scripts.Limits.Prepare(); err != nil {
		return err
	}
	c.Data.MaxReleaseStorageBytes = cmp.Or(c.Data.MaxReleaseStorageBytes, 10<<30)
	assets := &c.Server.Assets
	if !httpguts.ValidHeaderFieldValue(assets.CacheControl) {
		return errors.New("invalid server.assets.cache_control")
	}
	assets.CacheControl = cmp.Or(strings.TrimSpace(assets.CacheControl), "public, max-age=3600, must-revalidate")
	if preview {
		assets.CacheControl = "no-cache"
	}
	cache := &c.Server.StaticCache
	cache.MaxEntries = cmp.Or(cache.MaxEntries, 4096)
	cache.MaxBytes = cmp.Or(cache.MaxBytes, 64<<20)
	cache.MaxFileBytes = cmp.Or(cache.MaxFileBytes, int64(min(cache.MaxBytes, 256<<10)))
	cache.TTL = cmp.Or(cache.TTL, 10*time.Minute)

	switch {
	case c.Gitea.SyncInterval < 0:
		return errors.New("gitea.sync_interval must be positive")
	case c.Gitea.OfflineGracePeriod < 0:
		return errors.New("gitea.offline_grace_period must be positive")
	case c.Server.DrainTimeout < 0:
		return errors.New("server.drain_timeout must be positive")
	case c.Server.MaxRequestBodyBytes < 0:
		return errors.New("server.max_request_body_bytes must be positive")
	case c.Scripts.MaxInstances < 0:
		return errors.New("scripts.max_instances must be positive")
	case *c.Scripts.IdleTimeout < 0:
		return errors.New("scripts.idle_timeout cannot be negative")
	case c.Data.MaxReleaseStorageBytes < 0:
		return errors.New("data.max_release_storage_bytes must be positive")
	case cache.MaxEntries < 0:
		return errors.New("server.static_cache.max_entries must be positive")
	case cache.MaxFileBytes < 0 || uint64(cache.MaxFileBytes) > cache.MaxBytes:
		return errors.New("server.static_cache.max_file_bytes must be positive and no larger than max_bytes")
	case cache.TTL < 0:
		return errors.New("server.static_cache.ttl must be positive")
	}
	return nil
}

// LoadConfig reads the server YAML and resolves file paths. Open applies runtime
// defaults and validates both file-based and programmatic configurations.
func LoadConfig(name string) (Config, error) {
	var c Config
	f, err := os.Open(name)
	if err != nil {
		return c, err
	}
	defer func() { _ = f.Close() }()
	if err = decodeYAML(f, 1<<20, &c); err != nil {
		return c, fmt.Errorf("%s: %w", name, err)
	}
	c.Server.Listen = cmp.Or(c.Server.Listen, "127.0.0.1:8080")
	for _, path := range []*string{&c.Server.ErrorPage, &c.Server.Assets.Directory, &c.Gitea.InstanceTokenFile, &c.Data.Directory} {
		if *path != "" && !filepath.IsAbs(*path) {
			*path = filepath.Join(filepath.Dir(name), *path)
		}
	}
	return c, nil
}

func identity(s string) bool {
	if len(s) == 0 || len(s) > 100 || s == "." || s == ".." {
		return false
	}
	for _, r := range s {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-_.", r) {
			return false
		}
	}
	return true
}

func validateRoot(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Port() != "" || u.Path != "" && u.Path != "/" {
		return nil, errors.New("invalid gitea.pages_url")
	}
	host := normalizeHost(u.Hostname())
	if host == "" || !strings.Contains(host, ".") || strings.Contains(u.Host, ":") || net.ParseIP(host) != nil {
		return nil, errors.New("gitea.pages_url requires a domain without a port")
	}
	u.Host, u.Path = host, ""
	return u, nil
}

func normalizeHost(name string) string {
	name = strings.TrimSuffix(strings.ToLower(name), ".")
	if name == "" || strings.ContainsAny(name, " /\\:@?#\r\n\t") {
		return ""
	}
	host, err := idna.Lookup.ToASCII(name)
	if err != nil {
		return ""
	}
	return host
}

func decodeYAML(r io.Reader, limit int64, dst any) error {
	input := &io.LimitedReader{R: r, N: limit + 1}
	dec := yaml.NewDecoder(input)
	dec.KnownFields(true)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra yaml.Node
	err := dec.Decode(&extra)
	if input.N == 0 {
		return fmt.Errorf("configuration exceeds %d bytes", limit)
	}
	if !errors.Is(err, io.EOF) {
		return errors.New("expected one YAML document")
	}
	return nil
}
