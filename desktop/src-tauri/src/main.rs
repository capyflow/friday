// Friday 桌面外壳（docs/DESKTOP.md）：拉起 Go 内核 sidecar、解析 FRIDAY_ADDR
// 并导航主窗口、全局快捷键唤起 /palette 弹窗、退出时向内核 stdin 写 /quit。
// 壳保持无业务：大脑/能力全部在 Go 内核，两侧经本地 HTTP 与 stdin 通信。

#![cfg_attr(not(debug_assertions), windows_subsystem = "windows")]

use std::collections::BTreeSet;
use std::io::Write;
use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Mutex;
use std::time::Duration;

use tauri::menu::{Menu, MenuItem};
use tauri::tray::{MouseButton, MouseButtonState, TrayIconBuilder, TrayIconEvent};
use tauri::{
    Emitter, Manager, PhysicalPosition, RunEvent, WebviewUrl, WebviewWindowBuilder, WindowEvent,
};
use tauri_plugin_dialog::DialogExt;
use tauri_plugin_global_shortcut::{GlobalShortcutExt, Shortcut, ShortcutState};
#[cfg(not(target_os = "macos"))]
use tauri_plugin_notification::{NotificationExt, PermissionState};
use tauri_plugin_shell::process::{CommandChild, CommandEvent};
use tauri_plugin_shell::ShellExt;

/// 全局快捷键（Spotlight 风格弹窗），想换键改这一行（格式见 tauri-plugin-global-shortcut）。
const PALETTE_SHORTCUT: &str = "Alt+Space";
/// 快捷键弹窗尺寸（逻辑像素）：一条输入 + 一段可滚动的多轮对话。
const PALETTE_WIDTH: f64 = 680.0;
const PALETTE_HEIGHT: f64 = 420.0;
/// 退出时等内核优雅退出的时长，超时 kill 兜底。
const QUIT_GRACE: Duration = Duration::from_secs(3);
/// 内核数据目录名（系统配置目录下）。
const DATA_DIR_NAME: &str = "Friday";
/// 数据目录指针文件（系统配置目录下，记录首跑选定的数据目录；删除即重跑首导向）。
const LAUNCHER_POINTER: &str = "Friday.launcher.json";

/// 内核进程状态：服务地址、子进程句柄、退出标记、数据目录、最后一条 stderr 行。
/// child 为 None 有两种含义：内核尚未拉起，或处于 attach 模式（内核非本壳拉起，
/// 如服务实例/手动运行）——此时退出绝不向内核发 /quit（见 quit_kernel）。
struct Kernel {
    addr: Mutex<Option<String>>,
    child: Mutex<Option<CommandChild>>,
    exited: AtomicBool,
    quitting: AtomicBool,
    /// 数据目录。首装向导确认新目录后会在运行中切换，故加锁。
    data_dir: Mutex<PathBuf>,
    /// 数据目录尚未经向导确认（首装向导步骤，确认后清除）。
    needs_dir_setup: AtomicBool,
    last_stderr: Mutex<String>,
    dead_reason: Mutex<Option<String>>,
    palette_shortcut: Shortcut,
}

impl Kernel {
    fn data_dir(&self) -> PathBuf {
        self.data_dir.lock().unwrap().clone()
    }
}

#[derive(serde::Deserialize, Default)]
struct NativeNotice {
    id: String,
    text: String,
    // thread_id：这条通知归属的工作区会话（可空）。点横幅时靠它跳回那条会话，
    // 而不是停在通知页。空串 = 没有具体会话，仍然跳通知页。
    #[serde(rename = "threadId", default)]
    thread_id: String,
}

// 会话 id 与通知 id 之间的分隔符：两者都是十六进制短串，不会出现这个符号。
const THREAD_ID_SEP: &str = "|";

impl NativeNotice {
    // identifier 是这条通知在 macOS 里的唯一标识。带会话时把会话 id 拼在前面，
    // 点开时才知道该跳哪条会话。
    fn identifier(&self) -> String {
        if self.thread_id.is_empty() {
            return self.id.clone();
        }
        format!("{}{}{}", self.thread_id, THREAD_ID_SEP, self.id)
    }
}

#[derive(Default, Clone, serde::Deserialize, serde::Serialize)]
struct NativeHistory {
    enabled: bool,
    seen: BTreeSet<String>,
}

struct NativeNotifications {
    history: Mutex<NativeHistory>,
    path: PathBuf,
    load_failed: bool,
}

impl NativeNotifications {
    fn load(path: PathBuf) -> Self {
        let (history, load_failed) = match std::fs::read(&path) {
            Ok(data) => match serde_json::from_slice(&data) {
                Ok(history) => (history, false),
                Err(_) => (NativeHistory::default(), true),
            },
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => {
                (NativeHistory::default(), false)
            }
            Err(_) => (NativeHistory::default(), true),
        };
        Self {
            history: Mutex::new(history),
            path,
            load_failed,
        }
    }

    fn save(&self, history: &NativeHistory) -> Result<(), String> {
        if self.load_failed {
            return Err("系统通知记录不可用，请检查数据目录".into());
        }
        let data = serde_json::to_vec(history).map_err(|_| "无法编码系统通知记录")?;
        static NEXT_WRITE: std::sync::atomic::AtomicUsize = std::sync::atomic::AtomicUsize::new(0);
        let tmp = self.path.with_extension(format!(
            "json.tmp-{}-{}",
            std::process::id(),
            NEXT_WRITE.fetch_add(1, Ordering::SeqCst)
        ));
        let mut options = std::fs::OpenOptions::new();
        options.create_new(true).write(true);
        #[cfg(unix)]
        {
            use std::os::unix::fs::OpenOptionsExt;
            options.mode(0o600);
        }
        let mut file = options
            .open(&tmp)
            .map_err(|_| "无法创建系统通知记录临时文件")?;
        let result = (|| -> std::io::Result<()> {
            file.write_all(&data)?;
            file.sync_all()?;
            drop(file);
            std::fs::rename(&tmp, &self.path)
        })();
        if result.is_err() {
            let _ = std::fs::remove_file(&tmp);
        }
        result.map_err(|_| "无法保存系统通知记录，请检查数据目录".into())
    }

    fn enable(&self) -> Result<(), String> {
        let mut history = self.history.lock().unwrap();
        let mut next = history.clone();
        next.enabled = true;
        self.save(&next)?;
        *history = next;
        Ok(())
    }

    /// 应用内的「用户已显式开启」位（不含系统权限）。
    fn is_enabled(&self) -> bool {
        !self.load_failed && self.history.lock().unwrap().enabled
    }

    fn enabled<F>(&self, check_permission: F) -> Result<bool, String>
    where
        F: FnOnce() -> Result<bool, String>,
    {
        if self.load_failed || !self.history.lock().unwrap().enabled {
            return Ok(false);
        }
        check_permission()
    }

    // 必须同时有显式开启和现有系统权限；失败不标 seen，系统接受后才记录。
    fn dispatch<F>(&self, notice: &NativeNotice, granted: bool, send: F) -> Result<bool, String>
    where
        F: FnOnce(&NativeNotice) -> Result<(), String>,
    {
        let mut history = self.history.lock().unwrap();
        if self.load_failed || !history.enabled || !granted || history.seen.contains(&notice.id) {
            return Ok(false);
        }
        send(notice)?;
        history.seen.insert(notice.id.clone());
        self.save(&history)?;
        Ok(true)
    }
}

fn parse_native_notice(line: &str) -> Option<NativeNotice> {
    let raw = line.strip_prefix("FRIDAY_NOTICE=")?;
    if raw.len() > 64 * 1024 {
        return None;
    }
    let notice: NativeNotice = serde_json::from_str(raw).ok()?;
    if notice.id.trim().is_empty() || notice.id.len() > 256 || notice.text.trim().is_empty() {
        return None;
    }
    Some(notice)
}

fn trusted_notification_origin(label: &str, current: &str, kernel: Option<&str>) -> bool {
    if label != "main" {
        return false;
    }
    let (Ok(current), Some(kernel)) = (tauri::Url::parse(current), kernel) else {
        return false;
    };
    let Ok(kernel) = tauri::Url::parse(kernel) else {
        return false;
    };
    current.scheme() == "http"
        && kernel.scheme() == "http"
        && current.host_str() == Some("127.0.0.1")
        && kernel.host_str() == Some("127.0.0.1")
        && current.username().is_empty()
        && current.password().is_none()
        && current.origin() == kernel.origin()
}

// ---------- 登录 token 的原生持久化（桌面壳存数据目录，前端启动回填） ----------

/// token 文件：数据目录根下、0600。WebView 的 localStorage 只当运行时缓存，
/// 本文件是跨重启的冷备——端口回退随机（origin 变化）或 WebView 数据被清时，
/// 由前端 hydrateToken 从这里回填，登录态不丢。
const AUTH_TOKEN_FILE: &str = "desktop-auth-token";

/// token 身份宽松校验：三段式 JWT（header.payload.signature）+ 长度上限，
/// 防前端误写别的内容；真正的有效性由内核验签负责。
fn looks_like_session_token(token: &str) -> bool {
    token.len() <= 4096 && token.split('.').count() == 3 && !token.contains(char::is_whitespace)
}

/// 只允许内核页面读写 token：主窗口与快捷键弹窗，且当前 URL 的 origin
/// 必须与内核地址一致（防被导航到其它来源的页面窃取凭据）。
fn trusted_auth_origin(label: &str, current: &str, kernel: Option<&str>) -> bool {
    if label != "main" && label != "palette" {
        return false;
    }
    let (Ok(current), Some(kernel)) = (tauri::Url::parse(current), kernel) else {
        return false;
    };
    let Ok(kernel) = tauri::Url::parse(kernel) else {
        return false;
    };
    current.scheme() == "http"
        && kernel.scheme() == "http"
        && current.host_str() == Some("127.0.0.1")
        && kernel.host_str() == Some("127.0.0.1")
        && current.username().is_empty()
        && current.password().is_none()
        && current.origin() == kernel.origin()
}

fn auth_token_path(app: &tauri::AppHandle) -> std::path::PathBuf {
    app.state::<Kernel>().data_dir().join(AUTH_TOKEN_FILE)
}

fn check_kernel_window(app: &tauri::AppHandle, window: &tauri::WebviewWindow) -> Result<(), String> {
    let addr = app.state::<Kernel>().addr.lock().unwrap().clone();
    let current = window.url().map_err(|_| "无法确认当前窗口来源")?;
    if !trusted_auth_origin(window.label(), current.as_str(), addr.as_deref()) {
        return Err("当前窗口不能访问本地数据".into());
    }
    Ok(())
}

/// 读回登录 token；文件不存在（从未登录/已退出）返回 None。
#[tauri::command]
fn auth_get_token(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
) -> Result<Option<String>, String> {
    check_kernel_window(&app, &window)?;
    match std::fs::read_to_string(auth_token_path(&app)) {
        Ok(raw) => {
            let token = raw.trim();
            Ok(if token.is_empty() { None } else { Some(token.to_string()) })
        }
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(None),
        Err(e) => Err(format!("读取登录凭据失败：{e}")),
    }
}

/// 落盘登录 token：原子写（同目录 tmp + rename），Unix 上收紧到 0600。
#[tauri::command]
fn auth_set_token(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
    token: String,
) -> Result<(), String> {
    check_kernel_window(&app, &window)?;
    let token = token.trim();
    if !looks_like_session_token(token) {
        return Err("登录凭据格式不正确".into());
    }
    let path = auth_token_path(&app);
    if let Some(dir) = path.parent() {
        std::fs::create_dir_all(dir).map_err(|e| format!("创建数据目录失败：{e}"))?;
    }
    let tmp = path.with_extension("tmp");
    std::fs::write(&tmp, token.as_bytes()).map_err(|e| format!("写入登录凭据失败：{e}"))?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o600))
            .map_err(|e| format!("设置登录凭据权限失败：{e}"))?;
    }
    std::fs::rename(&tmp, &path).map_err(|e| format!("保存登录凭据失败：{e}"))?;
    Ok(())
}

/// 清除登录 token（退出登录/凭据失效）；不存在视为成功。
#[tauri::command]
fn auth_clear_token(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
) -> Result<(), String> {
    check_kernel_window(&app, &window)?;
    match std::fs::remove_file(auth_token_path(&app)) {
        Ok(()) => Ok(()),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => Ok(()),
        Err(e) => Err(format!("清除登录凭据失败：{e}")),
    }
}

// ---------- 前端本地偏好的原生持久化（主题/通知开关/通知去重） ----------
//
// 这些是前端自己的数据，只是借壳的磁盘跨 origin 保存：localStorage 按 origin
// 隔离，端口回退随机时会整片丢失；桌面端把快照写数据目录，启动时由
// prefs.js hydratePrefs 补齐。浏览器直访没有这层，退化为纯 localStorage。

const PREFS_FILE: &str = "desktop-prefs.json";
const PREFS_MAX_KEYS: usize = 64;
const PREFS_KEY_MAX: usize = 64;
const PREFS_VALUE_MAX: usize = 8 * 1024;

/// 偏好键白名单：只收前端自有的 friday- 前缀键；token 有独立通道，不走这里。
const AUTH_TOKEN_FILE_KEY: &str = "friday.authToken";

fn valid_pref_key(key: &str) -> bool {
    key.starts_with("friday-") && key != AUTH_TOKEN_FILE_KEY && key.len() <= PREFS_KEY_MAX
}

fn prefs_path(app: &tauri::AppHandle) -> std::path::PathBuf {
    app.state::<Kernel>().data_dir().join(PREFS_FILE)
}

/// 读回偏好快照；文件不存在（从未写过）返回空表。
#[tauri::command]
fn prefs_get(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
) -> Result<std::collections::HashMap<String, String>, String> {
    check_kernel_window(&app, &window)?;
    match std::fs::read(prefs_path(&app)) {
        Ok(raw) => serde_json::from_slice(&raw).map_err(|e| format!("偏好文件损坏：{e}")),
        Err(e) if e.kind() == std::io::ErrorKind::NotFound => {
            Ok(std::collections::HashMap::new())
        }
        Err(e) => Err(format!("读取偏好失败：{e}")),
    }
}

/// 整表落盘偏好快照：白名单 + 尺寸上限校验后原子写（同目录 tmp + rename，0600）。
#[tauri::command]
fn prefs_save(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
    prefs: std::collections::HashMap<String, String>,
) -> Result<(), String> {
    check_kernel_window(&app, &window)?;
    if prefs.len() > PREFS_MAX_KEYS {
        return Err("偏好项过多".into());
    }
    for (key, value) in &prefs {
        if !valid_pref_key(key) {
            return Err(format!("不支持的偏好键：{key}"));
        }
        if value.len() > PREFS_VALUE_MAX {
            return Err(format!("偏好值过大：{key}"));
        }
    }
    let path = prefs_path(&app);
    if let Some(dir) = path.parent() {
        std::fs::create_dir_all(dir).map_err(|e| format!("创建数据目录失败：{e}"))?;
    }
    let data = serde_json::to_vec(&prefs).map_err(|e| format!("编码偏好失败：{e}"))?;
    let tmp = path.with_extension("tmp");
    std::fs::write(&tmp, data).map_err(|e| format!("写入偏好失败：{e}"))?;
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(&tmp, std::fs::Permissions::from_mode(0o600))
            .map_err(|e| format!("设置偏好文件权限失败：{e}"))?;
    }
    std::fs::rename(&tmp, &path).map_err(|e| format!("保存偏好失败：{e}"))?;
    Ok(())
}

#[tauri::command]
async fn enable_notifications(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
) -> Result<bool, String> {
    let addr = app.state::<Kernel>().addr.lock().unwrap().clone();
    let current = window.url().map_err(|_| "无法确认当前窗口来源")?;
    if !trusted_notification_origin(window.label(), current.as_str(), addr.as_deref()) {
        return Err("当前窗口不能启用系统通知".into());
    }
    let cloned = app.clone();
    tauri::async_runtime::spawn_blocking(move || {
        if !request_native_permission(&cloned)? {
            return Ok(false);
        }
        cloned.state::<NativeNotifications>().enable()?;
        Ok(true)
    })
    .await
    .map_err(|_| "系统通知授权未完成".to_string())?
}

#[tauri::command]
async fn notifications_enabled(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
) -> Result<bool, String> {
    let addr = app.state::<Kernel>().addr.lock().unwrap().clone();
    let current = window.url().map_err(|_| "无法确认当前窗口来源")?;
    if !trusted_notification_origin(window.label(), current.as_str(), addr.as_deref()) {
        return Err("当前窗口不能查询系统通知权限".into());
    }
    let cloned = app.clone();
    tauri::async_runtime::spawn_blocking(move || {
        cloned
            .state::<NativeNotifications>()
            .enabled(|| native_permission_granted(&cloned))
    })
    .await
    .map_err(|_| "无法查询系统通知权限".to_string())?
}

/// 系统通知设置面板的深链。macOS 上此前点过「不允许」后，系统不会再弹授权框，
/// 应用内怎么点都改不了权限，只能把用户送到系统设置里；Ventura 起面板标识是
/// Notifications-Settings.extension（本机 26.5 实测落到「通知」面板）。
/// Windows 用 ms-settings；Linux 各桌面没有统一入口，返回 None 让调用方
/// 给出手动路径，不假装成功。
#[cfg(target_os = "macos")]
fn notification_settings_url() -> Option<&'static str> {
    Some("x-apple.systempreferences:com.apple.Notifications-Settings.extension")
}
#[cfg(target_os = "windows")]
fn notification_settings_url() -> Option<&'static str> {
    Some("ms-settings:notifications")
}
#[cfg(not(any(target_os = "macos", target_os = "windows")))]
fn notification_settings_url() -> Option<&'static str> {
    None
}

/// 打开系统的通知设置面板。走独立命令而不是放宽 open_url：那个命令只放行
/// http/https，是页面内容能直接调的入口，放开协议等于给它「打开任意 URL
/// scheme」的能力（file://、各家应用的自定义 scheme）。深链在这里是写死的
/// 常量，不接受前端传参。
#[tauri::command]
#[allow(deprecated)] // 与 open_url 同一取舍：本机只缓存了 shell 插件，没有 opener
async fn open_notification_settings(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
) -> Result<(), String> {
    let addr = app.state::<Kernel>().addr.lock().unwrap().clone();
    let current = window.url().map_err(|_| "无法确认当前窗口来源")?;
    if !trusted_notification_origin(window.label(), current.as_str(), addr.as_deref()) {
        return Err("当前窗口不能打开系统通知设置".into());
    }
    let url = notification_settings_url()
        .ok_or("当前系统没有统一的通知设置面板，请手动打开系统通知设置并允许 Friday")?;
    let cloned = app.clone();
    tauri::async_runtime::spawn_blocking(move || {
        cloned
            .shell()
            .open(url, None)
            .map_err(|e| format!("打开系统通知设置失败：{e}"))
    })
    .await
    .map_err(|_| "打开系统通知设置未完成".to_string())?
}

/// 用户被送到系统设置之后，前端轮询这个命令收尾：只查系统权限、不请求授权
/// （绝不弹系统框），已授权就把应用内的显式开启位落盘，重复轮询不重复写文件。
/// 启动时的 notifications_enabled 不走这里——那条链路要保持「显式开启 + 系统
/// 权限」两个条件同时成立，不能在后台悄悄把开启位置成 true。
#[tauri::command]
async fn sync_notifications(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
) -> Result<bool, String> {
    let addr = app.state::<Kernel>().addr.lock().unwrap().clone();
    let current = window.url().map_err(|_| "无法确认当前窗口来源")?;
    if !trusted_notification_origin(window.label(), current.as_str(), addr.as_deref()) {
        return Err("当前窗口不能同步系统通知权限".into());
    }
    let cloned = app.clone();
    tauri::async_runtime::spawn_blocking(move || {
        if !native_permission_granted(&cloned)? {
            return Ok(false);
        }
        let notifications = cloned.state::<NativeNotifications>();
        if !notifications.is_enabled() {
            notifications.enable()?;
        }
        Ok(true)
    })
    .await
    .map_err(|_| "系统通知权限同步未完成".to_string())?
}

/// 首装向导：弹出原生目录选择框（仅浏览选择，不落任何状态）。
/// 必须是 async 命令：同步命令在 Tauri 主线程执行，而 blocking_pick_folder
/// 会阻塞事件循环，表现为面板弹出但一直转圈、无法选择。
#[tauri::command]
async fn pick_data_dir_dialog(app: tauri::AppHandle) -> Result<Option<String>, String> {
    let current = app.state::<Kernel>().data_dir();
    Ok(pick_data_dir(&app, &current).map(|p| p.to_string_lossy().to_string()))
}

/// 首装向导应用结果：重启后的内核地址 + 目录是否实际变更。
#[derive(serde::Serialize)]
struct ApplyDirResult {
    addr: String,
    changed: bool,
}

/// 首装向导：确认数据目录。校验 → 写指针 →（必要时）迁移本次向导产生的文件
/// 并以新目录重启内核，返回新内核地址。空 path = 认可当前位置。
#[tauri::command]
async fn apply_data_dir(
    app: tauri::AppHandle,
    path: String,
) -> Result<ApplyDirResult, String> {
    tauri::async_runtime::spawn_blocking(move || apply_data_dir_blocking(&app, path))
        .await
        .map_err(|_| "应用数据目录未完成".to_string())?
}

fn apply_data_dir_blocking(app: &tauri::AppHandle, raw: String) -> Result<ApplyDirResult, String> {
    let kernel = app.state::<Kernel>();
    let current = kernel.data_dir();
    let target = if raw.trim().is_empty() {
        current.clone()
    } else {
        let picked = std::path::PathBuf::from(&raw);
        if !picked.is_absolute() {
            return Err("数据目录必须是绝对路径".into());
        }
        let target = effective_target(&picked);
        if looks_like_sync_drive(&target) && !confirm_sync_drive(app, &target) {
            return Err("已在同步盘提醒中取消，请重新选择".into());
        }
        if looks_like_temp_dir(&target) && !confirm_temp_dir(app, &target) {
            return Err("已在临时目录提醒中取消，请重新选择".into());
        }
        ensure_writable(&target)?;
        target
    };
    let pointer = app
        .path()
        .config_dir()
        .map_err(|_| "无法定位系统配置目录".to_string())?
        .join(LAUNCHER_POINTER);
    write_pointer(&pointer, &target)?; // 先落指针：中途崩溃下次启动也能落到所选目录
    kernel.needs_dir_setup.store(false, Ordering::SeqCst);

    if target == current {
        let addr = kernel.addr.lock().unwrap().clone().unwrap_or_default();
        return Ok(ApplyDirResult { addr, changed: false });
    }

    // 切目录：quitting 置位防止旧内核退出被误判为故障并跳错误页；
    // 停旧 → 迁移向导产生的文件 → 换目录起新 → 等地址回传。
    kernel.quitting.store(true, Ordering::SeqCst);
    drop(kernel);
    quit_kernel(app);
    migrate_fresh_files(&current, &target);
    *app.state::<Kernel>().data_dir.lock().unwrap() = target;
    spawn_kernel(app.clone());
    for _ in 0..150 {
        {
            let kernel = app.state::<Kernel>();
            if let Some(addr) = kernel.addr.lock().unwrap().clone() {
                return Ok(ApplyDirResult { addr, changed: true });
            }
            if kernel.exited.load(Ordering::SeqCst) {
                let reason = kernel.dead_reason.lock().unwrap().clone().unwrap_or_default();
                return Err(format!("切换数据目录后内核启动失败：{reason}"));
            }
        }
        std::thread::sleep(Duration::from_millis(200));
    }
    Err("切换数据目录后内核 30 秒未就绪，请重启应用并查看 friday-kernel.log".into())
}

/// 首装向导切目录：把默认目录里首启产生的文件（种子配置、账号占位等）搬到新目录。
/// 目标已有 Friday 数据时跳过（接管模式：以目标数据为准，默认目录的首启文件不带走）；
/// bin/（旧版外置内核遗留，一体包后不再产生）与日志不搬。
fn migrate_fresh_files(from: &std::path::Path, to: &std::path::Path) {
    if looks_like_friday_data(to) {
        eprintln!(
            "[外壳] 目标目录已有 Friday 数据，跳过迁移（接管模式）：{}",
            to.display()
        );
        return;
    }
    if std::fs::create_dir_all(to).is_err() {
        return;
    }
    let entries = match std::fs::read_dir(from) {
        Ok(entries) => entries,
        Err(_) => return,
    };
    const KEEP: [&str; 3] = ["bin", "logs", "friday-kernel.log"];
    for entry in entries.flatten() {
        let name = entry.file_name();
        if KEEP.iter().any(|s| *s == name) {
            continue;
        }
        let dst = to.join(&name);
        if std::fs::rename(entry.path(), &dst).is_ok() {
            continue;
        }
        // 跨卷 rename 失败退回复制+删除
        if std::fs::copy(entry.path(), &dst).is_ok() {
            let _ = std::fs::remove_dir_all(entry.path());
            let _ = std::fs::remove_file(entry.path());
        } else {
            eprintln!("[外壳] 迁移失败（保留在原目录）：{}", name.to_string_lossy());
        }
    }
}

/// 打开外部链接（仅 http/https）。桌面 WebView 默认拒绝 window.open（wry 不装
/// 新窗口处理器就直接返回 None），页面里点「授权」或聊天里的外链都得走这里，
/// 交给系统默认浏览器。浏览器直连内核时前端仍用 window.open，不经过外壳。
#[tauri::command]
#[allow(deprecated)] // 官方建议换 tauri-plugin-opener；本机只缓存了 shell，先沿用其 Rust 侧 open
fn open_url(app: tauri::AppHandle, url: String) -> Result<(), String> {
    let u = url.trim();
    if !(u.starts_with("https://") || u.starts_with("http://")) {
        return Err("只允许打开 http/https 链接".into());
    }
    app.shell()
        .open(u, None)
        .map_err(|e| format!("打开浏览器失败：{e}"))
}

/// 安装已下载的更新：校验来源、摘要与路径后，把随包脚本复制到数据目录并拉起，
/// 然后退出应用；脚本等进程结束后挂载 dmg、备份旧包、替换、校验、重开。
///
/// 只允许主窗口的内核页面调用（check_kernel_window）；安装包必须在数据目录
/// updates/ 下，且 sha256 与内核下载时记录的一致。
#[tauri::command]
fn install_update(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
    version: String,
    dmg_path: String,
    sha256: String,
) -> Result<(), String> {
    check_kernel_window(&app, &window)?;
    install_update_inner(&app, &version, &dmg_path, &sha256)
}

#[cfg(not(target_os = "macos"))]
fn install_update_inner(
    _app: &tauri::AppHandle,
    _version: &str,
    _dmg_path: &str,
    _sha256: &str,
) -> Result<(), String> {
    Err("当前平台暂不支持应用内安装".into())
}

#[cfg(target_os = "macos")]
fn install_update_inner(
    app: &tauri::AppHandle,
    version: &str,
    dmg_path: &str,
    want_sha: &str,
) -> Result<(), String> {
    use sha2::{Digest, Sha256};
    use std::os::unix::fs::PermissionsExt;

    let parts: Vec<&str> = version.split('.').collect();
    if parts.len() != 3
        || parts
            .iter()
            .any(|p| p.is_empty() || p.len() > 5 || !p.bytes().all(|b| b.is_ascii_digit()))
    {
        return Err("版本号格式不正确".into());
    }
    if want_sha.len() != 64 || !want_sha.bytes().all(|b| b.is_ascii_hexdigit()) {
        return Err("安装包摘要格式不正确".into());
    }

    let data_dir = app.state::<Kernel>().data_dir();
    let updates = data_dir.join("updates");
    std::fs::create_dir_all(&updates).map_err(|e| format!("创建更新目录失败：{e}"))?;
    let updates_canon = std::fs::canonicalize(&updates)
        .map_err(|e| format!("定位更新目录失败：{e}"))?;
    let dmg = std::fs::canonicalize(dmg_path.trim())
        .map_err(|e| format!("安装包不存在或不可读：{e}"))?;
    if !dmg.starts_with(&updates_canon) {
        return Err("安装包不在更新目录内".into());
    }
    if !dmg
        .extension()
        .and_then(|s| s.to_str())
        .map(|s| s.eq_ignore_ascii_case("dmg"))
        .unwrap_or(false)
    {
        return Err("安装包必须是 dmg".into());
    }

    let mut file = std::fs::File::open(&dmg).map_err(|e| format!("读取安装包失败：{e}"))?;
    let mut hasher = Sha256::new();
    std::io::copy(&mut file, &mut hasher).map_err(|e| format!("校验安装包失败：{e}"))?;
    let got: String = hasher
        .finalize()
        .iter()
        .map(|b| format!("{b:02x}"))
        .collect();
    if !got.eq_ignore_ascii_case(want_sha) {
        return Err("安装包校验失败".into());
    }

    let exe = std::env::current_exe().map_err(|e| format!("定位当前应用失败：{e}"))?;
    let bundle = app_bundle_from_exe(&exe).ok_or("当前不是从 .app 运行，无法自动更新")?;
    if !bundle.join("Contents/Info.plist").is_file() {
        return Err("当前应用包结构不完整".into());
    }
    let bundle_text = bundle.to_string_lossy();
    if bundle_text.contains("AppTranslocation") || bundle.starts_with("/Volumes") {
        return Err("请先把 Friday 拖到「应用程序」文件夹后再更新".into());
    }
    let parent = bundle.parent().ok_or("无法定位应用所在目录")?;
    let probe = parent.join(".friday-update-probe");
    if let Err(e) = std::fs::write(&probe, b"") {
        return Err(format!("没有权限写入 {}：{e}", parent.display()));
    }
    let _ = std::fs::remove_file(&probe);

    let resource = app
        .path()
        .resource_dir()
        .map_err(|e| format!("定位安装脚本失败：{e}"))?
        .join("resources/install-update.sh");
    if !resource.is_file() {
        return Err("安装脚本缺失，请重新安装应用".into());
    }
    let script = updates.join(format!("install-{version}.sh"));
    std::fs::copy(&resource, &script).map_err(|e| format!("复制安装脚本失败：{e}"))?;
    std::fs::set_permissions(&script, std::fs::Permissions::from_mode(0o755))
        .map_err(|e| format!("设置安装脚本权限失败：{e}"))?;

    let backup = updates.join("backup");
    std::fs::create_dir_all(&backup).map_err(|e| format!("创建备份目录失败：{e}"))?;
    let log = updates.join(format!("install-{version}.log"));

    std::process::Command::new("/bin/sh")
        .arg(&script)
        .arg(bundle)
        .arg(&dmg)
        .arg(format!("v{version}"))
        .arg(&backup)
        .arg(&log)
        .arg(std::process::id().to_string())
        .spawn()
        .map_err(|e| format!("启动安装脚本失败：{e}"))?;

    app.exit(0);
    Ok(())
}

/// 从可执行文件路径推出 .app 包路径：
/// `…/Friday.app/Contents/MacOS/friday-desktop` 要往上三级才是 `Friday.app`
/// （MacOS 目录 → Contents → 包根），少一层就会落到 Contents 上。
fn app_bundle_from_exe(exe: &std::path::Path) -> Option<std::path::PathBuf> {
    let macos = exe.parent()?;
    let contents = macos.parent()?;
    let bundle = contents.parent()?;
    if bundle.extension().and_then(|s| s.to_str()) == Some("app") {
        Some(bundle.to_path_buf())
    } else {
        None
    }
}

/// 内核状态快照：占位页主动查询用（防"就绪事件早于页面监听注册"的竞态）。
/// needs_dir_setup/dataDir 供首装向导决定进入哪个页面。
#[derive(serde::Serialize)]
struct KernelState {
    addr: Option<String>,
    dead: bool,
    reason: Option<String>,
    needs_dir_setup: bool,
    data_dir: String,
}

#[tauri::command]
fn kernel_state(state: tauri::State<Kernel>) -> KernelState {
    KernelState {
        addr: state.addr.lock().unwrap().clone(),
        dead: state.exited.load(Ordering::SeqCst),
        reason: state.dead_reason.lock().unwrap().clone(),
        needs_dir_setup: state.needs_dir_setup.load(Ordering::SeqCst),
        data_dir: state.data_dir().to_string_lossy().to_string(),
    }
}

// ---------- 数据目录解析与内核定位 ----------

#[derive(serde::Deserialize, serde::Serialize)]
struct LauncherPointer {
    #[serde(rename = "dataDir")]
    data_dir: String,
}

fn read_pointer(path: &std::path::Path) -> Option<PathBuf> {
    let raw = std::fs::read(path).ok()?;
    let pointer: LauncherPointer = serde_json::from_slice(&raw).ok()?;
    let dir = PathBuf::from(pointer.data_dir);
    if !dir.is_absolute() {
        return None;
    }
    Some(dir)
}

fn write_pointer(path: &std::path::Path, dir: &std::path::Path) -> Result<(), String> {
    let data = serde_json::to_vec(&LauncherPointer {
        data_dir: dir.to_string_lossy().to_string(),
    })
    .map_err(|_| "无法编码数据目录指针".to_string())?;
    std::fs::write(path, data).map_err(|e| format!("无法写入数据目录指针：{e}"))
}

/// 网盘同步目录特征：文件锁与半透明占位文件会拖挂数据目录，选中时须确认。
fn looks_like_sync_drive(path: &std::path::Path) -> bool {
    const MARKERS: [&str; 5] = [
        "Mobile Documents",
        "com~apple~CloudDocs",
        "OneDrive",
        "Dropbox",
        "Google Drive",
    ];
    let text = path.to_string_lossy();
    MARKERS.iter().any(|m| text.contains(m))
}

/// 系统临时目录特征：重启即清空，绝不能当数据目录（曾发生向导把数据迁进 /tmp 的事故）。
fn looks_like_temp_dir(path: &std::path::Path) -> bool {
    const PREFIXES: [&str; 4] = ["/tmp/", "/private/tmp/", "/private/var/", "/var/folders/"];
    let text = format!("{}/", path.to_string_lossy());
    PREFIXES.iter().any(|p| text.starts_with(p))
}

/// 已有 Friday 数据的特征文件（首装种子与「接管已有数据」的判断依据）。
fn looks_like_friday_data(dir: &std::path::Path) -> bool {
    dir.join("config.yaml").is_file()
        || dir.join("friday-kernel.log").is_file()
        || dir.join("bin").exists()
}

/// 把用户在目录选择框里选中的路径收敛成实际数据目录：
/// 不存在/空目录 → 原样；已有 Friday 数据 → 原样（接管）；其它非空 → 收进其下 Friday 子目录。
fn effective_target(picked: &std::path::Path) -> PathBuf {
    let is_empty = std::fs::read_dir(picked).map(|mut entries| entries.next().is_none());
    match is_empty {
        Ok(true) | Err(_) => picked.to_path_buf(),
        Ok(false) => {
            if looks_like_friday_data(picked) {
                picked.to_path_buf()
            } else {
                picked.join(DATA_DIR_NAME)
            }
        }
    }
}

fn ensure_writable(dir: &std::path::Path) -> Result<(), String> {
    std::fs::create_dir_all(dir).map_err(|e| format!("无法创建目录 {}：{e}", dir.display()))?;
    let probe = dir.join(".friday-write-probe");
    std::fs::write(&probe, b"ok").map_err(|e| format!("目录不可写 {}：{e}", dir.display()))?;
    let _ = std::fs::remove_file(&probe);
    Ok(())
}

fn pick_data_dir(
    app: &tauri::AppHandle,
    default_dir: &std::path::Path,
) -> Option<std::path::PathBuf> {
    app.dialog()
        .file()
        .set_title("选择 Friday 数据目录")
        .set_directory(default_dir)
        .blocking_pick_folder()
        .and_then(|picked| picked.into_path().ok())
}

fn confirm_sync_drive(app: &tauri::AppHandle, dir: &std::path::Path) -> bool {
    app.dialog()
        .message(format!(
            "{} 位于网盘同步目录，可能出现文件锁与性能问题。\n仍要使用这个位置吗？",
            dir.display()
        ))
        .title("同步盘提醒")
        .buttons(tauri_plugin_dialog::MessageDialogButtons::OkCancelCustom(
            "仍要使用".into(),
            "换个位置".into(),
        ))
        .blocking_show()
}

fn confirm_temp_dir(app: &tauri::AppHandle, dir: &std::path::Path) -> bool {
    app.dialog()
        .message(format!(
            "{} 位于系统临时目录，重启或系统清理后数据会全部丢失。\n仍要使用这个位置吗？",
            dir.display()
        ))
        .title("临时目录警告")
        .buttons(tauri_plugin_dialog::MessageDialogButtons::OkCancelCustom(
            "仍要使用（数据不保留）".into(),
            "换个位置".into(),
        ))
        .blocking_show()
}

/// 数据目录解析：开发覆盖（FRIDAY_DESKTOP_DATA_DIR，不落指针）→ 指针文件 →
/// 默认路径 + 首装向导标记。首装不弹原生框：目录确认放在应用内启动页
/// （index.html 在进入内核建账号页之前先确认/更换数据目录），返回值第二项
/// 即「尚未确认」。
fn resolve_data_dir(app: &tauri::AppHandle) -> Result<(PathBuf, bool), String> {
    if let Some(value) = std::env::var_os("FRIDAY_DESKTOP_DATA_DIR").filter(|v| !v.is_empty()) {
        let path = PathBuf::from(value);
        if !path.is_absolute() {
            return Err("FRIDAY_DESKTOP_DATA_DIR 必须为绝对路径".into());
        }
        return Ok((path, false));
    }
    let cfg = app
        .path()
        .config_dir()
        .map_err(|_| "无法定位系统配置目录".to_string())?;
    let default_dir = cfg.join(DATA_DIR_NAME);
    let pointer = cfg.join(LAUNCHER_POINTER);
    if let Some(dir) = read_pointer(&pointer) {
        if dir.exists() {
            return Ok((dir, false));
        }
        eprintln!(
            "[外壳] 指针指向的数据目录不存在，回退默认并重跑向导：{}",
            default_dir.display()
        );
    }
    Ok((default_dir, true))
}

/// 内核二进制：随包分发的 sidecar，落在外壳可执行文件旁边（tauri externalBin）。
/// 一体包：卸载外壳即随之删除，数据目录只存数据。改这里要同步 docs/DESKTOP.md。
fn kernel_path() -> PathBuf {
    let name = if cfg!(windows) { "friday.exe" } else { "friday" };
    std::env::current_exe()
        .expect("无法定位外壳可执行文件")
        .parent()
        .expect("外壳可执行文件必有父目录")
        .join(name)
}

/// 内核首选监听端口：固定 origin 让 localStorage 保持稳定（省一次回填），
/// 主题/偏好与登录态另有原生冷备兜底。端口被占用时退回系统分配（0）——
/// 新 origin 的 localStorage 是空的，但前端启动时从 desktop-auth-token /
/// desktop-prefs.json 回填，功能不受影响。
const PREFERRED_PORT: u16 = 47831;


fn desktop_port() -> u16 {
    match std::net::TcpListener::bind(("127.0.0.1", PREFERRED_PORT)) {
        Ok(listener) => {
            drop(listener);
            PREFERRED_PORT
        }
        Err(_) => {
            eprintln!("[外壳] 端口 {PREFERRED_PORT} 被占用，本次改用系统分配端口（登录态与偏好由原生冷备回填）");
            0
        }
    }
}

fn main() {
    tauri::Builder::default()
        .plugin(tauri_plugin_single_instance::init(|app, _args, _cwd| {
            // 防多开：再次启动 → 唤起已有主窗口。
            // 走 show_main_window：与托盘「显示 Friday」同一条路（含 webview 恢复
            // 与重绘），否则这条唤起路径还会撞上黑屏。
            if let Some(win) = app.get_webview_window("main") {
                show_main_window(&win);
            }
        }))
        .on_menu_event(|app, event| {
            // 应用菜单「检查更新…」：只把动作交给内核页面，检查/展示都在 Go+web 那侧，
            // 壳不重复实现更新逻辑（docs/APP-UPDATE.md）。
            if event.id() == "check_update" {
                show_main(app);
                let _ = app.emit("check-update", ());
            }
        })
        .plugin(tauri_plugin_shell::init())
        .plugin(tauri_plugin_dialog::init())
        .plugin(tauri_plugin_notification::init())
        .plugin(
            tauri_plugin_global_shortcut::Builder::new()
                .with_handler(|app, shortcut, event| {
                    if event.state() != ShortcutState::Pressed {
                        return;
                    }
                    if app.state::<Kernel>().palette_shortcut == *shortcut {
                        toggle_palette(app);
                    }
                })
                .build(),
        )
        .setup(|app| {
            let palette_shortcut: Shortcut = PALETTE_SHORTCUT
                .parse()
                .unwrap_or_else(|_| panic!("PALETTE_SHORTCUT 非法: {PALETTE_SHORTCUT}"));
            // 数据目录：开发覆盖（env）→ 指针文件 → 首跑目录选择（见 resolve_data_dir）。
            // 注意不要用 app_config_dir()：v2 会再拼一层 identifier，产生 com.capyflow.friday/Friday。
            let (data_dir, needs_dir_setup) = resolve_data_dir(app.handle())
                .map_err(|e| -> Box<dyn std::error::Error> { e.into() })?;
            std::fs::create_dir_all(&data_dir).expect("创建数据目录失败");
            app.manage(NativeNotifications::load(
                data_dir.join("desktop-notifications.json"),
            ));
            // macOS 必须指定前台展示委托，否则应用激活时通知只进通知中心、
            // 不弹右上角横幅（用户看到的就是"系统通知没生效"）。
            #[cfg(target_os = "macos")]
            mac_notifications::install_delegate(app.handle().clone());
            app.manage(Kernel {
                addr: Mutex::new(None),
                child: Mutex::new(None),
                exited: AtomicBool::new(false),
                quitting: AtomicBool::new(false),
                data_dir: Mutex::new(data_dir),
                needs_dir_setup: AtomicBool::new(needs_dir_setup),
                last_stderr: Mutex::new(String::new()),
                dead_reason: Mutex::new(None),
                palette_shortcut,
            });
            #[cfg(target_os = "macos")]
            setup_app_menu(app.handle())
                .map_err(|e| -> Box<dyn std::error::Error> { e.into() })?;
            setup_tray(app)?;
            if let Some(win) = app.get_webview_window("main") {
                let cloned = win.clone();
                let handle = app.handle().clone();
                win.on_window_event(move |event| {
                    if let WindowEvent::CloseRequested { api, .. } = event {
                        if !handle.state::<Kernel>().quitting.load(Ordering::SeqCst) {
                            api.prevent_close();
                            hide_main(&cloned);
                        }
                    }
                });
            }
            app.global_shortcut().register(palette_shortcut)?;
            start_kernel(app.handle().clone());
            Ok(())
        })
        .invoke_handler(tauri::generate_handler![
            kernel_state,
            auth_get_token,
            auth_set_token,
            auth_clear_token,
            prefs_get,
            prefs_save,
            enable_notifications,
            notifications_enabled,
            open_notification_settings,
            sync_notifications,
            pick_data_dir_dialog,
            apply_data_dir,
            open_url,
            install_update,
            tray_status
        ])
        .build(tauri::generate_context!())
        .expect("构建 Tauri 应用失败")
        .run(|app, event| {
            match event {
                RunEvent::ExitRequested { code, api, .. } if code.is_none() => {
                    // 系统菜单退出（Cmd-Q 等）仍正常终止内核。
                    app.state::<Kernel>().quitting.store(true, Ordering::SeqCst);
                    quit_kernel(app);
                    let _ = api;
                }
                RunEvent::Exit => {
                    app.state::<Kernel>().quitting.store(true, Ordering::SeqCst);
                    quit_kernel(app);
                }
                // 点 Dock 图标唤回：窗口被 Cmd+W 藏起来后，这是最自然的唤回入口。
                // 不处理它的话，用户点了 Dock 图标什么也不会发生（窗口还藏着）。
                #[cfg(target_os = "macos")]
                RunEvent::Reopen { .. } => show_main(app),
                _ => {}
            }
        });
}

/// macOS 应用菜单（左上角 Friday）插入「检查更新…」。
///
/// 只补这一项，About / Services / Hide / Quit 仍用 Tauri 默认菜单；点击后发事件给主窗口，
/// 由内核页面调用 /api/update 并弹窗，避免壳里再写一套版本比较。
#[cfg(target_os = "macos")]
fn setup_app_menu(app: &tauri::AppHandle) -> tauri::Result<()> {
    use tauri::menu::MenuItemKind;
    let menu = Menu::default(app)?;
    if let Some(MenuItemKind::Submenu(app_menu)) = menu.items()?.into_iter().next() {
        let item = MenuItem::with_id(app, "check_update", "检查更新…", true, None::<&str>)?;
        app_menu.insert(&item, 1)?; // About 之后、第一个分隔线之前
    }
    app.set_menu(menu)?;
    Ok(())
}

fn show_main(app: &tauri::AppHandle) {
    if let Some(win) = app.get_webview_window("main") {
        show_main_window(&win);
    }
}

/// 隐藏主窗口（Cmd+W / 关闭窗口时）：窗口藏到托盘，进程与内核继续活着。
///
/// 为什么连 webview 一起藏：macOS 上 `NSWindow.orderOut` 只是把窗口移出屏幕，
/// 里面的 WKWebView 仍处于「可见」状态。WebKit 会把这种不可见窗口里的图层
/// 当成可丢弃的（volatile layer），等窗口重新 orderFront 时往往**不会重绘**——
/// 用户看到的就是一片黑（macOS 26 上尤其明显）。把 webview 一起 setHidden，
/// 让 WebKit 走「真正隐藏 → 真正显示」的路径，重新显示时图层会重建。
fn hide_main(win: &tauri::WebviewWindow) {
    let _ = win.as_ref().hide(); // 先藏 webview（Webkit 的图层状态由它决定）
    let _ = win.hide(); // 再藏窗口
}

/// 显示主窗口：先恢复 webview、再显示窗口，最后强制重绘一次。
///
/// 为什么最后还要「重绘一次」：WKWebView 的图层在隐藏→显示后偶尔仍是旧的
/// （尺寸/偏移对不上就会留一条黑边，或整片不刷新）。改一次窗口尺寸能逼
/// WebKit 重新布局并重绘——这是 Tauri 上游 issue #14843 建议的绕法。
fn show_main_window(win: &tauri::WebviewWindow) {
    let _ = win.unminimize();
    let _ = win.as_ref().show(); // 恢复 webview（对应 hide_main 里的藏）
    let _ = win.show();
    let _ = win.set_focus();
    repaint_main(win);
}

/// 逼 WebKit 重新布局与重绘：把窗口尺寸 +1px 再改回原值。
///
/// 尺寸变化会让 WKWebView 重新布局并重绘画层，绕开「隐藏后图层没重建」的黑屏。
/// 失败无所谓：只是少一次重绘，不影响窗口正常显示。
fn repaint_main(win: &tauri::WebviewWindow) {
    let Ok(size) = win.outer_size() else { return };
    if size.width == 0 || size.height == 0 {
        return;
    }
    let _ = win.set_size(tauri::PhysicalSize::new(size.width, size.height + 1));
    let _ = win.set_size(tauri::PhysicalSize::new(size.width, size.height));
}

fn setup_tray(app: &tauri::App) -> tauri::Result<()> {
    let show = MenuItem::with_id(app, "show", "显示 Friday", true, None::<&str>)?;
    let quit = MenuItem::with_id(app, "quit", "退出 Friday", true, None::<&str>)?;
    let menu = Menu::with_items(app, &[&show, &quit])?;
    let icon = app.default_window_icon().cloned().unwrap_or_else(|| {
        // 默认图标缺失仍提供可见入口，不依赖额外图片资源。
        tauri::image::Image::new_owned(vec![109, 107, 242, 255].repeat(32 * 32), 32, 32)
    });
    TrayIconBuilder::with_id("friday")
        .icon(icon)
        .tooltip("Friday 个人管家")
        .menu(&menu)
        .show_menu_on_left_click(false)
        .on_menu_event(|app, event| match event.id.as_ref() {
            "show" => show_main(app),
            "quit" => {
                app.state::<Kernel>().quitting.store(true, Ordering::SeqCst);
                app.exit(0);
            }
            _ => {}
        })
        .on_tray_icon_event(|tray, event| {
            if let TrayIconEvent::Click {
                button: MouseButton::Left,
                button_state: MouseButtonState::Up,
                ..
            } = event
            {
                show_main(tray.app_handle());
            }
        })
        .build(app)?;
    Ok(())
}

/// 把会话看板的状态推到托盘：图标旁一个数字（macOS 的 title），tooltip 写全。
///
/// 为什么由前端推：状态来自服务端投影 + 事件流，前端才是唯一知道"此刻几条在跑
/// 几条等你"的地方；后端只负责把数字画到托盘上。窗口仍按内核窗口校验，
/// 网页里任何来源调不动它。
#[tauri::command]
fn tray_status(
    app: tauri::AppHandle,
    window: tauri::WebviewWindow,
    running: u32,
    needs_you: u32,
    failed: u32,
) -> Result<(), String> {
    check_kernel_window(&app, &window)?;
    let tray = match app.tray_by_id("friday") {
        Some(t) => t,
        None => return Ok(()),
    };
    // macOS：图标旁显示「● N」（N = 等你处理 + 在跑；失败单独看 tooltip）。
    // 其他平台 set_title 不支持，静默跳过（托盘菜单仍能看 tooltip）。
    #[cfg(target_os = "macos")]
    {
        let n = running + needs_you;
        let title = if n > 0 { Some(format!("● {}", n)) } else { None };
        tray.set_title(title).map_err(|e| e.to_string())?;
    }
    let tip = format!("Friday · {} 执行 · {} 待处理 · {} 失败", running, needs_you, failed);
    let _ = tray.set_tooltip(Some(tip));
    Ok(())
}

/// 拉起 Go 内核并在后台线程解析其 stdout。内核即随包分发的 sidecar
/// （外壳可执行文件旁边），数据目录只承载配置与数据。
/// 可重入：向导切换数据目录后会先停旧内核再调本函数，故先复位状态标记。
fn spawn_kernel(app: tauri::AppHandle) {
    {
        let kernel = app.state::<Kernel>();
        kernel.addr.lock().unwrap().take();
        kernel.exited.store(false, Ordering::SeqCst);
        kernel.quitting.store(false, Ordering::SeqCst);
        *kernel.last_stderr.lock().unwrap() = String::new();
        *kernel.dead_reason.lock().unwrap() = None;
    }
    let data_dir = app.state::<Kernel>().data_dir();
    eprintln!("[外壳] 数据目录：{}", data_dir.display());
    seed_config(&app, &data_dir);
    let envs = read_env_file(&data_dir.join("friday.env"));

    let data_arg = data_dir.to_string_lossy().to_string();
    // 固定首选端口：origin 稳定时 localStorage 直接可用，省掉一次原生回填；
    // 端口被占用（开发实例等）退回 0，由 token/偏好冷备接管。
    let port_arg = desktop_port().to_string();
    let spawned = app
        .shell()
        .command(kernel_path().to_string_lossy().to_string())
        .args(["--desktop", "--data-dir", data_arg.as_str(), "--port", port_arg.as_str()])
        // cwd 必须落在数据目录：allspark-go/logx 在包 init 阶段（早于 Go 侧 chdir）
        // 就 mkdir ./logs，launchd 拉起的进程 cwd 是 /（只读）会直接 panic。
        .current_dir(&data_dir)
        .envs(envs)
        .spawn();
    let (mut rx, child) = match spawned {
        Ok(pair) => pair,
        Err(err) => {
            kernel_dead(&app, format!("拉起 Friday 内核失败：{err}"));
            return;
        }
    };
    app.state::<Kernel>().child.lock().unwrap().replace(child);

    tauri::async_runtime::spawn(async move {
        while let Some(event) = rx.recv().await {
            match event {
                CommandEvent::Stdout(line) => {
                    let line = String::from_utf8_lossy(&line).trim_end().to_string();
                    if line.starts_with("FRIDAY_NOTICE=") {
                        if let Some(notice) = parse_native_notice(&line) {
                            let handle = app.clone();
                            tauri::async_runtime::spawn_blocking(move || {
                                let notifications = handle.state::<NativeNotifications>();
                                let granted = notifications
                                    .enabled(|| native_permission_granted(&handle))
                                    .unwrap_or(false);
                                match notifications.dispatch(&notice, granted, |notice| {
                                    show_native_notice(&handle, notice)
                                }) {
                                    Ok(true) => {}
                                    Ok(false) => eprintln!(
                                        "[外壳] 系统通知未启用或已处理，详情保留在通知中心"
                                    ),
                                    Err(_) => {
                                        eprintln!("[外壳] 系统通知未完成，请查看应用通知中心")
                                    }
                                }
                            });
                        } else {
                            eprintln!("[外壳] 忽略无效的系统通知消息");
                        }
                        continue;
                    }
                    kernel_log(&app, &line);
                    if let Some(addr) = line.trim().strip_prefix("FRIDAY_ADDR=") {
                        kernel_ready(&app, addr.trim().to_string());
                    }
                }
                CommandEvent::Stderr(line) => {
                    let line = String::from_utf8_lossy(&line).trim_end().to_string();
                    kernel_log(&app, &line);
                    if !line.is_empty() {
                        // 留末行：内核异常退出时作为死因展示到错误页。
                        *app.state::<Kernel>().last_stderr.lock().unwrap() = line;
                    }
                }
                CommandEvent::Error(err) => {
                    kernel_log(&app, &format!("[外壳] sidecar 错误：{err}"));
                    kernel_dead(&app, err);
                }
                CommandEvent::Terminated(_) => {
                    let reason = app.state::<Kernel>().last_stderr.lock().unwrap().clone();
                    kernel_dead(&app, reason);
                }
                _ => {}
            }
        }
    });
}

/// 把内核输出追加到数据目录的 friday-kernel.log（用户排障入口），同步打到终端。
fn kernel_log(app: &tauri::AppHandle, line: &str) {
    eprintln!("[内核] {line}");
    let path = app.state::<Kernel>().data_dir().join("friday-kernel.log");
    if let Ok(mut f) = std::fs::OpenOptions::new()
        .create(true)
        .append(true)
        .open(path)
    {
        let _ = std::io::Write::write_all(&mut f, format!("{line}\n").as_bytes());
    }
}

/// 内核服务就绪：记录地址，主窗口从占位页导航过去。
fn kernel_ready(app: &tauri::AppHandle, addr: String) {
    *app.state::<Kernel>().addr.lock().unwrap() = Some(addr.clone());
    eprintln!("[外壳] 内核就绪：{addr}");
    let _ = app.emit("server-ready", addr);
}

/// 内核启动入口：内核由桌面应用托管，生命周期严格短于应用。
///
/// 旧版把内核装成 launchd 常驻服务（应用关了它也活着），那时人在外面时
/// 手机还能连上家里电脑。现在内核只是应用的子进程：应用开启拉起、关闭带走
/// （stdin 写 /quit + ppid 看门狗双保险），手机连接与内核同生共死——
/// 与 MiniMax Code 一样：应用没开，手机就连不上。
fn start_kernel(app: tauri::AppHandle) {
    cleanup_legacy_service(&app.state::<Kernel>().data_dir());
    spawn_kernel(app);
}

/// 清掉旧版本留下的 launchd 常驻服务。
///
/// 常驻不再是产品的运行方式，留着它会有两个内核抢同一份数据目录（会话、
/// 任务、文件都落同一处）。plist 必须删：只 bootout 的话 RunAtLoad 还在，
/// 下次登录 launchd 又会把它拉起来。
fn cleanup_legacy_service(data_dir: &Path) {
    if !cfg!(target_os = "macos") {
        return;
    }
    let plist = service_plist_path();
    if !plist.exists() {
        return;
    }
    eprintln!("[外壳] 检测到旧版常驻服务，正在清理（内核改为随应用启停）");
    let uid = current_uid();
    let _ = std::process::Command::new("launchctl")
        .args(["bootout", &format!("gui/{uid}/com.capyflow.friday.kernel")])
        .output();
    let _ = std::fs::remove_file(&plist);
    let _ = std::fs::remove_file(data_dir.join("bin").join("friday"));
}

/// 当前用户的 uid：launchctl 的 gui/<uid>/<label> 需要它。
fn current_uid() -> u32 {
    std::process::Command::new("id")
        .arg("-u")
        .output()
        .ok()
        .and_then(|o| String::from_utf8_lossy(&o.stdout).trim().parse().ok())
        .unwrap_or(0)
}

fn service_plist_path() -> PathBuf {
    let home = std::env::var("HOME").unwrap_or_default();
    PathBuf::from(home)
        .join("Library")
        .join("LaunchAgents")
        .join("com.capyflow.friday.kernel.plist")
}

/// 内核先死（如配置错误）：主窗口显示错误页并带上死因（自动重启策略后续再加）。
fn mark_kernel_dead(kernel: &Kernel, reason: &str) -> bool {
    *kernel.addr.lock().unwrap() = None;
    kernel.exited.store(true, Ordering::SeqCst);
    if kernel.quitting.load(Ordering::SeqCst) {
        return false;
    }
    *kernel.dead_reason.lock().unwrap() = Some(reason.to_string());
    true
}

fn kernel_dead(app: &tauri::AppHandle, reason: String) {
    let kernel = app.state::<Kernel>();
    if !mark_kernel_dead(&kernel, &reason) {
        return;
    }
    if let Some(win) = app.get_webview_window("palette") {
        let _ = win.hide();
    }
    let _ = app.emit("kernel-dead", reason.clone());
    if let Some(win) = app.get_webview_window("main") {
        // tauri 前端资源的本地 origin：macOS/Linux 为 tauri://localhost，Windows 为 http://tauri.localhost。
        let origin = if cfg!(windows) {
            "http://tauri.localhost"
        } else {
            "tauri://localhost"
        };
        let dir = app.state::<Kernel>().data_dir().display().to_string();
        let _ = win.eval(&format!(
            "location.replace('{origin}/error.html?reason={}&dir={}')",
            percent_encode(&reason),
            percent_encode(&dir),
        ));
    }
}

/// query 值用的最小百分号编码（RFC 3986 unreserved 之外全转义）。
fn percent_encode(s: &str) -> String {
    let mut out = String::with_capacity(s.len());
    for b in s.bytes() {
        match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'~' => {
                out.push(b as char)
            }
            _ => out.push_str(&format!("%{b:02X}")),
        }
    }
    out
}

/// 全局快捷键：创建/切换 /palette 弹窗（无边框 + 透明 + 置顶 + 不进任务栏）。
fn toggle_palette(app: &tauri::AppHandle) {
    let addr = app.state::<Kernel>().addr.lock().unwrap().clone();
    let Some(addr) = addr else {
        // 内核未就绪：把主窗口拉到前台，让用户看到启动进度。
        if let Some(win) = app.get_webview_window("main") {
            let _ = win.show();
            let _ = win.set_focus();
        }
        return;
    };
    match app.get_webview_window("palette") {
        Some(win) => {
            if win.is_visible().unwrap_or(false) {
                let _ = win.hide();
            } else {
                // 隐藏期间可能换过显示器，落位每次重算，别用老坐标弹到不存在的屏幕上。
                place_palette(&win);
                let _ = win.show();
                let _ = win.set_focus();
            }
        }
        None => {
            let url: tauri::Url = format!("{addr}/palette").parse().expect("内核地址非法");
            let win = WebviewWindowBuilder::new(app, "palette", WebviewUrl::External(url))
                .title("Friday")
                .inner_size(PALETTE_WIDTH, PALETTE_HEIGHT)
                .decorations(false)
                .transparent(true)
                .always_on_top(true)
                .skip_taskbar(true)
                .resizable(false)
                // 先建后显：位置算完再露面，避免右上角闪一下再跳到顶部居中。
                .visible(false)
                .build()
                .expect("创建弹窗失败");
            place_palette(&win);
            let _ = win.show();
            let _ = win.set_focus();
            // 失焦即隐藏（仅隐藏不销毁，保住会话与登录态）；Esc 隐藏由页面侧处理。
            let w = win.clone();
            win.on_window_event(move |event| {
                if let WindowEvent::Focused(false) = event {
                    let _ = w.hide();
                }
            });
        }
    }
}

/// 弹窗落位：当前显示器水平居中、顶部约 15% 处（Spotlight 手感，而不是压正中）。
/// 拿不到显示器信息时退回系统居中——位置糙一点也比弹到屏幕外强。
fn place_palette(win: &tauri::WebviewWindow) {
    let Ok(Some(monitor)) = win.current_monitor() else {
        let _ = win.center();
        return;
    };
    let scale = win.scale_factor().unwrap_or(1.0);
    let (pw, ph) = win.outer_size().map(|s| (s.width, s.height)).unwrap_or_else(|_| {
        (
            (PALETTE_WIDTH * scale) as u32,
            (PALETTE_HEIGHT * scale) as u32,
        )
    });
    let screen = monitor.size();
    let x = monitor.position().x + screen.width.saturating_sub(pw) as i32 / 2;
    // 顶部 15% 起步，同时保证整块面板不越过下边界（小屏 + 高缩放时 0.15 已经太靠下）。
    let y = monitor.position().y
        + ((screen.height as f64 * 0.15) as i32).min(screen.height.saturating_sub(ph) as i32);
    let _ = win.set_position(PhysicalPosition::new(x, y));
}

/// 正常退出（确定性）：向内核 stdin 写 /quit，等 QUIT_GRACE 后 kill 兜底。
/// 壳崩溃/被强杀时无需此函数——内核读 stdin 管道 EOF 自行优雅退出。
fn quit_kernel(app: &tauri::AppHandle) {
    let kernel = app.state::<Kernel>();
    let Some(mut child) = kernel.child.lock().unwrap().take() else {
        return;
    };
    let _ = child.write(b"/quit\n");
    for _ in 0..(QUIT_GRACE.as_millis() / 100) {
        if kernel.exited.load(Ordering::SeqCst) {
            return;
        }
        std::thread::sleep(Duration::from_millis(100));
    }
    eprintln!(
        "[外壳] 内核未在 {}s 内退出，kill 兜底",
        QUIT_GRACE.as_secs()
    );
    let _ = child.kill();
}

/// 首次运行：把随包分发的 config.yaml.example 播种为数据目录的 config.yaml
/// （对齐 docker entrypoint 模式；已存在则不动，保留用户配置）。
fn seed_config(app: &tauri::AppHandle, data_dir: &PathBuf) {
    let dst = data_dir.join("config.yaml");
    if dst.exists() {
        return;
    }
    let resource = app
        .path()
        .resource_dir()
        .expect("无法定位资源目录")
        .join("resources/config.yaml.example");
    match std::fs::copy(&resource, &dst) {
        Ok(_) => eprintln!(
            "[外壳] 已播种配置：{} ← {}",
            dst.display(),
            resource.display()
        ),
        Err(err) => panic!("播种 config.yaml 失败（{}）：{err}", resource.display()),
    }
}

/// 读数据目录的 friday.env（KEY=VALUE，# 注释），作为内核子进程环境——
/// 解决 Finder/Dock 启动拿不到 shell 环境变量的问题（如 DEEPSEEK_API_KEY）。
fn read_env_file(path: &PathBuf) -> Vec<(String, String)> {
    let Ok(text) = std::fs::read_to_string(path) else {
        return Vec::new();
    };
    text.lines()
        .filter_map(|line| {
            let line = line.trim();
            if line.is_empty() || line.starts_with('#') {
                return None;
            }
            let (k, v) = line.split_once('=')?;
            Some((k.trim().to_string(), v.trim().to_string()))
        })
        .collect()
}

#[cfg(not(target_os = "macos"))]
fn request_native_permission(app: &tauri::AppHandle) -> Result<bool, String> {
    app.notification()
        .request_permission()
        .map(|state| state == PermissionState::Granted)
        .map_err(|_| "系统通知暂不可用，请使用通知中心".into())
}

#[cfg(not(target_os = "macos"))]
fn native_permission_granted(app: &tauri::AppHandle) -> Result<bool, String> {
    app.notification()
        .permission_state()
        .map(|state| state == PermissionState::Granted)
        .map_err(|_| "无法查询系统通知权限".into())
}

#[cfg(not(target_os = "macos"))]
fn show_native_notice(app: &tauri::AppHandle, notice: &NativeNotice) -> Result<(), String> {
    let mut notification = notify_rust::Notification::new();
    notification.summary("Friday 提醒").body(&notice.text);
    #[cfg(windows)]
    notification.app_id(&app.config().identifier);
    let _ = app;
    notification
        .show()
        .map(|_| ())
        .map_err(|_| "系统未接受通知".into())
}

#[cfg(target_os = "macos")]
mod mac_notifications {
    use super::*;
    use block2::RcBlock;
    use objc2::rc::Retained;
    use objc2::runtime::{Bool as ObjCBool, NSObject, NSObjectProtocol, ProtocolObject};
    use objc2::{define_class, msg_send, AnyThread, DefinedClass};
    use objc2_foundation::{NSError, NSString};
    use objc2_user_notifications::{
        UNAuthorizationOptions, UNAuthorizationStatus, UNMutableNotificationContent, UNNotification,
        UNNotificationPresentationOptions, UNNotificationRequest, UNNotificationResponse,
        UNNotificationSettings, UNUserNotificationCenter, UNUserNotificationCenterDelegate,
    };
    use std::ptr::NonNull;
    use std::sync::mpsc;

    struct DelegateIvars {
        app: tauri::AppHandle,
    }

    // 前台展示委托：macOS 默认"应用在前台时只把通知塞进通知中心、不弹横幅"，
    // 必须由 UNUserNotificationCenterDelegate 明确要求 Banner/Sound 才会在右上角
    // 冒出来。以前只调了 addNotificationRequest，系统收下了（所以历史上不报错），
    // 但窗口激活时用户什么也看不到——这就是「系统通知没生效」的根因。
    define_class!(
        #[unsafe(super(NSObject))]
        #[ivars = DelegateIvars]
        struct NotificationDelegate;

        unsafe impl NSObjectProtocol for NotificationDelegate {}

        unsafe impl UNUserNotificationCenterDelegate for NotificationDelegate {
            #[unsafe(method(userNotificationCenter:willPresentNotification:withCompletionHandler:))]
            fn will_present(
                &self,
                _center: &UNUserNotificationCenter,
                _notification: &UNNotification,
                completion_handler: &block2::DynBlock<dyn Fn(UNNotificationPresentationOptions)>,
            ) {
                completion_handler.call((
                    UNNotificationPresentationOptions::Banner
                        | UNNotificationPresentationOptions::Sound
                        | UNNotificationPresentationOptions::List,
                ));
            }

            #[unsafe(method(userNotificationCenter:didReceiveNotificationResponse:withCompletionHandler:))]
            fn did_receive(
                &self,
                _center: &UNUserNotificationCenter,
                response: &UNNotificationResponse,
                completion_handler: &block2::DynBlock<dyn Fn()>,
            ) {
                // 点横幅：把主窗口叫到前台，并通知前端跳到对应的会话
                // （通知里带了 threadId 就跳那条会话，没带就跳通知页）。
                if let Some(win) = self.ivars().app.get_webview_window("main") {
                    let _ = win.show();
                    let _ = win.unminimize();
                    let _ = win.set_focus();
                }
                let thread_id = notice_thread_id(response);
                let _ = self.ivars().app.emit("friday:notice-click", thread_id);
                completion_handler.call(());
            }
        }
    );

    // notice_thread_id 从被点开的通知里取出归属会话：identifier 是通知自带的数据，
    // 点开时系统原样交回来——不用我们另存一份「通知 id → 会话」的映射。
    // 取不到就返回空串，前端会退回通知页。
    fn notice_thread_id(response: &UNNotificationResponse) -> String {
        let identifier = response.notification().request().identifier();
        let raw = identifier.to_string();
        match raw.split_once(THREAD_ID_SEP) {
            Some((thread_id, _)) => thread_id.to_string(),
            None => String::new(),
        }
    }

    impl NotificationDelegate {
        fn new(app: tauri::AppHandle) -> Retained<Self> {
            let this = Self::alloc().set_ivars(DelegateIvars { app });
            unsafe { msg_send![super(this), init] }
        }
    }

    /// 挂上前台展示委托。委托属性是弱引用，泄漏到进程结束才能一直有效。
    pub fn install_delegate(app: tauri::AppHandle) {
        let delegate = NotificationDelegate::new(app);
        UNUserNotificationCenter::currentNotificationCenter()
            .setDelegate(Some(ProtocolObject::from_ref(&*delegate)));
        std::mem::forget(delegate);
    }

    pub fn granted() -> Result<bool, String> {
        let (tx, rx) = mpsc::channel();
        let callback = RcBlock::new(move |settings: NonNull<UNNotificationSettings>| {
            // 系统保证回调指针在回调期间有效，仅复制枚举值。
            let status = unsafe { settings.as_ref() }.authorizationStatus();
            let _ = tx.send(
                status == UNAuthorizationStatus::Authorized
                    || status == UNAuthorizationStatus::Provisional,
            );
        });
        UNUserNotificationCenter::currentNotificationCenter()
            .getNotificationSettingsWithCompletionHandler(&callback);
        rx.recv_timeout(Duration::from_secs(5))
            .map_err(|_| "无法查询系统通知权限".into())
    }

    pub fn request() -> Result<bool, String> {
        let (tx, rx) = mpsc::channel();
        let callback = RcBlock::new(move |granted: ObjCBool, error: *mut NSError| {
            let _ = tx.send(granted.as_bool() && error.is_null());
        });
        UNUserNotificationCenter::currentNotificationCenter()
            .requestAuthorizationWithOptions_completionHandler(
                UNAuthorizationOptions::Alert | UNAuthorizationOptions::Sound,
                &callback,
            );
        rx.recv_timeout(Duration::from_secs(60))
            .map_err(|_| "系统授权未完成，请稍后重试".into())
    }

    pub fn show(notice: &NativeNotice) -> Result<(), String> {
        let content = UNMutableNotificationContent::new();
        content.setTitle(&NSString::from_str("Friday 提醒"));
        content.setBody(&NSString::from_str(&notice.text));
        // 会话 id 编进 identifier：点横幅时 macOS 原样把这个 identifier 交回来，
        // 前端据此跳回那条会话（而不是停在通知页）。没带会话的通知只带自己的 id，
        // 前端照样跳通知页。
        let request = UNNotificationRequest::requestWithIdentifier_content_trigger(
            &NSString::from_str(&notice.identifier()),
            &content,
            None,
        );
        let (tx, rx) = mpsc::channel();
        let callback = RcBlock::new(move |error: *mut NSError| {
            let _ = tx.send(error.is_null());
        });
        UNUserNotificationCenter::currentNotificationCenter()
            .addNotificationRequest_withCompletionHandler(&request, Some(&callback));
        match rx.recv_timeout(Duration::from_secs(5)) {
            Ok(true) => Ok(()),
            _ => Err("系统未接受通知".into()),
        }
    }
}

#[cfg(target_os = "macos")]
fn request_native_permission(_app: &tauri::AppHandle) -> Result<bool, String> {
    mac_notifications::request()
}
#[cfg(target_os = "macos")]
fn native_permission_granted(_app: &tauri::AppHandle) -> Result<bool, String> {
    mac_notifications::granted()
}
#[cfg(target_os = "macos")]
fn show_native_notice(_app: &tauri::AppHandle, notice: &NativeNotice) -> Result<(), String> {
    mac_notifications::show(notice)
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::atomic::AtomicUsize;

    fn fixture_dir(tag: &str) -> PathBuf {
        static NEXT: AtomicUsize = AtomicUsize::new(0);
        let path = std::env::temp_dir().join(format!(
            "friday-data-dir-test-{tag}-{}-{}",
            std::process::id(),
            NEXT.fetch_add(1, Ordering::SeqCst)
        ));
        std::fs::create_dir_all(&path).unwrap();
        path
    }

    #[test]
    fn notice_parser_keeps_thread_id() {
        // 内核发来的 FRIDAY_NOTICE 里带着 threadId：外壳要留住它，
        // 点横幅时才知道该跳哪条会话。
        let notice = parse_native_notice(
            r#"FRIDAY_NOTICE={"id":"n1","text":"这一轮跑完了","threadId":"th42"}"#,
        )
        .expect("应解析出通知");
        assert_eq!(notice.id, "n1");
        assert_eq!(notice.thread_id, "th42");
        // 老版本内核不带这个字段时也不能崩（按「没有具体会话」处理）。
        let old = parse_native_notice(r#"FRIDAY_NOTICE={"id":"n2","text":"提醒"}"#)
            .expect("应解析出通知");
        assert_eq!(old.thread_id, "");
    }

    #[test]
    fn notice_identifier_carries_thread_id() {
        // 带会话的通知：identifier 里要能原样取回会话 id（点横幅据此跳会话）。
        let notice = NativeNotice {
            id: "abc123".to_string(),
            text: "这一轮跑完了".to_string(),
            thread_id: "th42".to_string(),
        };
        let identifier = notice.identifier();
        assert_eq!(
            identifier.split_once(THREAD_ID_SEP).map(|(t, _)| t.to_string()),
            Some("th42".to_string())
        );
        // 没有会话的通知：identifier 就是自己的 id，取不出会话（前端退回通知页）。
        let plain = NativeNotice {
            id: "abc123".to_string(),
            text: "记得喝水".to_string(),
            thread_id: String::new(),
        };
        assert_eq!(plain.identifier(), "abc123");
        assert!(plain.identifier().split_once(THREAD_ID_SEP).is_none());
    }

    #[test]
    fn sync_drive_markers_are_detected_anywhere_in_path() {
        assert!(looks_like_sync_drive(std::path::Path::new(
            "/Users/a/Library/Mobile Documents/com~apple~CloudDocs/Friday"
        )));
        assert!(looks_like_sync_drive(std::path::Path::new(
            r"C:\Users\a\OneDrive\Friday"
        )));
        assert!(looks_like_sync_drive(std::path::Path::new(
            "/Users/a/Dropbox/Friday"
        )));
        assert!(!looks_like_sync_drive(std::path::Path::new(
            "/Users/a/Library/Application Support/Friday"
        )));
        assert!(!looks_like_sync_drive(std::path::Path::new("/tmp/friday")));
    }

    #[test]
    fn temp_dirs_are_flagged_but_user_locations_are_not() {
        for path in ["/tmp/friday", "/private/tmp/a", "/private/var/folders/x", "/var/folders/ab"] {
            assert!(
                looks_like_temp_dir(std::path::Path::new(path)),
                "应识别为临时目录：{path}"
            );
        }
        for path in [
            "/Users/a/Library/Application Support/Friday",
            "/tmpx/friday", // 前缀必须按路径段匹配，不能被 /tmp 误伤
        ] {
            assert!(
                !looks_like_temp_dir(std::path::Path::new(path)),
                "不应识别为临时目录：{path}"
            );
        }
    }

    #[test]
    fn picked_dir_resolution_uses_marker_and_subdir_rules() {
        // 不存在的目录 → 原样（将创建）
        let missing = std::env::temp_dir().join("friday-nope-never-exists");
        assert_eq!(effective_target(&missing), missing);
        // 空目录 → 原样
        let empty = fixture_dir("empty");
        assert_eq!(effective_target(&empty), empty);
        // 已有 Friday 数据 → 原样接管
        let existing = fixture_dir("existing");
        std::fs::write(existing.join("config.yaml"), b"# friday").unwrap();
        assert_eq!(effective_target(&existing), existing);
        // 非空无关目录 → 收进其下 Friday 子目录
        let foreign = fixture_dir("foreign");
        std::fs::write(foreign.join("unrelated.txt"), b"x").unwrap();
        assert_eq!(effective_target(&foreign), foreign.join("Friday"));
        for dir in [empty, existing, foreign] {
            std::fs::remove_dir_all(dir).unwrap();
        }
    }

    #[test]
    fn pointer_roundtrip_rejects_relative_and_corrupt_payloads() {
        let dir = fixture_dir("pointer");
        let path = dir.join("Friday.launcher.json");
        assert!(read_pointer(&path).is_none()); // 不存在
        write_pointer(&path, std::path::Path::new("/tmp/friday-data")).unwrap();
        assert_eq!(
            read_pointer(&path),
            Some(PathBuf::from("/tmp/friday-data"))
        );
        std::fs::write(&path, b"{damaged").unwrap();
        assert!(read_pointer(&path).is_none());
        // 相对路径视为无效指针
        std::fs::write(&path, br#"{"dataDir":"relative/path"}"#).unwrap();
        assert!(read_pointer(&path).is_none());
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    fn kernel_path_sits_beside_shell_executable() {
        let path = kernel_path();
        let exe = std::env::current_exe().unwrap();
        assert_eq!(path.parent(), exe.parent());
        assert!(path
            .file_name()
            .is_some_and(|n| n.to_string_lossy().starts_with("friday")));
    }

    #[test]
    fn migrate_moves_wizard_files_but_not_bin_logs_and_respects_takeover() {
        // 全新目录：账号/配置搬走，bin/logs/日志留下
        let from = fixture_dir("mig-from");
        let to = fixture_dir("mig-to");
        std::fs::create_dir_all(from.join("bin")).unwrap();
        std::fs::create_dir_all(from.join("logs")).unwrap();
        std::fs::write(from.join("admin-account.json"), b"{}").unwrap();
        std::fs::write(from.join("config.yaml"), b"# friday").unwrap();
        std::fs::write(from.join("bin").join("friday"), b"bin").unwrap();
        std::fs::write(from.join("friday-kernel.log"), b"log").unwrap();
        migrate_fresh_files(&from, &to);
        assert!(to.join("admin-account.json").is_file());
        assert!(to.join("config.yaml").is_file());
        assert!(!to.join("bin").exists());
        assert!(!to.join("friday-kernel.log").exists());
        assert!(from.join("bin").join("friday").is_file());
        // 接管模式：目标已有 Friday 数据时不再搬（向导账号不覆盖目标数据）
        let from2 = fixture_dir("mig-from2");
        std::fs::write(from2.join("admin-account.json"), b"{}").unwrap();
        migrate_fresh_files(&from2, &to);
        assert!(from2.join("admin-account.json").is_file()); // 停在源目录 = 未迁移
        for dir in [from, to, from2] {
            std::fs::remove_dir_all(dir).unwrap();
        }
    }

    #[test]
    fn writable_probe_passes_on_real_dir_and_fails_when_path_is_a_file() {
        let dir = fixture_dir("writable");
        assert!(ensure_writable(&dir).is_ok());
        // 路径中间被一个普通文件占住：create_dir_all 失败（如把文件路径当目录选入）
        std::fs::write(dir.join("occupied"), b"x").unwrap();
        let blocked = dir.join("occupied").join("deeper");
        assert!(ensure_writable(&blocked).is_err());
        std::fs::remove_dir_all(dir).unwrap();
    }

    fn fixture_path() -> PathBuf {
        static NEXT: AtomicUsize = AtomicUsize::new(0);
        let path = std::env::temp_dir().join(format!(
            "friday-native-test-{}-{}",
            std::process::id(),
            NEXT.fetch_add(1, Ordering::SeqCst)
        ));
        std::fs::create_dir_all(&path).unwrap();
        path.join("notifications.json")
    }

    #[test]
    fn notification_command_only_accepts_current_kernel_main_origin() {
        let addr = Some("http://127.0.0.1:18080");
        assert!(trusted_notification_origin(
            "main",
            "http://127.0.0.1:18080/",
            addr
        ));
        for (label, url) in [
            ("palette", "http://127.0.0.1:18080"),
            ("main", "http://127.0.0.1:18081"),
            ("main", "http://localhost:18080"),
            ("main", "https://remote.example"),
            ("main", "tauri://localhost"),
        ] {
            assert!(!trusted_notification_origin(label, url, addr));
        }
        assert!(!trusted_notification_origin(
            "main",
            "http://127.0.0.1:18080",
            None
        ));
    }

    /// 通知设置深链是写死的常量，只能走独立命令：open_url 的 http/https 白名单
    /// 是页面内容能直接调的入口，为它放开 scheme 等于交出「打开任意 URL」的能力。
    #[test]
    fn notification_settings_url_is_a_non_http_deep_link() {
        let url = notification_settings_url().unwrap_or_default();
        if cfg!(target_os = "macos") {
            assert_eq!(
                url,
                "x-apple.systempreferences:com.apple.Notifications-Settings.extension"
            );
        } else if cfg!(target_os = "windows") {
            assert_eq!(url, "ms-settings:notifications");
        } else {
            assert_eq!(url, "", "Linux 没有统一面板，必须回 None 让前端给手动路径");
        }
        assert!(!url.starts_with("http"), "深链不该被 open_url 的 http 白名单放行");
    }

    /// sync_notifications 靠这个位判断要不要重写文件：轮询期间不能每次都落盘。
    #[test]
    fn is_enabled_tracks_only_the_explicit_opt_in() {
        let path = fixture_path();
        let state = NativeNotifications::load(path.clone());
        assert!(!state.is_enabled());
        state.enable().unwrap();
        assert!(state.is_enabled());
        // 重新从盘上读回来仍然是已开启（开启位是持久状态，不是运行时标志）
        assert!(NativeNotifications::load(path).is_enabled());
    }

    #[test]
    fn app_bundle_from_exe_walks_three_levels() {
        // exe → MacOS 目录 → Contents → 包根，少一层就是回归 v0.7.9 的那个 bug。
        let exe = PathBuf::from("/Applications/Friday.app/Contents/MacOS/friday-desktop");
        assert_eq!(
            app_bundle_from_exe(&exe).as_deref(),
            Some(std::path::Path::new("/Applications/Friday.app"))
        );
        // 非包内运行（cargo run / tauri dev）必须拒绝。
        assert_eq!(
            app_bundle_from_exe(&PathBuf::from("/tmp/target/debug/friday-desktop")),
            None
        );
        assert_eq!(
            app_bundle_from_exe(&PathBuf::from("/Applications/Friday.app/Contents/MacOS")),
            None
        );
    }

    #[test]
    fn notice_parser_rejects_empty_and_malformed_messages() {
        assert!(
            parse_native_notice("FRIDAY_NOTICE={\"id\":\"notice-1\",\"text\":\"提醒\"}").is_some()
        );
        for line in [
            "FRIDAY_NOTICE=invalid",
            "FRIDAY_NOTICE={\"id\":\"\",\"text\":\"提醒\"}",
            "FRIDAY_NOTICE={\"id\":\"id\",\"text\":\" \"}",
            "unrelated log",
        ] {
            assert!(parse_native_notice(line).is_none());
        }
    }

    #[test]
    fn dispatch_requires_opt_in_and_permission_and_persists_only_accepted_ids() {
        let path = fixture_path();
        let state = NativeNotifications::load(path.clone());
        let notice = NativeNotice {
            id: "notice-1".into(),
            text: "private reminder".into(),
            thread_id: String::new(),
        };
        assert!(!state
            .dispatch(&notice, true, |_| panic!("must not dispatch before opt in"))
            .unwrap());
        state.enable().unwrap();
        assert!(!state
            .dispatch(&notice, false, |_| panic!(
                "must not request permission implicitly"
            ))
            .unwrap());
        assert!(state
            .dispatch(&notice, true, |_| Err("simulated OS rejection".into()))
            .is_err());
        assert!(!state.history.lock().unwrap().seen.contains(&notice.id));
        assert!(state.dispatch(&notice, true, |_| Ok(())).unwrap());
        assert!(!state
            .dispatch(&notice, true, |_| panic!("must not repeat"))
            .unwrap());
        let restarted = NativeNotifications::load(path.clone());
        assert!(!restarted
            .dispatch(&notice, true, |_| panic!("must not repeat after restart"))
            .unwrap());
        assert!(!std::fs::read_to_string(&path)
            .unwrap()
            .contains("private reminder"));
        std::fs::remove_dir_all(path.parent().unwrap()).unwrap();
    }

    #[test]
    fn damaged_history_disables_native_dispatch_without_overwriting_file() {
        let path = fixture_path();
        std::fs::write(&path, b"damaged").unwrap();
        let state = NativeNotifications::load(path.clone());
        assert!(state.enable().is_err());
        let notice = NativeNotice {
            id: "notice".into(),
            text: "private".into(),
            thread_id: String::new(),
        };
        assert!(!state
            .dispatch(&notice, true, |_| panic!(
                "damaged history must fail closed"
            ))
            .unwrap());
        assert_eq!(std::fs::read(&path).unwrap(), b"damaged");
        std::fs::remove_dir_all(path.parent().unwrap()).unwrap();
    }

    #[test]
    fn opt_in_save_failure_does_not_enable_delivery() {
        let path = fixture_path();
        let unavailable = path
            .parent()
            .unwrap()
            .join("missing")
            .join("notifications.json");
        let state = NativeNotifications::load(unavailable);
        assert!(state.enable().is_err());
        assert!(!state.history.lock().unwrap().enabled);
        let notice = NativeNotice {
            id: "notice".into(),
            text: "private".into(),
            thread_id: String::new(),
        };
        assert!(!state
            .dispatch(&notice, true, |_| panic!(
                "failed opt in must not enable dispatch"
            ))
            .unwrap());
        std::fs::remove_dir_all(path.parent().unwrap()).unwrap();
    }

    #[test]
    fn concurrent_duplicate_messages_dispatch_once() {
        let path = fixture_path();
        let state = std::sync::Arc::new(NativeNotifications::load(path.clone()));
        state.enable().unwrap();
        let sent = std::sync::Arc::new(AtomicUsize::new(0));
        let mut workers = Vec::new();
        for _ in 0..8 {
            let state = state.clone();
            let sent = sent.clone();
            workers.push(std::thread::spawn(move || {
                let notice = NativeNotice {
                    id: "same-notice".into(),
                    text: "private".into(),
                    thread_id: String::new(),
                };
                state
                    .dispatch(&notice, true, |_| {
                        sent.fetch_add(1, Ordering::SeqCst);
                        Ok(())
                    })
                    .unwrap();
            }));
        }
        for worker in workers {
            worker.join().unwrap();
        }
        assert_eq!(sent.load(Ordering::SeqCst), 1);
        std::fs::remove_dir_all(path.parent().unwrap()).unwrap();
    }

    #[test]
    fn notification_status_is_read_only_and_never_prompts() {
        let path = fixture_path();
        let state = NativeNotifications::load(path.clone());
        assert!(!state
            .enabled(|| panic!("not opted in: no system permission request or query"))
            .unwrap());
        state.enable().unwrap();
        let original = std::fs::read(&path).unwrap();
        assert!(state.enabled(|| Ok(true)).unwrap());
        assert!(!state.enabled(|| Ok(false)).unwrap());
        assert_eq!(std::fs::read(&path).unwrap(), original);
        let reopened = NativeNotifications::load(path.clone());
        assert!(reopened.enabled(|| Ok(true)).unwrap());
        std::fs::remove_dir_all(path.parent().unwrap()).unwrap();
    }

    #[test]
    fn exited_kernel_drops_address_before_recovery_and_does_not_show_error_on_quit() {
        let kernel = Kernel {
            addr: Mutex::new(Some("http://127.0.0.1:18080".into())),
            child: Mutex::new(None),
            exited: AtomicBool::new(false),
            quitting: AtomicBool::new(false),
            data_dir: Mutex::new(PathBuf::new()),
            needs_dir_setup: AtomicBool::new(false),
            last_stderr: Mutex::new(String::new()),
            dead_reason: Mutex::new(None),
            palette_shortcut: PALETTE_SHORTCUT.parse().unwrap(),
        };
        assert!(mark_kernel_dead(&kernel, "simulated kernel failure"));
        assert!(kernel.addr.lock().unwrap().is_none());
        assert!(kernel.exited.load(Ordering::SeqCst));
        assert_eq!(
            kernel.dead_reason.lock().unwrap().as_deref(),
            Some("simulated kernel failure")
        );
        kernel.quitting.store(true, Ordering::SeqCst);
        assert!(!mark_kernel_dead(&kernel, "normal shutdown"));
    }
}
