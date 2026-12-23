# Blogfreely

## 地址

* https://gitee.com/BigPig0/blogfreely
* https://github.com/BigPig0/blogfreely

## 说明

单二进制的博客、评论与搜索平台，用 Go 编写，数据存 SQLite。一个可执行文件即可运行完整站点：模板、样式、脚本与语言包全部编译内嵌，无外部服务依赖。

类 X 的账号即主页设计：账号与博客已合并，一个账号只有一个主页/博客，不再存在一个用户管理多个博客。用户名就是公开别名（`/{用户名}/`），账号昵称就是主页/博客名称；文章作者名直接使用该名称，评论使用账号昵称。主页可独立设置简介、主题、自定义 CSS、评论开关、游客评论与先审后发及 ActivityPub。写作支持 Markdown 与所见即所得双模式（Toast UI Editor，含 Emoji 选择器与图片直传媒体库），文章可置顶、打标签、生成拼音 slug，永久链接为 `/{用户名}/YYYY/MM/DD/{文章ID}`（按 UTC 发布日期，未发布文章按创建日期）。读者可注册登录、评论、关注账号主页、按标签/归档浏览，亦可全站或按主页搜索（带结果总数与分页）。

## 功能

* 数据模型：`users` 表合并账号与主页字段，`posts.author_id`、`follows`、`ap_*` 直接关联账号；启动时自动把旧版 `users + blogs` 数据库迁移为单表模型（schema version 2），已有账号保留其同名主页及文章归属。
* 部署：单二进制 + SQLite，模板/静态资源 `go:embed` 内嵌；`/healthz` 健康检查；支持反向代理（`X-Real-IP` / `X-Forwarded-For`）
* 写作：Markdown 渲染（goldmark）+ 消毒（bluemonday），自动 slug（含拼音，用于 API/MCP 兼容与内部唯一标识）、永久链接 `/{博客别名}/YYYY/MM/DD/{文章ID}`、旧的 `/{博客别名}/{slug}` 与改名前的历史 slug 均 301 到当前永久链接、标签、置顶、定时发布（UTC）与修订历史（每篇保留 20 版，可一键恢复）
* 评论：每个账号主页独立设置评论开关、游客评论与先审后发，支持审核、回复与删除；登录用户评论使用账号昵称；蜜罐、限流、同 IP 重复提交去重与链接农场自动转待审
* 分享与 SEO：Open Graph / Twitter Card，自动从正文首图生成分享图；文章页输出 schema.org `BlogPosting` + `BreadcrumbList` JSON-LD，首页 `WebSite` + `SearchAction`，博客页 `Blog` + `ItemList`，并带 `og:image`、语言、标签关键词、字数与相关文章/上一篇下一篇内链（CSP 内容哈希放行）；搜索页 `noindex,follow`，文章页 `max-image-preview:large`
* 订阅：邮件订阅（双确认）与 Newsletter 群发，订阅者 CSV 导出；SMTP 未启用时邮件功能自动降级
* 联邦：ActivityPub（WebFinger、NodeInfo 2.1、Actor/Outbox/Followers/Inbox、HTTP Signature）
* 账号体系：站点账号（`users`，邮箱注册/登录，每个账号一个主页）与管理后台账号（`admins`，仅用户名 + 密码、无邮箱）完全分开；独立登录页 `/admin/login`、独立会话 Cookie 与 CSRF，互不通用。管理页面使用独立后台外壳，不渲染站点页头/页脚；站点任意页面不保留通往 `/admin` 的链接，必须手动输入后台地址。
* 页面：站点名称、简介与 Logo 可在后台「设置」中配置（默认站点名 Blogfreely，Logo 留空显示站点名首字）；博客页与文章页页脚展示当前博客的名称与摘要，首页与跨博客页面展示站点信息；博客自己的文章列表不重复显示博客名/作者角标（跨博客列表与文章页保留）
* 输出：站点/博客 RSS（`feed.xml`、`rss.xml`，含全文、语言、Logo 与 `dc:creator`）、`sitemap.xml`（含图片、精确 `lastmod`、标签页）、`robots.txt`（显式放行搜索与 AI 爬虫、屏蔽后台/搜索页）、`llms.txt`（站点/博客/近期文章与接口摘要）；文章发布、更新、删除时通过 IndexNow（Bing 等）主动推送，未发布/删除同步通知；IndexNow key 持久化于站点设置 `/indexnow_key`
* API：`/api/v1` 文章与集合接口，`Authorization: Bearer <API Token>` 鉴权
* 界面：简体中文 / English，主题 default / dark / mono / paper / painkiller
* 治理：系统设置可限制每日公开注册数（默认 30）与每用户每日发帖数（默认 100）；两者填 0 表示不限，管理员手动创建的账号不计入注册上限
* 安全：argon2id 密码哈希（兼容 bcrypt 旧哈希）、CSRF 签名、会话过期清理、个人资料页查看登录设备并单独退出或一键退出其他设备、API Token 哈希存储
* 搜索：FTS5 trigram 全文索引（短中文查询自动回退 LIKE），全站与博客内搜索均分页并显示总数；查询词最多 200 字符、8 个词，避免构造过重的 SQLite 查询

## 模块

| 模块 | 说明 |
|---|---|
| `cmd/blogfreely` | 入口：`serve` / `init` / `backup` / `restore` / `standby` / `promote` / `status` / `version` 子命令 |
| `internal/app` | HTTP 路由与业务逻辑：公开页、认证、后台、评论、API、联邦、Feed、Newsletter |
| `internal/config` | JSON 配置 + `BF_*` 环境变量，默认值与校验 |
| `internal/db` | SQLite 打开与 schema（`schema.sql`，含版本表 `schema_meta`） |
| `internal/replica` | S3 快照复制（标准库 SigV4）、媒体同步、备节点拉取与恢复 |
| `internal/store` | 数据访问层（`store/content.go`、`extras.go`、`revisions.go`） |
| `internal/model` | 数据模型（User/Blog/Post/Comment/Media 等） |
| `internal/markdown` | goldmark 渲染与拼音 slug |
| `internal/security` | 密码哈希（argon2id/bcrypt）、随机 Token 与哈希 |
| `internal/federation` | ActivityPub 密钥、HTTP Signature、远端对象抓取（含签名测试） |
| `internal/mailer` | SMTP 发信（验证信、密码重置、Newsletter），TLS 模式 auto/starttls/tls/none |
| `internal/i18n` | 编译内嵌的界面语言字典（zh-CN / en） |
| `internal/webassets` | `go:embed` 内嵌模板、CSS/JS、主题与 Toast UI Editor |

## 性能与缓存

静态资源与页面走两套不同的策略，代理和 CDN 都不需要额外配置就能拿到正确行为。

* **静态资源**：模板通过 `asset` 函数给 `/static/*.css|js` 与 `/themes/*.css` 追加内容哈希（`?v=…`）。带当前哈希的 URL 返回 `Cache-Control: public, max-age=31536000, immutable`，内容变化时 URL 随之变化；不带哈希的裸路径仍只缓存 1 小时，因此旧页面不会拿到过期文件。静态资源不再下发 `bf_csrf` Cookie。
* **匿名公开页**：首页、博客页、文章页、归档、标签、无查询词的搜索页以及站点/博客 RSS、`sitemap.xml`、`llms.txt` 在内存中各保留一份渲染结果（默认 2 分钟，最多 512 页，单页上限 1 MiB，总内存硬上限 32 MiB，按 LRU 淘汰）。命中时不再查库、不再执行模板；同一页并发未命中时只渲染一次（singleflight）。搜索带 `q` 时结果页直接 `no-store` 且不进入服务端缓存，避免任意查询词撑爆内存；`utm_*` 等跟踪参数会在缓存键和渲染请求中归一化，不产生重复缓存项。
* **分范围失效**：文章与评论写入只失效该博客页面和首页/归档/标签/搜索/Feed/Sitemap 等跨博客聚合页，其他博客的缓存继续命中；站点级设置、博客创建/编辑/删除、未知写路径等仍保守地清空全部缓存。成功的写请求才会失效（HTTP 状态码 < 400），失败登录或被拒绝的请求不会清缓存；失效之前开始、之后才完成的旧渲染不会回填。响应带 `Set-Cookie` 时自动降级为 `no-store`，绝不进入共享缓存。
* **Feed 与 Sitemap**：RSS 与 `sitemap.xml` 同样返回基于内容的 `ETag` 和 `Cache-Control: public, max-age=300, s-maxage=300`，支持 `If-None-Match` 返回 `304`，并复用上述内存缓存与失效逻辑。
* **永久链接与旧链接**：文章规范地址是 `/{博客别名}/YYYY/MM/DD/{文章ID}`（UTC 发布日期，草稿或未发布文章按创建日期）；日期写错、博客别名大小写不同或同 ID 的其他日期拼写都会 301 到唯一规范地址。旧版 `/{博客别名}/{slug}` 链接与文章改名前的 slug（保存在 `post_slugs` 中）也会 301 到当前永久链接，并保留可识别的查询参数；新文章复用旧 slug 时以新文章为准，删除文章自动清理历史。页面、Feed、Sitemap、ActivityPub、API、MCP、后台预览、搜索与评论锚点统一使用该规范地址。SQLite 为定时发布、评论用户、媒体上传者等查询补充了索引；进程启动时及每 6 小时执行 `PRAGMA optimize`。
* **响应头**：可共享的页面返回 `Cache-Control: public, max-age=60, s-maxage=300`、`Vary: Cookie` 和基于内容计算的 `ETag`；浏览器一分钟内重复打开不再请求，之后带 `If-None-Match` 重新验证，命中内存缓存时直接回 `304`（约 1 ms），CDN 则按 `s-maxage` 缓存 5 分钟。注意 Cloudflare 压缩 HTML 时会丢掉 ETag，因此浏览器侧的 `max-age` 是主要收益。
* **登录态**：带会话的页面、`/admin`、`/me`、表单页和错误页一律 `no-store`，不进入共享缓存。公开页只有在整页不含访客 token 时才可缓存；某个博客开启游客评论后，该博客的文章页评论表单带 CSRF token，这类文章页会自动退回 `no-store`，其他博客不受影响。
* **CSP**：公开页的内联 JSON-LD 改用内容哈希（`'sha256-…'`）而不是每请求 nonce，这样同一 URL 对所有匿名访客字节一致；后台页面继续使用 nonce。

在 1 vCPU / 1 GB 的机器上（8 并发、本机回环），首页与文章页从缓存前的约 300 rps / 22 ms 提升到约 1300 rps / 5 ms，已接近 nginx 直接发送同一份 HTML 的水平（约 1300–2200 rps / 3 ms）。

要让 CDN 也缓存 HTML，需要一条 Cache Rule：命中公开路径时缓存，条件为请求不带 `bf_session` Cookie，缓存键包含 `bf_lang`（语言来自 Cookie）。反向代理侧不要重复添加 `Cache-Control`，否则两个值会合并成 `no-cache`，把浏览器缓存整体关掉。

## 编译

要求：Go ≥ 1.27、GCC（`go-sqlite3` 需要 CGO）。

```bash
make build      # out-of-source 构建：产出 ../build/blogfreely/blogfreely（代码根 build/blogfreely）
make install    # 安装到 $HOME/install/bin/blogfreely（可用 INSTALL_BIN= 覆盖前缀）
make test
make vet
make cover      # 运行测试并输出总覆盖率
make run        # 构建并以 blogfreely.json 为配置启动
```

Makefile 固定 `GOMAXPROCS=1 go build -p 1` 串行编译；构建产物不落在源码目录。
`.github/workflows/ci.yml` 会在每次推送和 PR 上执行格式检查、`go vet`、`go test -race` 与构建；推送 `v*` 标签时额外发布 linux/amd64 二进制及 SHA-256。

## 快速开始

```bash
# 初始化站点与管理员（管理员账号只有用户名 + 密码，无邮箱；密码至少 8 位）
./blogfreely init -site 我的博客 -username admin -password change-me

# 启动服务（默认监听 127.0.0.1:8080）
./blogfreely serve -config blogfreely.json
```

数据目录默认 `./data`（SQLite 库与媒体文件）。跳过 `init` 时，首次访问 `/setup` 也可在网页上完成初始化。

## 配置说明

配置来自 JSON 文件（`-config` 指定，默认 `blogfreely.json`，或环境变量 `$BF_CONFIG`）；文件缺失不报错，直接使用默认值。常用字段可用同名 `BF_*` 环境变量覆盖（完整列表见 `internal/config/config.go` 的 `applyEnv`）；嵌套字段采用扁平命名，例如 `backup.s3.bucket` 对应 `BF_S3_BUCKET`。管理员可在后台运行时修改的站点设置存于数据库，此文件仅为初始值。

| 字段 | 默认值 | 说明 |
|---|---|---|
| `listen` | `127.0.0.1:8080` | HTTP 监听地址 |
| `base_url` | `http://127.0.0.1:8080` | 对外访问地址，必须 `http(s)://` 开头；决定 Cookie Secure、Feed 与联邦链接 |
| `data_dir` | `./data` | 数据目录（SQLite、媒体文件） |
| `db_path` | `data_dir/blogfreely.db` | SQLite 数据库路径 |
| `site_name` / `site_description` | `Blogfreely` / … | 站点名称与描述（初始值，可在后台修改） |
| `default_language` | `zh-CN` | 界面默认语言（`zh-CN` / `en`） |
| `session_days` | `30` | 登录会话有效期（天） |
| `registration_open` | `false` | 是否开放注册 |
| `max_upload_mb` | `10` | 单个上传文件上限（MB） |
| `behind_proxy` | `false` | 仅在置于可信反向代理之后时启用；启用后信任 `X-Real-IP` / `X-Forwarded-For`，直接暴露时应保持 `false` |
| `smtp.*` | `587` / `starttls` | 发信配置；`tls_mode` 为 `auto`/`starttls`/`tls`/`none`，`auto` 与 `starttls` 都要求服务器支持 STARTTLS，不会静默降级为明文 |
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

## 备份与灾备

内置 S3 快照复制，不依赖 Litestream、rclone 或 AWS SDK。主节点定时用 `VACUUM INTO` 生成一致性 SQLite 快照，上传快照与媒体后再写 `manifest.json`；备节点只主动拉取，不提供 HTTP 服务。因此故障机无需在线也能恢复。

仅支持单主写入：同一时间只应有一个节点为 `primary`。切换前先停掉旧主节点，再在备节点执行 `promote`，避免两边同时上传。

```json
{
  "backup": {
    "enabled": true,
    "role": "primary",
    "interval_minutes": 5,
    "poll_seconds": 30,
    "retention": 14,
    "s3": {
      "endpoint": "https://s3.example.com",
      "region": "us-east-1",
      "bucket": "my-blog-backup",
      "prefix": "blogfreely",
      "access_key": "",
      "secret_key": "",
      "server_side_encryption": "",
      "virtual_host": false
    }
  }
}
```

| 字段 | 默认值 | 说明 |
|---|---|---|
| `backup.enabled` | `false` | 是否启用复制 |
| `backup.role` | `primary` | `primary` 上传；`standby` 只拉取 |
| `backup.interval_minutes` | `5` | 主节点上传间隔（分钟） |
| `backup.poll_seconds` | `30` | 备节点检查 manifest 的间隔（秒） |
| `backup.retention` | `24` | 保留的数据库快照数量 |
| `backup.s3.endpoint` | AWS 默认 | 兼容 S3 的服务地址；非回环地址必须为 `https` |
| `backup.s3.prefix` | `blogfreely` | 对象键前缀；配置为空时也回退为该值 |
| `backup.s3.server_side_encryption` | 空 | 上传时请求的加密方式，如 `AES256`；留空使用桶默认设置 |
| `backup.s3.allow_insecure` | `false` | 允许可信内网使用 `http://` 端点 |
| `backup.s3.virtual_host` | `false` | 使用 `bucket.host` 而非 `host/bucket`，IP 端点不支持 |

凭据未写入配置时读取 `AWS_ACCESS_KEY_ID`、`AWS_SECRET_ACCESS_KEY` 和 `AWS_SESSION_TOKEN`；配置字段也可用 `BF_S3_ACCESS_KEY`、`BF_S3_SECRET_KEY` 等环境变量覆盖。

常用命令：

```bash
# 主节点：serve 会按间隔自动上传；也可手动触发一次
./blogfreely backup -config blogfreely.json

# 备节点：持续拉取（backup.role 必须为 standby）
./blogfreely standby -config blogfreely.json

# 一次性恢复最新快照与媒体（重装后可先执行）
./blogfreely restore -config blogfreely.json

# 恢复指定快照，或强制覆盖本地库
./blogfreely restore -config blogfreely.json -snapshot db/20260101T000000Z-abcdef123456.db
./blogfreely restore -config blogfreely.json -force

# 故障切换：先停旧主节点，再提升备节点
./blogfreely promote -config blogfreely.json
./blogfreely serve -config blogfreely.json

# 确认要覆盖仍是 primary 的节点时才使用（会丢失上次快照之后的写入）
./blogfreely promote -config blogfreely.json -force

# 查看角色、本地库、最近一次上传/恢复与错误；-remote 读取桶内 manifest
./blogfreely status -config blogfreely.json
./blogfreely status -config blogfreely.json -remote
```

`replica-state.json` 记录最近一次成功上传或恢复的键、时间与错误，`status` 会直接显示。建议每季度做一次恢复演练：在隔离目录启动备节点、用 `restore` 拉取快照、访问文章与媒体，再删除演练目录。

`promote` 会下载最新快照并校验，然后把配置中的 `backup.role` 改为 `primary`、`backup.enabled` 改为 `true`；它只更新这两个字段（以及必要的桶名），保留配置文件里的其他内容和未知字段，也不会把环境变量里的密钥写回文件。为避免误操作，`promote` 要求 `backup.role` 为 `standby`，在仍为 `primary` 的节点上会拒绝执行；确认要强制覆盖时使用 `-force`。恢复时会校验 SHA-256、执行 SQLite `integrity_check`、`foreign_key_check`，并确认 schema 版本和关键表齐全。数据目录使用文件锁，同一目录不会被两个进程同时写入。

### 管理后台的备份与还原

日常操作都在管理后台「备份与灾备」（`/admin/backup`）完成，不需要命令行：

* **拉取备份**：「立即拉取备份」从设置中的外网站点拉取最新快照与媒体，后台
  任务执行、页面轮询进度。拉取会替换本站数据库；替换瞬间站点可能短暂不可用，
  且会话表随快照更换，可能需要重新登录（账号以外网为准）。
* **推送到远端站点（还原）**：填写目标站点地址与其还原令牌，点击「开始还原
  推送」。本站（备份节点）主动连出，把快照与缺失媒体推送到目标站点。
* **还原模式（接收备份推送）**：开启后生成还原令牌并打开导入 API，同时显示
  已接收的字节数；还原完成后由管理员手动关闭。

**公网站点重新部署还原流程**：

1. 正常部署新版本，`serve` 照常运行，通过 `/setup` 配置管理员（此时站点是空的）；
2. 管理员进入「备份与灾备」→ 开启「还原模式」，复制显示的还原令牌；
3. 到备份站点后台「备份与灾备」→ 填目标地址与还原令牌 → 点「开始还原推送」；
4. 推送完成后，到公网站点关闭还原模式即可（账号随快照恢复，用外网账号登录）。

**协议与可靠性**：主节点导出接口在开启「备份模式」后使用备份页显示的备份密钥
鉴权（`Authorization: Bearer <备份密钥>`），与管理员账号无关——
`GET /api/v1/export/snapshot`（一致性快照，`X-Snapshot-SHA256` 头校验，
支持 Range；快照按内容哈希落盘并原子发布，Range 续传期间不会变）、
`GET /api/v1/export/media-inventory`（逐文件 SHA-256 清单）、
`GET /api/v1/export/media/file?path=…`（单文件，支持 Range，拒绝路径穿越与符号链接）。
导入接口（`/api/v1/import/{status,stage,commit,abort}`）仅在还原模式开启时可访问。
命令行 `pull`、`sync-push` 优先读取数据目录下的 `sync-config.json`（后台页面保存的
目标地址与令牌），缺失时才回退旧的数据库 settings。

传输按 2 MiB 分块，接收端逐块落盘并回报偏移：中断后重试即从未完成的偏移继续
（断点续传）。接收端在 `status` 报告自身数据库 SHA-256 与媒体清单：数据库一致
时整个快照跳过；媒体按文件 SHA-256 只传缺失或变化的文件（增量传输）。快照提交
前执行与 `restore` 相同的完整校验（SHA-256、`integrity_check`、`foreign_key_check`、
schema 版本），通过后在进程内原子替换数据库（先关库句柄让 WAL 归档，避免残留
WAL 回放覆盖新数据）。应用快照后，备节点保留自身的 `sync_remote_*` 同步设置与
`restore_mode` 接收设置，不会随快照丢失。数据库按快照整体跳过、不做页级差量；
需要页级增量意味着该上 WAL 级复制了。推送方上传的是用 `VACUUM INTO` 从活库生成的
临时一致性快照（包含仍在 WAL 中已提交的事务），不会直接上传 WAL 主文件。

命令行 `pull`、`sync-push`、`sync-receive` 仍保留，用于脚本化场景（如定时器）
或 `serve` 停止时的维护窗口；它们与上述后台操作使用同一协议。

## MCP 服务

站点在 `/mcp` 提供 Model Context Protocol 服务（Streamable HTTP，JSON-RPC 2.0，
无状态），供 AI Agent 调用发布文章与评论。鉴权使用用户在「个人资料 → API 令牌」
创建的令牌，请求头 `Authorization: Bearer <令牌>`；权限与账号一致（只能操作
自己的博客/文章；评论按所属博客的评论开关与审核设置处理）。

工具：`list_blogs`、`list_posts`、`get_post`、`create_post`（Markdown，默认发布，
可传 `status: "draft"`）、`update_post`、`delete_post`、`create_comment`
（`blog` + `slug` + `content`，可带 `parent_id` 回复；评论作者为账号昵称）、`list_comments`。
管理后台账号的独立 API 令牌只能调用管理员工具 `create_user`（在「管理员账号」页创建/管理；创建站点普通账号/主页：用户名、邮箱、密码、显示昵称（即主页名）、简介、语言），不能发布文章或评论；普通站点账号的 `tools/list` 只包含站点工具，不返回 `create_user`。`list_blogs` 只返回当前站点账号自己的主页。

Agent 配置示例（支持 HTTP MCP 的客户端）：

```json
{
  "mcpServers": {
    "blogfreely": {
      "type": "http",
      "url": "https://blog.botxy.top/mcp",
      "headers": { "Authorization": "Bearer <API 令牌>" }
    }
  }
}
```

## 第三方

* go-sqlite3：SQLite 驱动（CGO，构建标签 `libsqlite3`）。https://github.com/mattn/go-sqlite3
* goldmark：Markdown 渲染。https://github.com/yuin/goldmark
* bluemonday：HTML 白名单消毒。https://github.com/microcosm-cc/bluemonday
* go-pinyin：汉字转拼音（slug）。https://github.com/mozillazg/go-pinyin
* golang.org/x/crypto：argon2id / bcrypt 密码哈希。https://pkg.go.dev/golang.org/x/crypto
* golang.org/x/net、golang.org/x/text：HTTP 工具与文本处理
* Toast UI Editor：所见即所得编辑器（内嵌 `static/vendor/toastui`）。https://github.com/nhn/tui.editor

## 部署

二进制 + 配置文件 + 数据目录三件套即可运行。建议置于可信反向代理之后（`behind_proxy: true`，并确保只有代理能访问监听端口），`base_url` 使用 HTTPS 时会话 Cookie 自动带 `Secure` 标志。存活探测使用 `GET /healthz`。

### systemd

仓库提供 `deploy/blogfreely.service`：

```bash
sudo useradd --system --home-dir /var/lib/blogfreely --shell /usr/sbin/nologin blogfreely
sudo install -m 0755 blogfreely /usr/local/bin/blogfreely
sudo install -d -o blogfreely -g blogfreely /var/lib/blogfreely
sudo install -d -m 0750 /etc/blogfreely
sudo install -m 0600 blogfreely.json /etc/blogfreely/blogfreely.json
# 配置文件与 S3/SMTP 密钥只有服务账号可读
sudo install -m 0600 /dev/null /etc/blogfreely/env
sudo chown blogfreely:blogfreely /etc/blogfreely/blogfreely.json /etc/blogfreely/env
sudo install -m 0644 deploy/blogfreely.service /etc/systemd/system/blogfreely.service
sudo systemctl daemon-reload
sudo systemctl enable --now blogfreely
```

unit 使用 `StateDirectory=blogfreely`、`ProtectSystem=strict`、`NoNewPrivileges` 等限制；配置中的 `data_dir` 建议设为 `/var/lib/blogfreely/data`。查看备份状态：

```bash
sudo -u blogfreely blogfreely status -config /etc/blogfreely/blogfreely.json
sudo -u blogfreely blogfreely status -config /etc/blogfreely/blogfreely.json -remote
journalctl -u blogfreely -f
```

手动命令需要读取同一份配置与密钥：

```bash
sudo -u blogfreely bash -c 'set -a; . /etc/blogfreely/env; set +a; blogfreely status -config /etc/blogfreely/blogfreely.json -remote'
```

### 主备两台服务器

主节点对外提供服务并按间隔上传快照；备节点只运行 `standby` 拉取快照与媒体，不监听公网端口。两台机器使用同一个桶和前缀，但各自有独立的 `data_dir`。先用独立前缀（例如 `drill`）完整演练，再切到生产前缀。

主节点 `blogfreely.json` 的关键部分：

```json
{
  "listen": "127.0.0.1:8080",
  "base_url": "https://blog.example.com",
  "data_dir": "/var/lib/blogfreely/data",
  "behind_proxy": true,
  "backup": {
    "enabled": true,
    "role": "primary",
    "interval_minutes": 5,
    "retention": 24,
    "s3": {
      "endpoint": "https://s3.example.com",
      "region": "us-east-1",
      "bucket": "blogfreely-backup",
      "prefix": "drill",
      "server_side_encryption": "AES256",
      "virtual_host": false
    }
  }
}
```

备节点只改 `role`（并保留同样的桶、前缀和 `data_dir`）：

```json
"backup": {
  "enabled": true,
  "role": "standby",
  "poll_seconds": 30,
  "retention": 24,
  "s3": { "endpoint": "https://s3.example.com", "region": "us-east-1", "bucket": "blogfreely-backup", "prefix": "drill", "server_side_encryption": "AES256", "virtual_host": false }
}
```

S3 凭据放在 `/etc/blogfreely/env`（不要在 JSON 里写密钥）：

```bash
AWS_ACCESS_KEY_ID=...
AWS_SECRET_ACCESS_KEY=...
# AWS_SESSION_TOKEN=...
```

凭据至少需要桶内前缀的 `ListBucket`、`GetObject`、`PutObject`、`DeleteObject`；多节点必须使用 NTP 同步时钟，否则 SigV4 会因时间偏差失败。备节点不需要公网入口，只需能访问 S3。

安装备节点：

```bash
sudo useradd --system --home-dir /var/lib/blogfreely --shell /usr/sbin/nologin blogfreely
sudo install -d -o blogfreely -g blogfreely /var/lib/blogfreely
sudo install -d -m 0750 /etc/blogfreely
sudo install -m 0755 blogfreely /usr/local/bin/blogfreely
sudo install -m 0600 blogfreely.json /etc/blogfreely/blogfreely.json
sudo install -m 0600 /dev/null /etc/blogfreely/env
sudo chown blogfreely:blogfreely /etc/blogfreely/blogfreely.json /etc/blogfreely/env
sudo install -m 0644 deploy/blogfreely-standby.service /etc/systemd/system/blogfreely-standby.service
# 故障切换后要用 serve，因此主节点 unit 也一并安装
sudo install -m 0644 deploy/blogfreely.service /etc/systemd/system/blogfreely.service
sudo systemctl daemon-reload
sudo systemctl enable --now blogfreely-standby
```

日常检查：

```bash
journalctl -u blogfreely-standby -f
sudo -u blogfreely bash -c 'set -a; . /etc/blogfreely/env; set +a; blogfreely status -config /etc/blogfreely/blogfreely.json'
```

切换与回切：

```bash
# 1. 确认旧主节点已停止，避免两个 primary
sudo systemctl stop blogfreely
# 2. 在备节点停止 standby（释放数据库锁），提升并启动
sudo systemctl stop blogfreely-standby
sudo -u blogfreely bash -c 'set -a; . /etc/blogfreely/env; set +a; blogfreely promote -config /etc/blogfreely/blogfreely.json'
sudo systemctl start blogfreely
```

`promote` 会把配置中的 `backup.role` 改为 `primary`。切换后只保留一个可写节点，把 DNS/反向代理指向新主节点。

原主节点恢复后，如果确认它的本地写入已被新主节点覆盖可以丢弃，先停止服务并备份旧数据目录，把配置中的 `backup.role` 改为 `standby`，再执行 `restore -force` 或直接启动 `blogfreely-standby` 拉取最新快照：

```bash
sudo systemctl stop blogfreely
sudo mv /var/lib/blogfreely/data /var/lib/blogfreely/data.pre-failover
# 将 /etc/blogfreely/blogfreely.json 的 "role": "primary" 改为 "standby"
sudo systemctl start blogfreely-standby
```

如果原主节点上有尚未复制到桶里的写入，先导出或人工合并，不要直接覆盖。

上面这套流程有对应的自动化演练，不需要真实 S3 或第二台机器也能先跑一遍：

```bash
go test -tags libsqlite3 -run TestPrimaryStandbyPromoteDrill -v ./internal/replica
```

它覆盖主节点上传、备节点恢复并校验文章/评论/媒体/用户/设置/联邦密钥、`promote` 改写配置、新主节点继续写入、旧主节点回挂为备用、以及全新节点只凭最新快照重装恢复。真实切换前仍应在两台机器上按前面的阶段完整演练一次。

S3 上传时为每个快照写入同名 `.sha256` sidecar，`manifest.json` 也记录完整 SHA-256；
`restore -snapshot <key>` 会优先用 manifest（latest）或 sidecar 校验，兼容只有对象键中
12 位哈希前缀的旧快照。对象清理（`retention`）会同时删除快照及其 `.sha256`。
媒体同步按文件大小 + ETag（单段上传的 MD5）判断是否变化，同大小但内容不同的文件也会
重新传输；本地删除的媒体会同步删除桶内对象，反向恢复时桶内不存在的本地文件也会被清理。
从主节点拉取（pull）媒体清单时同样是镜像语义：远端已删除的媒体文件会在本地移除，
`/media/` 不存在的路径返回 404 且不附带长缓存头，并拒绝符号链接与越界路径。
还原推送（push）解包媒体 tar 时也会拒绝路径穿越与符号链接。

### Docker

```bash
docker build -t blogfreely .
docker run -d --name blogfreely -p 127.0.0.1:8080:8080 \
  -v /srv/blogfreely:/data blogfreely
```

把 `blogfreely.json` 放到挂载目录，`data_dir` 使用 `/data/data`。镜像内以非 root 用户运行，数据卷需要可写。

### 反向代理

`deploy/nginx.conf` 是 Nginx 示例：TLS、`client_max_body_size`、`X-Real-IP`/`X-Forwarded-For`，并为导入/导出接口单独放宽了读写超时（大快照下载或慢速推送不会在 60 秒被代理截断）。应用自身已给 `/media/` 响应加上 `Cache-Control: public, max-age=2592000, immutable` 和沙箱 CSP，代理或 CDN 可以直接缓存而无需重复设置头；如自行配置 `proxy_cache`，请只在 `/media/` 与静态资源前缀启用。启用后把配置中的 `listen` 改为 `127.0.0.1:8080` 并设置 `behind_proxy: true`，同时用防火墙确保外部无法直连该端口。
