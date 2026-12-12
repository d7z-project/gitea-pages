# Gitea Pages v2

[English](README.md) · [站点示例](examples/README.md) · [Goja API](examples/js/README.md) · [服务端配置](configs/gitea-pages.example.yaml)

从 Gitea 发布静态站点和 JavaScript HTTP 服务。Pages 拉取带版本的站点制品，在本地提供访问，并向 Gitea 回报当前生效的版本和域名。

## 快速开始

在解压后的发布包中运行内置示例。使用源码时，先安装 Go 1.27 或更高版本，在仓库根目录执行 `make pages-preview gitea-pages`。

```sh
./pages-preview -dir examples/js/hello-world -watch
```

打开 [localhost:8080](http://localhost:8080/) 或 8080 端口的转发地址。`/` 提供静态首页，`/hello` 由 Goja 处理。修改文件后预览自动重载，校验失败时继续提供上次可用版本。

预览可独立于 Gitea 运行。它接受任意 Host，允许脚本访问本机和私网，适合在受信任的开发环境中运行可信代码。

## 发布站点

纯静态站点只需一个 `index.html`。要同时提供静态文件和脚本服务，将公开文件放在 `public/`，在站点根目录创建 `.pages.yaml`。

```yaml
version: 1
services:
  api:
    runtime: goja
    entry: app/index.js
routes:
  - path: /api
    service: api
  - path: /
    static:
      root: public
```

在 `app/index.js` 注册处理器。访问 `/api/hello` 会返回 `{"path":"/hello"}`。

```js
serve(request => http.json({ path: request.routePath }))
```

路由按完整路径段匹配，最长路径优先。静态文件支持 HTTP 缓存，脚本响应默认使用 `Cache-Control: no-store`。Goja 支持异步处理、流式响应、SSE 和 WebSocket。

- [配置路由、回退页和缓存策略](examples/README.md#site-configuration)
- [使用请求上下文、后台任务和存储](examples/js/README.md)
- [查阅 TypeScript 声明](typescript/globals.d.ts)

## 部署服务

生产环境需要支持 [Pages 同步协议](https://github.com/go-gitea/gitea/pull/40071) 的 Gitea 实例。在 Gitea 中登记 Pages 实例，将签发的令牌保存到服务可读的文件。

```sh
cp configs/gitea-pages.example.yaml configs/gitea-pages.local.yaml
```

启动前按[配置示例](configs/gitea-pages.example.yaml)填写以下参数。

| 配置项 | 说明 |
| --- | --- |
| `gitea.url` | Gitea 地址，包含安装子路径 |
| `gitea.instance_token_file` | 实例令牌文件路径 |
| `gitea.pages_url` | 登记的 Pages 公开根地址，例如 `https://pages.example.net` |
| `gitea.data_namespace` | 脚本数据后端中标识该 Gitea 来源的固定名称 |
| `data.directory` | 供此 Pages 实例独占的本地目录 |

```sh
./gitea-pages -config configs/gitea-pages.local.yaml
```

为 `*.pages.example.net` 配置通配 DNS，并为每个自定义域名配置 DNS。由反向代理处理 TLS，保留公网 Host，在 `server.trusted_proxies` 中填入可信代理的地址，以采信其转发报头。

| 站点 | 访问地址 |
| --- | --- |
| 仓库 `docs/site` | `https://docs.pages.example.net/site/` |
| 所有者站点 `docs/.pages` | `https://docs.pages.example.net/` |
| 已获授权的自定义域名 `www.example.org` | `https://www.example.org/` |

更新失败时，仍获授权的地址继续提供上次可用版本。异常退出或超过离线服务期限后，Pages 会先同步再恢复站点。

### 运维

| 类别 | 配置与行为 |
| --- | --- |
| 健康与状态 | 可选的回环管理端口提供 `/live`、`/ready` 和 `/status`。通过 `sites` 查看站点发布结果，通过 `scripts` 查看实例池用量和内存压力。 |
| 存储 | `data.max_release_storage_bytes` 限制已安装制品和安装临时文件的磁盘占用。`server.static_cache` 控制内存文件缓存。 |
| 错误页 | `server.error_page` 指定统一的 HTML 模板。`server.assets.directory` 中的文件会公开在所有域名的 `/@gitea-pages/assets/` 下，首次同步期间也可访问。[模板示例](examples/README.md#error-pages) |
| 脚本容量 | Goja 实例共享 Go 堆，宿主缓冲配额约束在途数据。可通过 `GOMEMLIMIT` 设置进程级内存软上限。持续高压时，服务会回收空闲实例，限制新实例启动和大块缓冲申请。 |
| 共享数据 | 同一 Gitea 来源的多个实例可以分别共享 KV、文件或事件。要共享哪类资源，就为各实例配置相同的命名空间和对应的后端 URL。[后端示例](configs/gitea-pages.example.yaml) · [事件范围](examples/js/README.md#lifecycle-and-data) |

## 开发

```sh
make fmt
make test lint check-examples
make check-types  # 需要 Node.js 和 npm
make release
```

`make check-types` 检查 API 声明和服务端示例脚本。`make release` 将两个可执行文件、配置模板、指南、示例和 TypeScript 声明打包到 `dist/`。

## 许可证

项目采用 [Apache License 2.0](LICENSE)。源自 Gitea 的代码标注了 [MIT 许可声明](LICENSES/MIT.txt)。
