# Blogfreely

## 地址

* https://gitee.com/BigPig0/blogfreely
* https://github.com/BigPig0/blogfreely（与 Gitee 同步推送）

## 说明

单二进制的博客、评论与搜索平台，用 Go 编写，数据存 SQLite。一个可执行文件即可运行完整站点：模板、样式、脚本与语言包全部编译内嵌，无外部服务依赖。

多用户多博客：普通账号默认一个博客，管理员可为各账号设置博客配额。写作支持 Markdown 与所见即所得双模式（Toast UI Editor，含 Emoji 选择器与图片直传媒体库）。读者可注册登录、评论、关注博客、按标签/归档浏览，亦可全站或按博客搜索。可从 WriteFreely（文章与联邦密钥）和 Artalk（评论）迁移历史数据。

## 功能

* 部署：单二进制 + SQLite，模板/静态资源 `go:embed` 内嵌；`/healthz` 健康检查；支持反向代理（`X-Real-IP` / `X-Forwarded-For`）
* 写作：Markdown 渲染（goldmark）+ 消毒（bluemonday），自动 slug（含拼音）、标签、置顶等
* 评论：按博客独立开关，审核/回复/删除，可从 Artalk 迁移
* 订阅：邮件订阅（双确认）与 Newsletter 群发，订阅者 CSV 导出；SMTP 未启用时邮件功能自动降级
* 联邦：ActivityPub（WebFinger、NodeInfo 2.1、Actor/Outbox/Followers/Inbox、HTTP Signature），actor 路径与 WriteFreely 兼容
* 输出：站点/博客 RSS（`feed.xml`、`rss.xml`）、`sitemap.xml`、`robots.txt`
* API：`/api/v1` 文章 CRUD 与 WriteFreely 兼容的集合接口，`Authorization: Bearer <API Token>` 鉴权
* 界面：简体中文 / English，主题 default / dark / mono / paper / painkiller
* 安全：argon2id 密码哈希（兼容 bcrypt 旧哈希）、CSRF 签名、会话过期清理、API Token 哈希存储

## 模块

| 模块 | 说明 |
|---|---|
| `cmd/blogfreely` | 入口：`serve` / `init` / `migrate` / `version` 子命令 |
| `internal/app` | HTTP 路由与业务逻辑：公开页、认证、后台、评论、API、联邦、Feed、Newsletter |
| `internal/config` | JSON 配置 + `BF_*` 环境变量，默认值与校验 |
| `internal/db` | SQLite 打开与 schema（`schema.sql`，含版本表 `schema_meta`） |
| `internal/store` | 数据访问层（`store/content.go`、`extras.go`） |
| `internal/model` | 数据模型（User/Blog/Post/Comment/Media 等） |
| `internal/markdown` | goldmark 渲染与拼音 slug |
| `internal/security` | 密码哈希（argon2id/bcrypt）、随机 Token 与哈希 |
| `internal/federation` | ActivityPub 密钥、HTTP Signature、远端对象抓取（含签名测试） |
| `internal/mailer` | SMTP 发信（验证信、密码重置、Newsletter），TLS 模式 auto/starttls/tls/none |
| `internal/i18n` | 编译内嵌的界面语言字典（zh-CN / en） |
| `internal/webassets` | `go:embed` 内嵌模板、CSS/JS、主题与 Toast UI Editor |

## 编译

要求：Go ≥ 1.27、GCC（`go-sqlite3` 需要 CGO）。

```bash
make build      # 产出单二进制 ./blogfreely，版本号取自 git describe
make test
make vet
make run        # 编译并以 blogfreely.json 为配置启动
```

Makefile 内固定 `GOMAXPROCS=1 go build -p 1` 串行编译，适配低内存机器；构建规则允许的 `make -j$(nproc)` 对该单目标无额外收益。

## 快速开始

```bash
# 初始化站点与管理员（密码至少 8 位）
./blogfreely init -site 我的博客 -username admin \
      -email admin@example.com -password change-me

# 启动服务（默认监听 127.0.0.1:8080）
./blogfreely serve -config blogfreely.json
```

数据目录默认 `./data`（SQLite 库与媒体文件）。跳过 `init` 时，首次访问 `/setup` 也可在网页上完成初始化。

从旧系统迁移：

```bash
blogfreely migrate -from writefreely -db /path/to/writefreely.db [-keys 密钥目录] [-dry-run]
blogfreely migrate -from artalk    -db /path/to/artalk.db    [-dry-run]
```

## 配置说明

配置来自 JSON 文件（`-config` 指定，默认 `blogfreely.json`，或环境变量 `$BF_CONFIG`）；文件缺失不报错，直接使用默认值。所有字段均有同名 `BF_*` 环境变量覆盖。管理员可在后台运行时修改的站点设置存于数据库，此文件仅为初始值。

| 字段 | 默认值 | 说明 |
|---|---|---|
| `listen` | `127.0.0.1:8080` | HTTP 监听地址 |
| `base_url` | `http://127.0.0.1:8080` | 对外访问地址，必须 `http(s)://` 开头；决定 Cookie Secure、Feed 与联邦链接 |
| `data_dir` | `./data` | 数据目录（SQLite、媒体文件） |
| `db_path` | `data_dir/blogfreely.db` | SQLite 数据库路径 |
| `site_name` / `site_description` | `Blogfreely` / … | 站点名称与描述（种子值，后台可改） |
| `default_language` | `zh-CN` | 界面默认语言（`zh-CN` / `en`） |
| `session_days` | `30` | 登录会话有效期（天） |
| `registration_open` | `false` | 是否开放注册 |
| `max_upload_mb` | `10` | 单个上传文件上限（MB） |
| `behind_proxy` | `true` | 反向代理部署，取 `X-Real-IP` / `X-Forwarded-For` 作为客户端 IP |
| `smtp.*` | `587` / `starttls` | 发信配置；`enabled=false` 时验证信、密码重置、Newsletter 降级 |
| `federation.enabled` | `true` | ActivityPub 联邦开关；`software` 为 NodeInfo 上报的软件标识 |

最小配置示例：

```json
{
  "listen": "127.0.0.1:8080",
  "base_url": "https://blog.example.com",
  "data_dir": "./data",
  "site_name": "我的博客",
  "smtp": { "enabled": false },
  "federation": { "enabled": true, "software": "blogfreely" }
}
```

常用环境变量：`BF_CONFIG`、`BF_LISTEN`、`BF_BASE_URL`、`BF_DATA_DIR`、`BF_DB_PATH`、`BF_SITE_NAME`、`BF_DEFAULT_LANGUAGE`、`BF_REGISTRATION_OPEN`、`BF_BEHIND_PROXY`、`BF_SESSION_DAYS`、`BF_MAX_UPLOAD_MB`、`BF_SMTP_ENABLED/HOST/PORT/USERNAME/PASSWORD/FROM/FROM_NAME/TLS_MODE`、`BF_FEDERATION_ENABLED`、`BF_DEBUG=1`（调试日志）。

## 第三方

* go-sqlite3：SQLite 驱动（CGO，构建标签 `libsqlite3`）。https://github.com/mattn/go-sqlite3
* goldmark：Markdown 渲染。https://github.com/yuin/goldmark
* bluemonday：HTML 白名单消毒。https://github.com/microcosm-cc/bluemonday
* go-pinyin：汉字转拼音（slug）。https://github.com/mozillazg/go-pinyin
* golang.org/x/crypto：argon2id / bcrypt 密码哈希。https://pkg.go.dev/golang.org/x/crypto
* golang.org/x/net、golang.org/x/text：HTTP 工具与文本处理
* Toast UI Editor：所见即所得编辑器（内嵌 `static/vendor/toastui`）。https://github.com/nhn/tui.editor

## 部署

二进制 + 配置文件 + 数据目录三件套即可运行。建议置于反向代理之后（`behind_proxy: true`），`base_url` 使用 HTTPS 时会话 Cookie 自动带 `Secure` 标志。存活探测使用 `GET /healthz`。
