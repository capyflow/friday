# 双端应用更新方案（更新源可插拔）

> 状态：设计稿；**桌面端已闭环**（发布清单、内核检查/下载、应用菜单入口、下载进度、
> 自动替换与失败回滚）。安卓安装桥与移动端更新入口待做。目标：桌面端（Tauri + Go
> 内核，macOS）与 Android 壳都能在应用内检查、下载、安装新版本；更新源做成 Provider，
> 当前托管在 GitHub Release，后续换 S3/对象存储只改配置，不改客户端。

## 一、结论

1. **客户端只认「更新源 Provider」**：Provider 把不同托管方（GitHub Release、S3/OSS/CDN、
   自建静态站）归一化成同一份 `latest.json` 清单；版本比较、下载、校验、安装与托管方无关。
   首个实现是 `github://capyflow/friday`。
2. **检查、下载、校验放进 Go 内核**（新包 `internal/update`），桌面与手机页面共用同一套
   API 与状态机。真正的「装」是操作系统动作，交给各自的壳：
   - **macOS**：壳拉起一次性脚本；脚本等应用完全退出后挂载 dmg、替换 `Friday.app`、
     校验新版本，失败回滚，最后重新打开。
   - **Android**：页面通过 `FridayNative` 桥交给 Java；Java 下载 APK → 校验 sha256 →
     FileProvider + 系统安装器 Intent。
3. **不做静默安装**。桌面只有用户点「重启并更新」才退出；Android 必须经过系统安装器确认。
4. **首个带更新能力的版本需要手动装一次**（建议 v0.7.8），之后才能自更新。
   手机端页面本来随内核走，APK 更新只解决壳本身的变化。

## 二、现状与约束

| 项 | 现状 |
|---|---|
| 桌面形态 | Tauri v2 外壳 + Go sidecar，内核在 `.app` 内，ad-hoc 完整签名 |
| 桌面版本 | `main.version` 由 `build-release.sh --version` 注入，同时写进 `Info.plist` |
| 移动形态 | 极薄 WebView 壳，加载内核的 `/mobile`；页面随内核更新，壳很少变 |
| 移动版本 | `build.gradle` 里写死 `versionCode 1` / `versionName 1.0`，与文件名的 v0.7.x 不一致 |
| 发布资产 | `Friday_<ver>_aarch64.dmg`、`.dmg.sha256`、`Friday-mobile-v<ver>.apk` |
| 仓库 | 公开，下载资产不需要 token；GitHub API 还会返回每个资产的 sha256 digest |

设计必须绕开的三个硬约束：

1. **内核不能覆盖自己**：内核进程就在待替换的 `.app` 里，必须由一个已脱离应用进程树的
   脚本来做替换。
2. **签名链不能断**：桌面是 ad-hoc 签名，应用内下载的 dmg 不带 `com.apple.quarantine`，
   替换后可直接启动；但新包仍要过 `codesign --verify`。
3. **安卓签名必须一致**：现有 APK 是 debug 签名。换机器构建会换 debug keystore，
   系统会拒绝覆盖安装；自用阶段固定用本机 `~/.android/debug.keystore`，并备份它。

## 三、总体结构

```
桌面设置页 / 手机「关于与更新」
        │  GET /api/update?platform=…&version=…
        ▼
   Go 内核 internal/update
        │  ① 向 Provider 要统一清单（6h TTL 缓存）
        ▼
   Provider ──┬─ github://owner/repo        → GitHub Release 的 latest.json
        │     ├─ https://…/latest.json      → S3 / OSS / COS / CDN / 自建静态站
        │     └─ （未来）s3://bucket/prefix   → 需要私有读时再加 SigV4
        ▼
   统一清单 Manifest（version / notes / assets[platform] / sha256）
        │  ② 版本比较、按平台选资产、流式下载、边写边算 sha256
        ▼
   数据目录 updates/  → ③ 交给平台安装器（与 Provider 无关）
        │
        ├─ 桌面：invoke('install_update') → 壳复制脚本 → spawn → app.exit()
        │        → 脚本等 PID 退出 → 挂载 dmg → 备份/替换/校验 → open
        └─ 安卓：FridayNative.downloadAndInstall(url, sha256, version)
                 → 下载到 cache → 校验 → FileProvider → 安装器
```

分工原则不变：**网络与状态在 Go，OS 安装动作在壳**。两端的更新 UI 只是同一份状态的不同皮肤。

### 3.1 Provider 契约

```go
type Provider interface {
    Name() string
    Manifest(ctx context.Context) (*Manifest, error)
    Open(ctx context.Context, a Asset) (io.ReadCloser, error)
}
```

- `Manifest` 是唯一的跨源数据结构，字段与 `latest.json` 同构；Provider 只负责「定位清单 +
  把自家元数据映射进来」，不碰版本比较与安装。
- `Open` 默认实现是普通 HTTPS GET；私有源要加签名、Cookie 或请求头时覆盖它，核心下载器
  不感知来源。
- 资产 URL 解析规则：**绝对 URL 原样用；相对路径基于清单所在目录解析**。这样 GitHub 可以
  写带 tag 的绝对地址（不可变），S3/自建可以把 `latest.json` 与安装包放同一前缀，
  换 CDN 只换域名。

### 3.2 内置 Provider

| source | 清单位置 | 说明 |
|---|---|---|
| `github://owner/repo` | `https://github.com/owner/repo/releases/latest/download/latest.json` | 公开仓库免鉴权；资产建议写带 tag 的绝对 URL |
| `https://host/path/latest.json` | 原样 GET | S3 / OSS / COS / CDN / 自建 nginx 都归这一类；相对资产基于同目录 |
| `s3://bucket/prefix` | 预留 | v1 不引入 AWS SDK；公开读桶直接用 https 端点即可 |

### 3.3 选择与配置

```yaml
update:
  source: "github://capyflow/friday"          # 默认
  # source: "https://friday.example.com/latest.json"
```

- 一个字段决定 Provider；解析失败只记日志并禁用自动检查，不影响应用启动。
- 换源不改客户端代码、不改安装器、不改 `latest.json` 的 schema。
- 私有桶不在二进制里放 AK/SK：要么公共读，要么用预签名 URL，要么前面挂一层带 token 的代理。
- 镜像就是另一个 Provider（如 `https://mirror.example.com/friday/latest.json`），
  sha256 校验不变；非官方源建议同时开启清单签名（见「九、安全」）。

## 四、发布契约

### 4.1 清单格式

`latest.json`（由发布脚本生成，随 Release 上传）：

```json
{
  "schema": 1,
  "version": "0.7.8",
  "tag": "v0.7.8",
  "published_at": "2026-12-07T10:00:00Z",
  "notes_url": "https://github.com/capyflow/friday/releases/tag/v0.7.8",
  "notes": "本次更新……",
  "assets": {
    "darwin-aarch64": {
      "name": "Friday_0.7.8_aarch64.dmg",
      "url": "https://github.com/capyflow/friday/releases/download/v0.7.8/Friday_0.7.8_aarch64.dmg",
      "size": 10166996,
      "sha256": "a8c9c1c7…"
    },
    "android": {
      "name": "Friday-mobile-v0.7.8.apk",
      "url": "https://github.com/capyflow/friday/releases/download/v0.7.8/Friday-mobile-v0.7.8.apk",
      "size": 6470580,
      "sha256": "fea5cc25…",
      "versionCode": 708
    }
  }
}
```

要点：

- **检查不依赖 GitHub API**。GitHub Provider 只读 Release 里的 `latest.json`，没有
  60 次/小时的匿名限额，schema 也不随 API 变；清单可缓存、可镜像，两端一次取全。
- `assets.*.url` 允许绝对或相对：绝对用于 GitHub 带 tag 的不可变地址；相对用于 S3/镜像
  同前缀托管（基于清单所在目录解析）。
- 平台键沿用 Tauri 的 `darwin-aarch64` 命名（将来若改用 Tauri updater 可直接复用），
  安卓用 `android`。缺哪个平台就少写哪个键，客户端提示「本平台暂不提供自动更新」。
- `version` 不带 `v`，与 `Info.plist`、`BuildConfig.VERSION_NAME` 同口径。
- `notes` 可空；空时 UI 只显示「查看更新说明」链接。

### 4.2 版本口径

三处必须由同一次构建产生，发布前用一个脚本核对：

| 位置 | 来源 |
|---|---|
| dmg 文件名 / `Info.plist` / 内核 `--version` | `build-release.sh --version vX.Y.Z` |
| APK 文件名 / `versionName` | `android/build.sh vX.Y.Z` |
| `latest.json.version` | 发布脚本参数 |

`versionCode = major*10000 + minor*100 + patch`（0.7.8 → 708）。现有历史包都是 1，
第一次用新规则构建一定大于 1，可以正常覆盖。之后每次发版必须递增，否则系统安装器会拒绝。

### 4.3 生成与上传

新增 `scripts/release-manifest.py`：

```bash
python3 scripts/release-manifest.py v0.7.8 \
  --dmg desktop/src-tauri/target/release/bundle/dmg/Friday_0.7.8_aarch64.dmg \
  --apk android/Friday-mobile-v0.7.8.apk \
  --notes-file release-notes.md \
  --out dist/latest.json
```

脚本负责：校验文件名里含版本号、算 sha256、填 size、写 `latest.json`。
发布顺序固定为**先传资产、再传 `latest.json`、最后 publish**（或一次 `gh release create`
带齐全部资产），避免客户端读到「有清单没包」的中间态。

清单本身与 Provider 无关。以后换 S3/OSS：同一份 `latest.json`，加 `--base` 输出相对资产
路径，把「先传资产、再替换清单」的顺序照搬到桶里即可；GitHub 侧的脚本不用改。

### 4.4 安卓构建

`android/build.sh` 接受可选版本参数：

```bash
android/build.sh v0.7.8
# → gradle assembleDebug -PappVersionName=0.7.8 -PappVersionCode=708
# → 产物 android/Friday-mobile-v0.7.8.apk
```

`app/build.gradle` 改为从 properties 读，缺省 `0.0.0` / `1`。缺省只用于本地随手构建。

## 五、内核更新服务

### 5.1 接口

都走现有 `s.wrap` 鉴权（登录后可用）：

| 方法 | 路径 | 用途 |
|---|---|---|
| GET | `/api/update?platform=macos\|android&version=0.7.7&refresh=1` | 检查更新，返回清单与下载状态 |
| GET | `/api/update/apk?platform=android` | 内核同域下发安装包（浏览器直访下载用；`s.wrapMedia`，可带 `?token=`） |
| POST | `/api/update/download` | 桌面端开始下载当前平台资产 |
| DELETE | `/api/update/download` | 取消下载（可选，UI 不做也行） |

`GET` 响应形如：

```json
{
  "current": "0.7.7",
  "latest": "0.7.8",
  "available": true,
  "notes": "…",
  "notesUrl": "https://github.com/capyflow/friday/releases/tag/v0.7.8",
  "asset": { "name": "Friday_0.7.8_aarch64.dmg", "size": 10166996, "sha256": "…", "url": "…" },
  "download": { "state": "idle|downloading|ready|error", "received": 0, "total": 0, "path": "", "error": "" },
  "mode": "shell|apk|manual",
  "checkedAt": "2026-12-07T10:00:00Z",
  "stale": false
}
```

- 桌面传自己的内核版本（`s.version`）；安卓页面传 `FridayNative` 给出的壳版本。
- 缺 `version` 时只返回清单（`available: null`），用于老壳 / 浏览器降级。
- 桌面 `mode = shell`；安卓壳 `apk`；浏览器访问 `manual`（只给下载链接）。

### 5.2 检查

- Provider 用 `net/http` 拉清单，6 小时 TTL 内存缓存；`refresh=1` 强制刷新（ETag 留到需要时再加）。
- 比较版本：复用 `internal/acp` 的 `compareVersions`（或抽到公共小包），只认
  `X.Y.Z`；当前版本带 `dev-` / `dirty` 时直接返回「开发版不检查更新」。
- 最新版本不高于当前 → `available: false`，不提供「降级」。
- 网络失败时返回上次缓存并标 `stale: true`；无缓存则 `error` 文案，UI 给重试。
- 清单里的 `version` 与资产文件名中的版本不一致 → 视为清单损坏，拒绝更新。

### 5.3 下载

- 目标：`<数据目录>/updates/<version>/<asset.name>`。
- 下载到 `.part`，边写边算 sha256；完整性与大小都对上才 `rename` 成正式文件。
- 单飞：同一时刻只允许一个下载任务；重复 POST 返回当前进度。
- 进度用原子计数，`GET /api/update` 里回读；前端下载期间每 500ms 轮询，不新增长连接。
- 完成后记录 `ready` + 绝对路径。启动时清理 `updates/` 里除最近一次以外的旧目录。

### 5.4 配置与降级

更新源由 3.3 的 `update.source` 一行决定，默认 `github://capyflow/friday`。失败路径：

- Provider 解析失败 / 清单 404 / 格式不对：`/api/update` 返回 `error`，自动检查静默停用，
  应用启动与其它功能不受影响；
- 网络失败但有上次缓存：返回缓存并标 `stale: true`，UI 给「重试」；
- 测试用 `FRIDAY_UPDATE_SOURCE` 覆盖，可指向 `http://127.0.0.1:8xxx/latest.json`；
- 正式环境只接受 `github://` 与 `https://`，`http://` 仅限 `127.0.0.1` 的测试覆盖；
- 换镜像/换桶只改 `source`；sha256 校验、下载与安装流程完全不变。

## 六、macOS 安装

### 6.1 为什么先不用 tauri-plugin-updater

`docs/DESKTOP.md` 原计划是 updater 插件。它能用，但代价是：minisign 密钥对要长期保管、
每次发版多出 `.app.tar.gz` + `.sig` + Tauri 专用 `latest.json`，而且移动端仍然要另做一套。
本方案直接用已经过 `verify-macos.sh` 验收的 dmg，产物不增加，检查/下载/进度还能和手机共用。
如果自研替换脚本在真机上出现难解的问题，再切回插件；`latest.json` 的平台键已按 Tauri 命名，
切换成本主要在补 `.tar.gz` 与签名。

### 6.2 调用链

```
设置页「重启并更新」
  → kernel: 已下载完成，返回 {version, path, sha256}
  → window.__TAURI__.core.invoke('install_update', { version, dmgPath, sha256 })
  → Rust: 校验 origin / 路径 / sha256 → 复制脚本到数据目录 → spawn → app.exit(0)
  → 脚本：等进程退出 → 挂载 → 替换 → 校验 → 重开
```

Rust 命令只做四件事：

1. `check_kernel_window`（复用现有来源校验，挡住其他页面乱调）；
2. 规范化路径，必须位于 `<数据目录>/updates/` 且后缀 `.dmg`；
3. 重新算一次 sha256（10MB 很快）并与入参比对；
4. 从资源目录复制 `install-update.sh` 到数据目录后 `spawn`，再 `app.exit(0)`。

前端 invoke 后收不到返回值（应用正在退出），点击时先本地切到「正在退出并安装…」。

### 6.3 脚本状态机

脚本源文件在 `desktop/scripts/install-update.sh`，`build-release.sh` 复制到
`src-tauri/resources/` 后随包进 `.app`；运行时先复制
到数据目录再执行，避免「脚本自己所在的 bundle 被移动」导致 shell 读不到后续行。

```sh
set -eu
trap rollback ERR
wait_pid "$PID"                 # 桌面进程退出（内核随之 /quit）
mnt=$(mktemp -d)
hdiutil attach -nobrowse -readonly -mountpoint "$mnt" "$DMG"
[ -d "$mnt/Friday.app" ] || fail "dmg 里没有 Friday.app"

rm -rf "$BACKUP_DIR/Friday-$OLD.app"        # 只留最近一份备份
mv "$BUNDLE" "$BACKUP_DIR/Friday-$OLD.app"  # 同卷改名，瞬时完成
ditto "$mnt/Friday.app" "$BUNDLE"
[ "$("$BUNDLE/Contents/MacOS/friday" --version)" = "$NEW" ] || fail "版本不符"
codesign --verify --deep --strict "$BUNDLE" || fail "签名校验失败"

hdiutil detach "$mnt" >/dev/null 2>&1 || true
xattr -dr com.apple.quarantine "$BUNDLE" 2>/dev/null || true
open "$BUNDLE"
```

`rollback`：删掉半成品 bundle，把备份 `mv` 回原路径，`open` 旧版本，写日志
`<数据目录>/updates/install-<ver>.log`。挂载失败时还没动原包，直接重开即可。

### 6.4 前置检查（在壳里做，失败就不让点）

- 当前进程来自 `.app`（`current_exe` 往上两级有 `Contents/Info.plist`）；
- 目标目录可写（`/Applications` 对管理员用户通常可写；不可写时提示「把 Friday 拖进
  应用程序文件夹，或用管理员账号运行一次」）；
- 应用不在只读卷上（从 dmg 直接运行会命中这条）；
- 没有正在执行的会话任务时给普通确认；有任务时明确提示「会中断当前任务」。

### 6.5 备份与回滚

备份保留一份（上一次版本），路径 `<数据目录>/updates/backup/Friday-<旧版本>.app`。
更新成功后不删，用户要手动回滚时把新包移走、把备份 `ditto` 回去即可；下次更新时再删旧备份。
数据目录完全不动，回滚不需要迁移数据。

### 6.6 从手机远程更新桌面端

手机是电脑的遥控器：人在外面，也能把家里那台电脑上的 Friday 更新掉。

- 手机端（/mobile）⋯ 菜单「更新桌面端」：查的是**这台电脑**的版本（platform
  不传即内核运行平台 → 桌面端资产），显示当前版本、有无新版、更新说明（Markdown）
  与下载进度；
- 「远程更新电脑」调 `POST /api/update/download?remote=1`：内核把桌面端的 dmg 下到
  本机并校验，下载状态上带 `remote` 标记；
- 桌面端常驻盯着这个标记（`web/src/remote-update.js`）：就绪就自己调壳的
  `install_update`（版本 / 包路径 / 摘要都带上）替换并重启——不用人在电脑前点；
- 桌面端重启时内核也跟着重启，手机端按「移动端」那节的自动重连逻辑自己接回去。

边界：内核是桌面 App 的 sidecar，电脑上的 Friday 没开就没有内核，手机也就连不上
——远程更新只在这台电脑上的 Friday 正在运行时可用。本机下载的包不带 `remote`
标记，仍由人在「检查更新」弹窗里点「重启并更新」，不会莫名其妙自己重启。

## 七、Android 安装

### 7.1 版本与签名

- `versionCode` 按 4.2 递增；`versionName` 与 Release 版本一致。
- 保持现有 debug 签名（`~/.android/debug.keystore`）。在另一台机器构建前必须把这个文件
  带过去，否则覆盖安装会报 `INSTALL_FAILED_UPDATE_INCOMPATIBLE`，只能卸载重装。
- 将来上架或正式分发再换正式 keystore；换的那次同样需要卸载重装一次。

### 7.2 原生桥

`MainActivity` 增加（全部 `@JavascriptInterface`）：

| 方法 | 作用 |
|---|---|
| `getVersionName()` / `getVersionCode()` | 给页面判断「壳」的版本 |
| `downloadAndInstall(url, sha256, version)` | 后台下载并拉起安装器 |
| `openInstallPermissionSettings()` | 未授权「安装未知应用」时跳系统设置 |

进度通过 `webView.evaluateJavascript("window.__fridayUpdateEvent(…)", null)` 回传，
事件为 `{state, received, total, message}`。`native.js` 增加 `appVersion()`、
`installUpdate()` 与 `onUpdateEvent()` 封装，并保留 `hasNative()` 降级。

### 7.3 下载与安装

- 仅接受 `https://`；目标 `<cacheDir>/update/<version>.apk`；`HttpURLConnection` 边下边算
  sha256，完成后再比对清单里的值，不符即删文件报错。
- 校验通过后 `FileProvider.getUriForFile(...)` → `ACTION_VIEW` +
  `application/vnd.android.package-archive` + `FLAG_GRANT_READ_URI_PERMISSION`。
- 未授予安装权限时先跳 `ACTION_MANAGE_UNKNOWN_APP_SOURCES`，回来后让用户再点一次。
- 系统安装完成后进程会被杀掉；地址簿、token 都在 SharedPreferences，重开即可继续用。
- **装完自动重启**：安装器确认后系统换包并杀掉当前进程，「装完再启动」的代码根本
  不会执行。能跨越这次进程死亡的只有系统广播 `PACKAGE_ADDED`（新版本进程收得到）
  ——`UpdateRestartReceiver` 收到自己的包就延迟 2 秒用 `AlarmManager` 把主界面拉
  起来（Android 10 起后台启动 Activity 受限，直接 `startActivity` 会被拦下，表现
  为「装完了但小五没自己起来」）。
  判「是替换安装、不是首次装上」看广播里的 `EXTRA_REPLACING`：首次安装后不自动
  拉起（莫名其妙），替换安装才重启。这样**第一次从旧版升上来也能重启**——旧壳
  没有这段代码、写不了标记，但系统知道那是替换安装。新壳在拉起安装器前另写一个
  标记（`restart_after_update`），两个条件取或。
- 老壳没有这个桥方法时，页面显示「下载 APK」链接（浏览器直接下载，手动安装）。
  这个链接走内核的 `GET /api/update/apk?platform=android&token=…`（同域转发更新源
  资产），不直接指向 GitHub：内嵌 WebView 会吞 `target=_blank`，境外域名在手机上
  也可能连不上，点下去像没反应。

### 7.4 清单与权限

`AndroidManifest.xml` 增加：

```xml
<uses-permission android:name="android.permission.REQUEST_INSTALL_PACKAGES" />
<provider
    android:name="androidx.core.content.FileProvider"
    android:authorities="${applicationId}.fileprovider"
    android:exported="false"
    android:grantUriPermissions="true">
    <meta-data
        android:name="android.support.FILE_PROVIDER_PATHS"
        android:resource="@xml/file_paths" />
</provider>
```

`res/xml/file_paths.xml` 只开 `<cache-path name="update" path="update/" />`，不要开整个外部存储。

## 八、界面

### 桌面

「设置 → 关于与配置」新增：

- 应用版本（`/api/status` 增补 `version` 字段，避免多打一次接口）；
- 「检查更新」按钮；有新版时显示版本号、大小、更新说明；
- 「下载更新」→ 进度条；完成变「重启并更新」，附一句「会退出 Friday 并重启」；
- 浏览器直访（无 `__TAURI__`）时按钮退化为「前往下载」，用现有 `open_url`；
- 启动后延迟几秒检查一次（命中 6h 缓存），有新版时设置入口点一个小圆点并提示一次，
  同一版本不重复打扰。

### 移动端

- 头部右侧现有「退出登录」图标改成「⋯」菜单：「检查更新」「关于与更新」「退出登录」；
- 「检查更新」单独一项，对齐桌面端应用菜单里的「检查更新…」：当前版本、检查结论、
  更新说明（按 Markdown 渲染，与桌面同一套 `renderMD`）、新包大小、下载进度、
  下载并安装——不用先打开「关于与更新」再找；
- 「关于与更新」弹层显示：壳版本、内核版本、服务器地址；
- 有新版时弹层里显示版本与说明，按钮「下载并安装」；下载中显示进度，完成后自动拉起系统安装器；
- 「更新桌面端」单独一项：远程更新**电脑**上的 Friday（见 6.6）——人在外面
  也能把家里的电脑更新掉；查的是那台电脑的版本与更新说明；
- 装完**自动重启**小五（见 7.3），重启后自动连回上次的服务地址：
  - 壳侧记住地址（SharedPreferences `server_addr`），启动时自动打开；
  - 首屏连不上先退避重试（1s/2s/4s/8s/16s），都失败才给离线页；
  - 离线壳（service worker）接管时页面照样能开、只是接口连不上——这层壳的重试不
    触发，由前端自己重连（2s/4s/8s，之后 15s 一遍，约 4.5 分钟），服务器一恢复，
    页面自己回到主界面，不用人管；
- 下载失败/无权限时给可操作的文案（重试 / 去授权 / 浏览器下载）；
- 浏览器访问时只显示「下载 APK」链接，并说明「浏览器里不能自动安装」；下载走内核
  同域代理（`/api/update/apk`），不从页面直接跳境外域名。

两端共用 `web/src/update.js`（状态与请求），UI 各写各的皮肤。

## 九、安全

更新通道是唯一能远程替换可执行文件的地方，按最小必要做：

1. **传输**：清单与资产都走 HTTPS；资产 URL 只接受 `https://`。
2. **完整性**：清单里的 `sha256` 必须校验，下载与安装前各校验一次（壳侧再算一次）。
3. **来源**：Tauri 命令校验窗口 origin 与路径前缀；Android 桥只接受清单给出的 URL
   （页面不得传入任意本地文件路径）。
4. **降级保护**：只安装高于当前版本的包；清单版本与文件名不一致直接拒绝。
5. **可选加固**：仓库被入侵是最大残余风险。后续可用 ed25519 对 `latest.json` 原文签名，
   公钥编译进内核，发布时生成 `latest.json.sig`；客户端验签后再解析。密钥离线保存，
   丢失只影响自动更新（回退手动安装）。第一阶段先不做，接口字段预留 `signature`。
6. **不做**：不执行清单里的任意命令/脚本，不信任 `notes` 里的 HTML，不在更新流程里提权
   （`osascript ... with administrator privileges` 明确不做，权限不足就报错让用户处理）。

## 十、发布流程改动

发版命令从三步变成四步（仍在本机执行）：

```bash
git tag v0.7.8
desktop/scripts/build-release.sh --version v0.7.8 --skip-icon
android/build.sh v0.7.8
python3 scripts/release-manifest.py v0.7.8 --dmg … --apk … --notes-file release-notes.md --out dist/latest.json

# 先建草稿，资产传齐再发布：避免客户端在中间态读到「有清单没包」
gh release create v0.7.8 --draft --notes-file release-notes.md \
  dist/latest.json \
  desktop/…/Friday_0.7.8_aarch64.dmg \
  desktop/…/Friday_0.7.8_aarch64.dmg.sha256 \
  android/Friday-mobile-v0.7.8.apk
gh release edit v0.7.8 --draft=false
```

发布是原子动作：草稿变正式的那一刻 `releases/latest` 才切过去；之后补传或替换资产用
`gh release upload --clobber`，同时重新生成并上传 `latest.json`。

`AGENTS.md` 的「发版速查」同步改为四个资产，并补一句：**先确认 `latest.json` 里的
sha256 与实际上传文件一致**（脚本已算，人工抽查一次）。

## 十一、落地顺序

**P0 版本口径（先把地基打平，独立可验证）**

- `internal/admin`：`/api/status` 返回 `version`；
- `android/app/build.gradle` + `android/build.sh`：可注入 versionName/versionCode，产物改名；
- `scripts/release-manifest.py` + 发布文档（已完成）；
- 验收：构建出的 dmg / APK / 清单版本三处一致。

**P1 内核更新服务（桌面与手机共用）**

- `internal/update`：Provider 接口与注册表，先实现 `github` 与 `static`（https 清单）；
- 核心：清单校验、版本比较、资产选择、下载、sha256、缓存、进度；Provider 只负责定位与取流；
- `internal/admin/update.go` + 路由；单元测试覆盖版本比较、平台选择、sha 不符、清单损坏；
- Provider 一致性测试：同一份 fixture 清单分别喂给两个实现，覆盖相对/绝对资产 URL、
  平台缺失、非 https 拒绝；
- 验收：`curl` 能拿到真实 Release 的清单；用本地 HTTP 清单跑通下载与校验。

**P2 桌面安装（已完成：下载进度 + 替换脚本 + 回滚）**

- `resources/install-update.sh`；`tauri.conf.json` 的 `resources` 加一项；
- Rust `install_update` 命令 + capabilities 权限；
- `AboutSection.vue` 更新面板 + `web/src/update.js`；
- 验收：在真机 v0.7.7 上装 v0.7.8；再故意让 ditto 失败，确认回滚能打开旧版。

**P3 安卓安装**

- `MainActivity` 桥 + FileProvider + 权限；`native.js` / 移动端弹层；
- 验收：旧 APK（versionCode 1）升到新包；确认地址簿与登录态保留；拒绝安装权限时的引导。

**P4 加固（可选）**

- ed25519 清单签名；更新失败日志入口；资产代理；发布前自动核对脚本。

## 十二、验证清单

- 版本比较：`0.7.7 < 0.7.8`、`0.7.10 > 0.7.9`、`dev-abc` 跳过、相等不提示。
- 清单：缺平台键、sha 不符、size 不符、版本与文件名不符、404/超时。
- 下载：断网中断后重试；并发点两次只跑一个任务；磁盘写满报错。
- 桌面：`/Applications` 可写与不可写；从 dmg 直接运行被拒；有任务时的提示；备份存在时再次更新。
- 安卓：未授权安装权限；下载中切后台；安装后重开登录态；从浏览器手动装。
- 回滚：新包损坏时旧版能自动回来，且数据目录未被改动。

## 十三、风险与备选

| 风险 | 处理 |
|---|---|
| `/Applications` 不可写 | 前置检查并给出人话提示；不引入提权 |
| 脚本替换后 Gatekeeper 拦截 | 应用内下载不带 quarantine；仍失败则提示用户首次放行 |
| 安卓签名不一致 | 固定 debug keystore 并备份；换签名的那次明确要求卸载重装 |
| GitHub 不可达/慢 | 换一个 `update.source` 即可（镜像 / S3 / 自建），sha256 仍兜底 |
| 自研脚本踩坑 | 备选是 tauri-plugin-updater：补 `.app.tar.gz`/`.sig`/Tauri 版 `latest.json`，移动端逻辑不变 |

## 十四、暂不做

- 增量更新（bsdiff）——包只有 10MB，收益不抵复杂度；
- S3 私有桶的 SigV4 签名——v1 用公开读或预签名 URL；真需要再加 `s3://` Provider；
- 静默自动安装——桌面与安卓都要求用户确认；
- iOS / Windows / Linux 的安装器——清单与内核服务已留位置，只补壳；
- 自动发布 CI——当前仍是本机发版，等流程稳定再谈；
- 内核独立更新——内核在 `.app` 内，整包替换已经覆盖。
