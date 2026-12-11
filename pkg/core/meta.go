package core

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/gobwas/glob"
	"go.yaml.in/yaml/v3"
	"gopkg.d7z.net/middleware/kv"
	"gopkg.d7z.net/middleware/tools"

	"github.com/pkg/errors"
)

type ServerMeta struct {
	Backend
	Domain string
	Alias  *DomainAlias

	client         *http.Client
	cache          *tools.KVCache[PageMetaContent]
	refresh        time.Duration
	refreshSem     chan struct{}
	enabledFilters map[string]struct{}
	updatesMu      sync.Mutex
	updates        map[string]*metaUpdate
	updateHub      *RepoUpdateHub
}

type metaUpdate struct {
	done chan struct{}
	meta *PageMetaContent
	err  error
}

// PageConfig 配置

type PageMetaContent struct {
	CommitID     string    `json:"commit_id"`     // 提交 COMMIT ID
	LastModified time.Time `json:"last_modified"` // 上次更新时间
	IsPage       bool      `json:"is_page"`       // 是否为 Page
	Private      bool      `json:"private"`       // 是否私有页面
	ErrorMsg     string    `json:"error"`         // 错误消息 (作为 500 错误日志暴露至前端)
	RefreshAt    time.Time `json:"refresh_at"`    // 下次刷新时间

	Alias    []string     `json:"alias"`    // alias
	Filters  []Filter     `json:"filters"`  // 路由消息
	Security PageSecurity `json:"security"` // 页面安全策略
}

func NewEmptyPageMetaContent() *PageMetaContent {
	return &PageMetaContent{
		IsPage:    false,
		RefreshAt: time.Now(),
		Security:  DefaultPageSecurity(),
		Filters: []Filter{
			{
				Path:   "**",
				Type:   "404",
				Params: map[string]any{},
			},
			{ // 默认阻塞
				Path:   ".git/**",
				Type:   "block",
				Params: map[string]any{},
			},
			{ // 默认阻塞
				Path:   ".pages.yaml",
				Type:   "block",
				Params: map[string]any{},
			},
		},
	}
}

func (m *PageMetaContent) String() string {
	marshal, _ := json.Marshal(m)
	return string(marshal)
}

func NewServerMeta(
	client *http.Client,
	backend Backend,
	domain string,
	alias *DomainAlias,
	cache kv.KV,
	ttl time.Duration,
	refresh time.Duration,
	refreshConcurrent int,
	enabledFilters []string,
	updateHub *RepoUpdateHub,
) *ServerMeta {
	if refreshConcurrent <= 0 {
		refreshConcurrent = 16
	}
	return &ServerMeta{
		Backend:        backend,
		Domain:         domain,
		Alias:          alias,
		client:         client,
		cache:          tools.NewCache[PageMetaContent](cache, "meta", ttl),
		refresh:        refresh,
		refreshSem:     make(chan struct{}, refreshConcurrent),
		enabledFilters: toNameSet(enabledFilters),
		updates:        make(map[string]*metaUpdate),
		updateHub:      updateHub,
	}
}

func toNameSet(items []string) map[string]struct{} {
	result := make(map[string]struct{}, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		result[item] = struct{}{}
	}
	return result
}

func (s *ServerMeta) GetMeta(ctx context.Context, owner, repo string) (*PageMetaContent, error) {
	key := fmt.Sprintf("%s/%s", owner, repo)
	if cache, found, _ := s.cache.Load(ctx, key); found {
		if time.Now().After(cache.RefreshAt) {
			if s.refresh == 0 {
				return s.waitForMetaUpdate(ctx, owner, repo)
			}
			s.triggerMetaRefresh(owner, repo)
		}
		if cache.IsPage {
			return &cache, nil
		}
		return nil, os.ErrNotExist
	}
	return s.waitForMetaUpdate(ctx, owner, repo)
}

func (s *ServerMeta) waitForMetaUpdate(ctx context.Context, owner, repo string) (*PageMetaContent, error) {
	update := s.getOrStartMetaUpdate(owner, repo)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-update.done:
		if update.err != nil {
			return nil, update.err
		}
		return update.meta, nil
	}
}

func (s *ServerMeta) triggerMetaRefresh(owner, repo string) {
	key := fmt.Sprintf("%s/%s", owner, repo)
	s.updatesMu.Lock()
	if _, ok := s.updates[key]; ok {
		s.updatesMu.Unlock()
		return
	}
	select {
	case s.refreshSem <- struct{}{}:
	default:
		s.updatesMu.Unlock()
		return
	}
	update := &metaUpdate{done: make(chan struct{})}
	s.updates[key] = update
	s.updatesMu.Unlock()

	go func() {
		defer func() { <-s.refreshSem }()
		s.runMetaUpdate(owner, repo, update)
	}()
}

func (s *ServerMeta) getOrStartMetaUpdate(owner, repo string) *metaUpdate {
	key := fmt.Sprintf("%s/%s", owner, repo)
	s.updatesMu.Lock()
	if update, ok := s.updates[key]; ok {
		s.updatesMu.Unlock()
		return update
	}
	update := &metaUpdate{done: make(chan struct{})}
	s.updates[key] = update
	s.updatesMu.Unlock()

	go s.runMetaUpdate(owner, repo, update)
	return update
}

func (s *ServerMeta) runMetaUpdate(owner, repo string, update *metaUpdate) {
	key := fmt.Sprintf("%s/%s", owner, repo)
	defer func() {
		if recovered := recover(); recovered != nil {
			update.meta = nil
			update.err = fmt.Errorf("panic while refreshing page metadata: %v", recovered)
			slog.Error("panic while refreshing page metadata", "owner", owner, "repo", repo,
				"panic", recovered, "stack", string(debug.Stack()))
		}
		s.updatesMu.Lock()
		delete(s.updates, key)
		s.updatesMu.Unlock()
		close(update.done)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()

	update.meta, update.err = s.refreshMeta(ctx, owner, repo)
}

func (s *ServerMeta) refreshMeta(ctx context.Context, owner, repo string) (*PageMetaContent, error) {
	key := fmt.Sprintf("%s/%s", owner, repo)
	// 再次检查缓存
	if cache, found, _ := s.cache.Load(ctx, key); found && time.Now().Before(cache.RefreshAt) {
		if cache.IsPage {
			return &cache, nil
		}
		return nil, os.ErrNotExist
	}

	rel := NewEmptyPageMetaContent()
	info, err := s.Meta(ctx, owner, repo)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			rel.IsPage = false
			rel.RefreshAt = time.Now().Add(s.refresh)
			_ = s.cache.Store(ctx, key, *rel)
		}
		return nil, err
	}
	vfs := NewPageVFS(s.Backend, owner, repo, info.ID)
	rel.CommitID = info.ID
	rel.LastModified = info.LastModified
	rel.RefreshAt = time.Now().Add(s.refresh)

	// 存在 index.html 或 .pages.yaml 任一即可视为 page 仓库
	hasIndex, _ := vfs.Exists(ctx, "index.html")
	hasConfig, _ := vfs.Exists(ctx, ".pages.yaml")
	if !hasIndex && !hasConfig {
		rel.IsPage = false
		_ = s.cache.Store(ctx, key, *rel)
		return nil, os.ErrNotExist
	}
	rel.IsPage = true
	// 解析配置
	if err := s.parsePageConfig(ctx, rel, vfs); err != nil {
		rel.IsPage = false
		rel.ErrorMsg = err.Error()
		_ = s.cache.Store(ctx, key, *rel)
		return nil, err
	}
	// todo: 优化保存逻辑 ，减少写入
	if err = s.Alias.Bind(ctx, rel.Alias, owner, repo); err != nil {
		slog.Warn("alias binding error", "error", err)
		return nil, err
	}
	_ = s.cache.Store(ctx, key, *rel)
	if s.updateHub != nil {
		if err = s.updateHub.PublishUpdate(ctx, owner, repo, rel.CommitID); err != nil {
			slog.Warn("publish update event failed", "owner", owner, "repo", repo, "commit", rel.CommitID, "error", err)
		}
	}
	return rel, nil
}

func (s *ServerMeta) parsePageConfig(ctx context.Context, meta *PageMetaContent, vfs *PageVFS) error {
	defer func() {
		meta.Filters = append(meta.Filters, Filter{
			Path: "**",
			Type: "direct",
			Params: map[string]any{
				"prefix": "",
			},
		})
	}()
	alias := make([]string, 0)
	cname, err := vfs.ReadString(ctx, "CNAME")
	if cname != "" && err == nil {
		cname = strings.TrimSpace(cname)
		if al, ok := s.AliasCheck(cname); ok {
			alias = append(alias, al)
		}
	}
	data, err := vfs.ReadString(ctx, ".pages.yaml")
	if err != nil {
		slog.Debug("failed to read meta data", "error", err.Error())
		if len(alias) > 0 {
			meta.Filters = append(meta.Filters, Filter{
				Path: "**",
				Type: "redirect",
				Params: map[string]any{
					"targets": alias,
				},
			})
			meta.Alias = alias
		}
		return nil // 配置文件不存在不是错误
	}

	cfg := &PageConfig{
		Security: DefaultPageSecurity(),
	}
	if err = yaml.Unmarshal([]byte(data), cfg); err != nil {
		return errors.Wrap(err, "parse .pages.yaml failed")
	}
	ApplyPageSecurityDefaults(&cfg.Security)

	// 处理别名
	for _, item := range cfg.Alias {
		if item == "" {
			continue
		}
		if al, ok := s.AliasCheck(item); ok {
			alias = append(alias, al)
		} else {
			return fmt.Errorf("invalid alias %s", item)
		}
	}
	if len(alias) > 0 {
		meta.Filters = append(meta.Filters, Filter{
			Path: "**",
			Type: "redirect",
			Params: map[string]any{
				"targets": alias,
			},
		})
	}
	meta.Alias = alias
	meta.Private = cfg.Private
	meta.Security = cfg.Security
	// 处理自定义路由
	for _, r := range cfg.Routes {
		for _, item := range strings.Split(r.Path, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			if _, err := glob.Compile(item); err != nil {
				return errors.Wrapf(err, "invalid route glob pattern: %s", item)
			}
			if _, ok := s.enabledFilters[r.Type]; !ok {
				return fmt.Errorf("unavailable filter %q in route %q", r.Type, item)
			}
			meta.Filters = append(meta.Filters, Filter{
				Path:   item,
				Type:   r.Type,
				Params: r.Params,
			})
		}
	}
	return nil
}

var regexpHostname = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,18}$`)

func (s *ServerMeta) AliasCheck(cname string) (string, bool) {
	cname = strings.TrimSpace(cname)
	if !regexpHostname.MatchString(cname) {
		return "", false
	}

	if strings.HasSuffix(strings.ToLower(cname), strings.ToLower(s.Domain)) {
		return "", false
	}
	return cname, true
}
