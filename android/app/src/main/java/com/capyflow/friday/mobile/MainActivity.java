package com.capyflow.friday.mobile;

import android.annotation.SuppressLint;
import android.content.ClipData;
import android.content.Intent;
import android.graphics.drawable.GradientDrawable;
import android.net.http.SslError;
import android.os.Bundle;
import android.view.Gravity;
import android.view.View;
import android.view.ViewGroup;
import android.webkit.JavascriptInterface;
import android.webkit.SslErrorHandler;
import android.webkit.ValueCallback;
import android.webkit.WebChromeClient;
import android.webkit.WebResourceError;
import android.webkit.WebResourceRequest;
import android.webkit.WebView;
import android.webkit.WebViewClient;
import android.widget.Button;
import android.widget.EditText;
import android.widget.FrameLayout;
import android.widget.LinearLayout;
import android.widget.ScrollView;
import android.widget.TextView;
import android.widget.Toast;

import androidx.activity.OnBackPressedCallback;
import androidx.appcompat.app.AlertDialog;
import androidx.appcompat.app.AppCompatActivity;

import com.journeyapps.barcodescanner.ScanContract;
import com.journeyapps.barcodescanner.ScanOptions;

import org.json.JSONArray;
import org.json.JSONObject;

import java.security.MessageDigest;
import java.security.SecureRandom;
import java.security.cert.X509Certificate;

/**
 * Friday Mobile 壳：极薄 WebView，加载内核的移动端 PWA（/mobile）。
 * 壳只负责四件浏览器做不到的事——记住服务端地址、TOFU 信任自签证书、
 * 服务器不在线时给一张人话错误页、扫码（把桌面端二维码带回来）。
 * 大脑与界面全部在 Go 内核与 web/src/mobile（见 README「手机端」）。
 *
 * 证书策略：信任锚是「签发服务器的 CA 证书」的 SHA-256 指纹，不是叶子证书指纹。
 * 叶子证书在换 IP / 换域名时会被重新签发，指纹跟着变，用它做信任锚会导致每换一个
 * 入口（局域网 IP / Tailscale IP / 自定义域名）都要重新人工确认一次；CA 私钥只留在
 * 内核数据目录里、证书重签时 CA 本身不变，指纹恒定，跨入口复用同一份信任。
 * 扫码进来的指纹随二维码一起拿到（电脑屏幕属带外可信通道），直接 pin；
 * 手输地址走 TOFU，首次连接展示 CA 指纹人工确认一次。
 */
public class MainActivity extends AppCompatActivity {

    /** SharedPreferences 名：UpdateRestartReceiver 也要读更新标记（见该类）。 */
    public static final String PREFS = "friday_mobile";
    private static final String KEY_ADDR = "server_addr";
    /**
     * 更新后自动重启的标记：拉起系统安装器前写 true，装完（PACKAGE_ADDED）由
     * UpdateRestartReceiver 读走并把小五拉起来。
     */
    public static final String KEY_RESTART_AFTER_UPDATE = "restart_after_update";
    private static final String KEY_FP_PREFIX = "pinned_fp_";
    /**
     * 地址簿：SharedPreferences 里存一段 JSON 数组（每项 origin/label/last），
     * 按 last 倒序、最多 {@link #MAX_ADDR_BOOK} 条。外出时可能要连同一台电脑的
     * 多个入口（局域网 IP / Tailscale IP / Tailscale 域名 / 自定义域名），
     * 每次连上的地址记一条，切换时一键换 origin，不必重新手输。
     */
    private static final String KEY_ADDR_BOOK = "addr_book";
    private static final int MAX_ADDR_BOOK = 10;
    /** 供网页调用的原生桥名：window.FridayNative（见 web/src/mobile/native.js）。 */
    private static final String BRIDGE = "FridayNative";

    private android.content.SharedPreferences prefs;

    private FrameLayout root;
    private LinearLayout connectView;
    private LinearLayout offlineView;
    private TextView offlineAddr;
    private TextView offlineDetail;
    private EditText addrInput;
    /** 地址簿区块（连接视图里「连接 / 扫码配对」按钮下方），空列表时整块不渲染。 */
    private LinearLayout addrBookBox;
    private WebView webView;
    /**
     * 挂起的文件选择回调：onShowFileChooser 把回调交给我们，选完（或用户取消）必须
     * 回填一次——不回填的话，网页那个 <input type="file"> 会一直卡在「选择中」，
     * 之后再点「添加图片」也不会有任何反应。
     */
    private ValueCallback<android.net.Uri[]> fileCallback;
    private boolean webReady = false;
    private volatile String currentOrigin = null;
    /** 本次扫码是否由网页发起（网页要拿回扫描结果自己解析）。 */
    private boolean scanForWeb = false;
    /** TLS 探测指纹缓存（host → sha256）：一次连接内避免反复握手。 */
    private final java.util.Map<String, String> fpCache = new java.util.concurrent.ConcurrentHashMap<>();
    /**
     * 首屏连不上时的自动重连次数上限（退避 1s/2s/4s/8s/16s）。
     *
     * 为什么要有它：应用内更新装完会自动重启，重启那一刻服务器可能还没就绪
     * （电脑端也在重启、或网络刚连上）。这时直接甩离线页要用户手动点重试——
     * 自己退避重连几遍，多半就通了，通了就是「重启完自动连上」，不用人管。
     */
    private static final int AUTO_RETRY_MAX = 5;
    /** 已自动重连的次数（连上后清零）。 */
    private int autoRetry = 0;
    /** 加载代次：换地址/重连时自增，作废上一次挂起的重试。 */
    private int loadGen = 0;

    /** 图片选择器（网页 <input type="file"> 发起，见 chromeClient）。 */
    private final androidx.activity.result.ActivityResultLauncher<Intent> filePicker =
            registerForActivityResult(
                    new androidx.activity.result.contract.ActivityResultContracts.StartActivityForResult(),
                    result -> {
                        ValueCallback<android.net.Uri[]> cb = fileCallback;
                        fileCallback = null; // 无论成败都只回填一次
                        if (cb != null) cb.onReceiveValue(pickedUris(result.getResultCode(), result.getData()));
                    });

    private final androidx.activity.result.ActivityResultLauncher<ScanOptions> scanLauncher =
            registerForActivityResult(new ScanContract(), result -> {
                String text = result.getContents();
                if (scanForWeb) {
                    // 网页发起的扫码：结果交回网页自己解析（配对链接 / 纯地址）
                    scanForWeb = false;
                    notifyScanResult(text == null ? "" : text);
                    return;
                }
                if (text != null) handleScannedUrl(text);
            });

    @Override
    protected void onCreate(Bundle savedInstanceState) {
        super.onCreate(savedInstanceState);
        prefs = getSharedPreferences(PREFS, MODE_PRIVATE);

        // debug 包开放 WebView CDP（chrome://inspect / adb forward），方便联调
        if (BuildConfig.DEBUG) {
            WebView.setWebContentsDebuggingEnabled(true);
        }

        root = new FrameLayout(this);
        setContentView(root);

        buildConnectView();
        buildOfflineView();
        buildWebView();

        root.addView(connectView, new FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT));
        root.addView(webView, new FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT));
        root.addView(offlineView, new FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT));

        String saved = prefs.getString(KEY_ADDR, null);
        if (saved != null) {
            openWebView(saved, null);
        } else {
            showConnect();
        }

        getOnBackPressedDispatcher().addCallback(this, new OnBackPressedCallback(true) {
            @Override
            public void handleOnBackPressed() {
                if (webReady && webView.canGoBack()) {
                    webView.goBack();
                } else {
                    moveTaskToBack(true); // 驻留：回桌面不销毁，登录态保留在 WebView
                }
            }
        });
    }

    /* ---------- 视图切换 ---------- */

    private void showConnect() {
        webReady = false;
        connectView.setVisibility(View.VISIBLE);
        webView.setVisibility(View.GONE);
        offlineView.setVisibility(View.GONE);
        refreshAddrBook(); // 每次回到连接页都重画：地址簿可能刚被连接动作改过
    }

    /**
     * 服务器不在线的人话页：Chromium 自带的 net::ERR_CONNECTION_REFUSED 错误页
     * 对用户没有意义（还带一串英文错误码），这里用原生页替掉——说清「服务器不在线」
     * 与怎么修，并给重试 / 换地址两个出口。
     */
    private void showOffline(String reason) {
        webReady = false;
        connectView.setVisibility(View.GONE);
        webView.setVisibility(View.GONE);
        offlineView.setVisibility(View.VISIBLE);
        if (offlineDetail != null) {
            offlineDetail.setText(reason == null || reason.isEmpty()
                    ? "没能连上这台电脑上的 Friday。请确认电脑端正在运行、"
                    + "手机与电脑连的是同一个 Wi-Fi、地址没写错。"
                    : reason);
        }
    }

    /* ---------- 连接视图 ---------- */

    /* ---------- 连接视图（现代移动 App 风） ---------- */

    // 设计令牌：与 Friday 桌面端的 indigo 主色系对齐，浅色渐变背景 + 白色卡片
    private static final int C_BG_TOP = 0xFFEEF2FF;     // 背景渐变上端（淡 indigo）
    private static final int C_BG_BOTTOM = 0xFFF8FAFC;  // 背景渐变下端
    private static final int C_CARD = 0xFFFFFFFF;       // 卡片底
    private static final int C_FG = 0xFF0F172A;         // 主文字
    private static final int C_MUTED = 0xFF64748B;      // 次要文字
    private static final int C_FAINT = 0xFF94A3B8;      // 辅助文字
    private static final int C_BORDER = 0xFFE2E8F0;     // 输入框描边
    private static final int C_INDIGO = 0xFF4F46E5;     // 主色（按钮/焦点/当前项）
    private static final int C_INDIGO_DEEP = 0xFF7C3AED; // 渐变另一端
    private static final int C_PILL_BG = 0xFFEEF2FF;    // 「切换」pill 底

    /** 线性渐变背景（连接页整页 + 主按钮/logo 块共用）。 */
    private GradientDrawable gradient(int from, int to, float cornerPx, int angle) {
        GradientDrawable d = new GradientDrawable(
                GradientDrawable.Orientation.TL_BR, new int[]{from, to});
        if (cornerPx > 0) d.setCornerRadius(cornerPx);
        d.setGradientCenter(0.3f, 0.3f);
        if (angle >= 0) d.setOrientation(angleFor(angle));
        return d;
    }

    private static GradientDrawable.Orientation angleFor(int angle) {
        switch (angle) {
            case 0: return GradientDrawable.Orientation.LEFT_RIGHT;
            case 45: return GradientDrawable.Orientation.TL_BR;
            case 90: return GradientDrawable.Orientation.TOP_BOTTOM;
            default: return GradientDrawable.Orientation.TL_BR;
        }
    }

    /** 白色圆角卡片（可带描边）。 */
    private GradientDrawable card(float cornerPx, int strokeColor, float strokePx) {
        GradientDrawable d = new GradientDrawable();
        d.setColor(C_CARD);
        d.setCornerRadius(cornerPx);
        if (strokeColor != 0) {
            d.setStroke((int) strokePx, strokeColor);
        }
        return d;
    }

    private void buildConnectView() {
        connectView = new LinearLayout(this);
        connectView.setOrientation(LinearLayout.VERTICAL);
        connectView.setBackground(gradient(C_BG_TOP, C_BG_BOTTOM, 0, 90));
        connectView.setPadding(dp(24), dp(56), dp(24), dp(24));
        connectView.setGravity(Gravity.CENTER_HORIZONTAL);
        connectView.setVisibility(View.GONE);
        ScrollView scroll = new ScrollView(this);
        scroll.setFillViewport(true);
        scroll.setVerticalScrollBarEnabled(false);
        LinearLayout page = new LinearLayout(this);
        page.setOrientation(LinearLayout.VERTICAL);
        page.setGravity(Gravity.CENTER_HORIZONTAL);
        scroll.addView(page, new ScrollView.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT));
        connectView.addView(scroll, new ViewGroup.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.MATCH_PARENT));

        // 品牌块：渐变圆角方形 + 白色首字
        TextView logo = new TextView(this);
        logo.setText("小");
        logo.setTextColor(0xFFFFFFFF);
        logo.setTextSize(24);
        logo.setGravity(Gravity.CENTER);
        logo.setTypeface(android.graphics.Typeface.DEFAULT_BOLD);
        logo.setBackground(gradient(C_INDIGO, C_INDIGO_DEEP, dp(18), 45));
        logo.setElevation(dp(4));
        page.addView(logo, new LinearLayout.LayoutParams(dp(56), dp(56)));

        // 大标题 + 副标题（左对齐，现代移动 App 的 hero 区）
        TextView title = new TextView(this);
        title.setText("连接到 Friday");
        title.setTextColor(C_FG);
        title.setTextSize(26);
        title.setTypeface(android.graphics.Typeface.DEFAULT_BOLD);
        page.addView(title, new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT));
        // 标题/logo 都左对齐：整页内容从 logo 起左对齐排布
        ((LinearLayout.LayoutParams) logo.getLayoutParams()).gravity = Gravity.START;
        ((LinearLayout.LayoutParams) title.getLayoutParams()).gravity = Gravity.START;
        title.setPadding(0, dp(18), 0, 0);

        TextView sub = new TextView(this);
        sub.setText("输入电脑上 Friday 的服务地址，或扫码一次配对");
        sub.setTextColor(C_MUTED);
        sub.setTextSize(14);
        sub.setPadding(0, dp(6), 0, 0);
        page.addView(sub, new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT,
                0));
        ((LinearLayout.LayoutParams) sub.getLayoutParams()).gravity = Gravity.START;

        // 地址输入卡：白色圆角容器 + 前缀图标 + 无背景输入框
        LinearLayout inputCard = new LinearLayout(this);
        inputCard.setOrientation(LinearLayout.HORIZONTAL);
        inputCard.setGravity(Gravity.CENTER_VERTICAL);
        inputCard.setBackground(card(dp(16), C_BORDER, dp(1)));
        inputCard.setPadding(dp(16), 0, dp(16), 0);
        inputCard.setMinimumHeight(dp(56));

        android.widget.ImageView icon = new android.widget.ImageView(this);
        icon.setImageResource(R.drawable.ic_server);
        icon.setImportantForAccessibility(View.IMPORTANT_FOR_ACCESSIBILITY_NO);
        inputCard.addView(icon, new LinearLayout.LayoutParams(dp(22), dp(22)));

        addrInput = new EditText(this);
        addrInput.setHint("电脑IP:端口");
        addrInput.setInputType(android.text.InputType.TYPE_TEXT_VARIATION_URI);
        addrInput.setSingleLine(true);
        addrInput.setTextSize(16);
        addrInput.setTextColor(C_FG);
        addrInput.setHintTextColor(C_FAINT);
        addrInput.setBackground(null); // 容器就是卡片，输入框自身透明
        addrInput.setPadding(dp(12), dp(14), 0, dp(14));
        inputCard.addView(addrInput, new LinearLayout.LayoutParams(
                0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));
        LinearLayout.LayoutParams inputLp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        inputLp.setMargins(0, dp(24), 0, 0);
        page.addView(inputCard, inputLp);

        // 主按钮：整宽渐变「连接」（触摸目标 54dp ≥ 48dp 规范）
        Button connect = new Button(this);
        connect.setText("连接");
        connect.setTextSize(16);
        connect.setTextColor(0xFFFFFFFF);
        connect.setTypeface(android.graphics.Typeface.DEFAULT_BOLD);
        connect.setAllCaps(false);
        connect.setBackground(gradient(C_INDIGO, C_INDIGO_DEEP, dp(16), 45));
        connect.setStateListAnimator(null);
        connect.setElevation(dp(3));
        connect.setOnClickListener(v -> connect());
        LinearLayout.LayoutParams connectLp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, dp(54));
        connectLp.setMargins(0, dp(16), 0, 0);
        page.addView(connect, connectLp);

        // 次按钮：整宽描边「扫码配对」
        Button scan = new Button(this);
        scan.setText("扫码配对");
        scan.setTextSize(16);
        scan.setTextColor(C_FG);
        scan.setAllCaps(false);
        scan.setBackground(card(dp(16), 0xFFCBD5E1, dp(1)));
        scan.setStateListAnimator(null);
        scan.setOnClickListener(v -> startScan());
        LinearLayout.LayoutParams scanLp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, dp(54));
        scanLp.setMargins(0, dp(12), 0, 0);
        page.addView(scan, scanLp);

        // 地址簿区块：内容由 refreshAddrBook 填，空列表时整块隐藏
        addrBookBox = new LinearLayout(this);
        addrBookBox.setOrientation(LinearLayout.VERTICAL);
        addrBookBox.setPadding(0, dp(24), 0, 0);
        addrBookBox.setVisibility(View.GONE);
        page.addView(addrBookBox, new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT));

        TextView foot = new TextView(this);
        foot.setText("服务端地址 = 电脑的局域网 IP + 局域网端口\n电脑端「设置 → 手机连接」可查看");
        foot.setTextSize(12);
        foot.setTextColor(C_FAINT);
        foot.setGravity(Gravity.CENTER);
        foot.setLineSpacing(dp(3), 1f);
        LinearLayout.LayoutParams footLp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT);
        footLp.gravity = Gravity.CENTER_HORIZONTAL;
        footLp.topMargin = dp(28);
        page.addView(foot, footLp);
    }

    /* ---------- 离线页 ---------- */

    private void buildOfflineView() {
        offlineView = new LinearLayout(this);
        offlineView.setOrientation(LinearLayout.VERTICAL);
        offlineView.setPadding(dp(28), dp(80), dp(28), dp(28));
        offlineView.setGravity(Gravity.CENTER_HORIZONTAL);
        offlineView.setVisibility(View.GONE);

        TextView title = new TextView(this);
        title.setText("服务器不在线");
        title.setTextSize(26);
        title.setGravity(Gravity.CENTER);
        offlineView.addView(title);

        offlineAddr = new TextView(this);
        offlineAddr.setTextSize(13);
        offlineAddr.setAlpha(0.6f);
        offlineAddr.setGravity(Gravity.CENTER);
        offlineAddr.setPadding(0, dp(10), 0, dp(18));
        offlineView.addView(offlineAddr);

        offlineDetail = new TextView(this);
        offlineDetail.setTextSize(15);
        offlineDetail.setAlpha(0.85f);
        offlineDetail.setGravity(Gravity.CENTER);
        offlineDetail.setLineSpacing(dp(4), 1f);
        offlineView.addView(offlineDetail, new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT));

        LinearLayout row = new LinearLayout(this);
        row.setOrientation(LinearLayout.HORIZONTAL);
        row.setPadding(0, dp(28), 0, 0);
        LinearLayout.LayoutParams rowLp = new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);

        Button retry = new Button(this);
        retry.setText("重试连接");
        retry.setOnClickListener(v -> {
            String origin = currentOrigin != null ? currentOrigin : prefs.getString(KEY_ADDR, null);
            if (origin == null) {
                showConnect();
            } else {
                openWebView(origin, null);
            }
        });
        row.addView(retry, new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

        Button change = new Button(this);
        change.setText("换个地址");
        change.setOnClickListener(v -> {
            String origin = currentOrigin != null ? currentOrigin : prefs.getString(KEY_ADDR, null);
            addrInput.setText(origin == null ? "" : origin.replaceFirst("^https://", ""));
            showConnect();
        });
        LinearLayout.LayoutParams changeLp = new LinearLayout.LayoutParams(0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f);
        changeLp.setMarginStart(dp(10));
        row.addView(change, changeLp);

        offlineView.addView(row, rowLp);
    }

    private void connect() {
        String addr = normalizeAddr(addrInput.getText().toString());
        if (addr == null) {
            toast("地址无效：填 电脑IP:端口（例 192.168.10.242:45679）");
            return;
        }
        prefs.edit().putString(KEY_ADDR, addr).apply();
        openWebView(addr, null);
    }

    /** 规范化：缺 scheme 补 https://；只接受 https；返回 origin（scheme://host:port）。 */
    private String normalizeAddr(String raw) {
        String s = raw == null ? "" : raw.trim();
        if (s.isEmpty()) return null;
        if (!s.contains("://")) s = "https://" + s;
        android.net.Uri uri = android.net.Uri.parse(s);
        if (!"https".equals(uri.getScheme()) || uri.getHost() == null) return null;
        return uri.getScheme() + "://" + uri.getAuthority();
    }

    /* ---------- 扫码配对 ---------- */

    private void startScan() {
        ScanOptions opt = new ScanOptions()
                .setDesiredBarcodeFormats(ScanOptions.QR_CODE)
                .setPrompt("扫描电脑端「手机连接」二维码")
                .setBeepEnabled(false)
                .setOrientationLocked(true);
        scanLauncher.launch(opt);
    }

    /**
     * 桌面端二维码两种内容都吃：
     * ① 配对链接 https://host:port/mobile?pair=CODE&fp=FINGERPRINT → 直接开它
     *   （指纹随码校验、免 TOFU；配对码由网页 redeem 换 JWT）。
     * ② 纯地址文本（host:port 或 https://host:port）→ 当服务端地址连。
     */
    private void handleScannedUrl(String raw) {
        String s = raw == null ? "" : raw.trim();
        if (s.isEmpty()) return;
        if (!s.contains("://")) {
            String addr = normalizeAddr(s);
            if (addr == null) {
                toast("二维码里不是服务器地址");
                return;
            }
            prefs.edit().putString(KEY_ADDR, addr).apply();
            openWebView(addr, null);
            return;
        }
        android.net.Uri uri = android.net.Uri.parse(s);
        if (!"https".equals(uri.getScheme()) || uri.getHost() == null) {
            toast("二维码不是 Friday 配对码");
            return;
        }
        connectToUrl(s);
    }

    /**
     * 连到某个地址：记住所址、指纹随码 pin（带外可信通道），再打开目标 URL。
     * 带 ?pair= 的走原链接（网页端 redeem 换 JWT）；不带的一律开 /mobile。
     *
     * 方法名带 Url 后缀：内层 NativeBridge 也有 connectTo(String)（暴露给网页的
     * 桥方法），同名会遮蔽本方法——桥里那层调本层就成了无限递归。
     */
    private void connectToUrl(String raw) {
        String s = raw == null ? "" : raw.trim();
        if (s.isEmpty()) return;
        if (!s.contains("://")) s = "https://" + s;
        android.net.Uri uri = android.net.Uri.parse(s);
        if (!"https".equals(uri.getScheme()) || uri.getHost() == null) {
            toast("地址无效：填 电脑IP:端口（例 192.168.10.242:45679）");
            return;
        }
        String origin = uri.getScheme() + "://" + uri.getAuthority();
        // 优先 pin CA 指纹（cafp）：CA 跨证书重签不变，跨入口（局域网 IP /
        // Tailscale IP / 域名）通用，是稳定的信任锚；旧服务端没有 cafp 时
        // 回退用叶子指纹 fp，保证兼容已装的旧版 APP / 老二维码。
        String fp = uri.getQueryParameter("cafp");
        if (fp == null || fp.length() != 64) fp = uri.getQueryParameter("fp");
        if (fp != null && fp.length() == 64) {
            pinFingerprint(origin, fp); // 扫码即带外可信通道：指纹随码校验，直接 pin
        }
        prefs.edit().putString(KEY_ADDR, origin).apply();

        String query = uri.getEncodedQuery();
        boolean pairing = query != null && query.contains("pair=");
        String full;
        if (pairing) {
            String path = uri.getPath() == null || uri.getPath().isEmpty() ? "/mobile" : uri.getPath();
            full = origin + path + (query == null ? "" : "?" + query);
        } else {
            full = origin + "/mobile";
        }
        openWebView(origin, full);
    }

    /* ---------- WebView ---------- */

    @SuppressLint("SetJavaScriptEnabled")
    private void buildWebView() {
        webView = new WebView(this);
        webView.getSettings().setJavaScriptEnabled(true);
        webView.getSettings().setDomStorageEnabled(true); // 登录态 localStorage
        webView.setVisibility(View.GONE);
        // 网页（移动端登录页）需要「当前服务器地址 / 切换服务器 / 扫码」三件浏览器做不到的事
        webView.addJavascriptInterface(new NativeBridge(), BRIDGE);
        // 文件选择（网页「添加图片」）：WebView 自己不会拉起相册，必须由
        // WebChromeClient.onShowFileChooser 接手——没有它，网页点「添加图片」毫无反应。
        webView.setWebChromeClient(chromeClient());
    }

    /**
     * 文件选择：网页 <input type="file"> 的点击最终落到这里，由壳起系统选择器，
     * 选完把 content:// Uri 交回 WebView（WebView 与本进程同 UID，读得动）。
     */
    private WebChromeClient chromeClient() {
        return new WebChromeClient() {
            @Override
            public boolean onShowFileChooser(WebView view, ValueCallback<android.net.Uri[]> cb,
                                             FileChooserParams params) {
                // 上一次的选择还没回填（异常路径）：先取消，否则输入框会永久卡死。
                if (fileCallback != null) fileCallback.onReceiveValue(null);
                fileCallback = cb;

                Intent intent = new Intent(Intent.ACTION_GET_CONTENT);
                intent.addCategory(Intent.CATEGORY_OPENABLE);
                intent.setType("image/*");
                // 网页 accept 给了具体类型（png/jpeg/webp）就照着收窄：与桌面端同一个
                // 上传口径（内核只认这三种），免得选完 HEIC 才被服务端拒。
                String[] mimes = concreteImageTypes(params == null ? null : params.getAcceptTypes());
                if (mimes != null) intent.putExtra(Intent.EXTRA_MIME_TYPES, mimes);
                if (params != null && params.getMode() == FileChooserParams.MODE_OPEN_MULTIPLE) {
                    intent.putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true); // 网页 input 带 multiple
                }
                try {
                    filePicker.launch(intent);
                } catch (Exception e) {
                    // 这台手机没有可用的选择器：回填 null（等于用户取消），别让网页干等
                    fileCallback = null;
                    cb.onReceiveValue(null);
                    toast("打不开图片选择器");
                }
                return true; // 已由壳接手
            }
        };
    }

    /**
     * 网页 accept 里的具体图片类型 → Intent.EXTRA_MIME_TYPES。
     * 只要出现通配（image 开头带星号，或任意类型）就返回 null：让选择器按 image 全类型收，
     * 不把可选范围收成空（个别机型不认 EXTRA_MIME_TYPES，宁可放宽也别让相册打不开）。
     */
    private static String[] concreteImageTypes(String[] accept) {
        if (accept == null || accept.length == 0) return null;
        java.util.List<String> out = new java.util.ArrayList<>();
        for (String a : accept) {
            if (a == null) continue;
            String t = a.trim().toLowerCase(java.util.Locale.ROOT);
            if (t.isEmpty() || t.contains("*") || !t.startsWith("image/")) return null;
            if (!out.contains(t)) out.add(t);
        }
        return out.isEmpty() ? null : out.toArray(new String[0]);
    }

    /** 选择器结果 → Uri 数组：多选走 ClipData，单选取 data；取消或空结果返回 null。 */
    private static android.net.Uri[] pickedUris(int resultCode, Intent data) {
        if (resultCode != RESULT_OK || data == null) return null;
        ClipData clip = data.getClipData();
        if (clip != null) {
            android.net.Uri[] uris = new android.net.Uri[clip.getItemCount()];
            for (int i = 0; i < clip.getItemCount(); i++) uris[i] = clip.getItemAt(i).getUri();
            return uris;
        }
        return data.getData() != null ? new android.net.Uri[]{ data.getData() } : null;
    }

    private void openWebView(String origin, String fullUrl) {
        currentOrigin = origin;
        // 新的一次连接：作废挂起的自动重试、重试计数清零。
        loadGen++;
        autoRetry = 0;
        // 每次连接（手输 / 扫码 / 地址簿切换 / 网页改地址）都把 origin 记进地址簿，
        // 同一 origin 只留一条并置为最近使用——它是「我常连哪几台电脑」的索引。
        rememberOrigin(origin);
        webReady = false;
        connectView.setVisibility(View.GONE);
        offlineView.setVisibility(View.GONE);
        webView.setVisibility(View.VISIBLE);
        if (offlineAddr != null) {
            offlineAddr.setText(origin == null ? "" : origin.replaceFirst("^https://", ""));
        }
        webView.setWebViewClient(client());
        webView.loadUrl(fullUrl != null ? fullUrl : origin + "/mobile");
    }

    /**
     * 首屏连不上时的自动重连：退避重试若干次（1s/2s/4s/8s/16s），仍不通才给离线页。
     *
     * 应用内更新装完会自动重启，重启那一刻服务器常常还没就绪（电脑端也在重启、
     * 或网络刚连上）。自己多试几遍，多数情况就接上了——用户看到的是「重启完自己
     * 连回去了」，而不是一张要手动点的离线页。
     */
    private void scheduleAutoRetry(String offlineMessage) {
        final String origin = currentOrigin;
        if (origin == null) {
            showOffline(offlineMessage);
            return;
        }
        if (autoRetry >= AUTO_RETRY_MAX) {
            showOffline(offlineMessage);
            return;
        }
        autoRetry++;
        final int gen = loadGen;
        final long delay = 1000L << (autoRetry - 1); // 1s 2s 4s 8s 16s
        webView.postDelayed(() -> {
            // 期间换了地址或已被放弃：这次重试作废。
            if (gen != loadGen || currentOrigin == null || isFinishing()) return;
            webView.loadUrl(origin + "/mobile");
        }, delay);
    }

    private WebViewClient client() {
        return new WebViewClient() {
            @Override
            public void onReceivedSslError(WebView view, SslErrorHandler handler, SslError error) {
                // SslCertificate.saveState() 的 Bundle 黑科技在部分机型（实测三星）
                // 取不出证书字节 → 无法算指纹。改为后台对目标主机做一次真实 TLS
                // 探测拿证书链（trust-all 只为取字节，不作为信任依据），按
                // probeFingerprint 的规则取 CA 指纹，再决定 pin/proceed 或弹 TOFU。
                // 探测期间 handler 挂起加载（探测在后台线程，不卡 UI）。
                android.net.Uri uri = android.net.Uri.parse(currentOrigin == null ? "" : currentOrigin);
                final String host = uri.getHost();
                final int port = uri.getPort() > 0 ? uri.getPort() : 443;
                if (host == null) {
                    handler.cancel();
                    return;
                }
                new Thread(() -> {
                    String fp = fpCache.containsKey(host) ? fpCache.get(host) : probeFingerprint(host, port);
                    if (fp != null) fpCache.put(host, fp);
                    String pinned = prefs.getString(KEY_FP_PREFIX + host, null);
                    boolean ok = fp != null && fp.equals(pinned);
                    runOnUiThread(() -> decideSsl(handler, host, fp, ok));
                }).start();
            }

            @Override
            public void onReceivedError(WebView view, WebResourceRequest request, WebResourceError error) {
                // 只管主框架首屏失败（子资源失败不该把整页换成离线页）
                if (request == null || !request.isForMainFrame()) return;
                CharSequence desc = error == null ? null : error.getDescription();
                scheduleAutoRetry(desc == null || desc.isEmpty()
                        ? null
                        : "没能连接服务器：" + desc + "\n请确认电脑端正在运行、地址与 Wi-Fi 都没问题。");
            }

            @Override
            public void onPageFinished(WebView view, String url) {
                webReady = true;
                autoRetry = 0; // 连上了：自动重连计数清零
            }
        };
    }

    /**
     * SSL 决策（UI 线程）：已 pin 指纹直接放行；否则弹 TOFU；拿不到证书拒绝。
     * fp 是 CA 指纹（见 probeFingerprint），所以弹窗展示的是「CA 指纹」——
     * 桌面端「设置 → 手机连接」页显示的也是 CA 指纹，两边同一个基准才对得上。
     */
    private void decideSsl(SslErrorHandler handler, String host, String fp, boolean pinnedOk) {
        if (pinnedOk) {
            handler.proceed();
            return;
        }
        if (fp == null) { // 探测失败（网络抖动等），宁可拒绝也不放行
            showOffline("读不出服务器的证书，多半是网络不稳或地址不对。可以换个地址再试。");
            handler.cancel();
            return;
        }
        AlertDialog dlg = new AlertDialog.Builder(this)
                .setTitle("是否信任此服务器？")
                .setMessage("CA 证书指纹 (SHA-256)：\n" + groupFingerprint(fp)
                        + "\n\n这是签发服务器证书的 CA 指纹。叶子证书换 IP / 换域名会重签、"
                        + "指纹会变，而 CA 指纹跨入口保持不变，是稳定的核对基准。"
                        + "\n请与电脑端「设置 → 手机连接」页核对一致后选择信任。"
                        + "\n（提示：实时通知依赖系统信任的证书，建议同时安装一次 CA："
                        + (currentOrigin == null ? host : currentOrigin) + "/friday-ca.crt）")
                .setPositiveButton("信任并继续", (d, w) -> {
                    pinHost(host, fp);
                    handler.proceed();
                })
                .setNegativeButton("取消", (d, w) -> handler.cancel())
                .setOnCancelListener(d -> handler.cancel())
                .show();
        // 「信任并继续」必须永远可点：老版本存的是叶子指纹，升级后同一个 host
        // 存的值与新的 CA 指纹必然不等（会判定成「指纹变化」重新确认）。
        // 万一按钮被禁用，用户就被锁死在「永远连不上」的循环里，所以显式打开。
        dlg.getButton(AlertDialog.BUTTON_POSITIVE).setEnabled(true);
    }

    /**
     * 对 host:port 做一次真实 TLS 握手，算出「信任锚指纹」。
     *
     * 为什么取 CA（证书链上的签发者）而不是叶子：
     * 叶子证书在服务端换 IP / 换域名时会重新签发，指纹随之改变——用户从局域网
     * 切到 Tailscale IP 或自己的域名，就必须重新人工确认一次；而 CA 私钥只留在
     * 内核数据目录里，重签证书时 CA 本身不变，指纹恒定，可以跨入口（局域网 IP /
     * Tailscale IP / 域名）复用同一份信任锚，「换个网络就连不上」这类循环确认
     * 也就消失了。
     *
     * 链长 ≥2 时取 chain[1]（签发者 CA，与服务端下发的 cafp 参数同源）；
     * 链长为 1（服务端只发叶子）时回退取 chain[0]。
     * 信任管理器放行一切——我们只要证书字节本身（指纹算完由人眼/扫码带外比对），
     * 不在这里做信任决策。3 秒超时，失败返回 null。
     */
    private String probeFingerprint(String host, int port) {
        javax.net.ssl.TrustManager[] trustAll = new javax.net.ssl.TrustManager[]{
                new javax.net.ssl.X509TrustManager() {
                    public void checkClientTrusted(X509Certificate[] c, String a) {}
                    public void checkServerTrusted(X509Certificate[] c, String a) {}
                    public X509Certificate[] getAcceptedIssuers() { return new X509Certificate[0]; }
                }
        };
        try {
            javax.net.ssl.SSLContext ctx = javax.net.ssl.SSLContext.getInstance("TLS");
            ctx.init(null, trustAll, new SecureRandom());
            javax.net.ssl.SSLSocketFactory f = ctx.getSocketFactory();
            try (javax.net.ssl.SSLSocket socket = (javax.net.ssl.SSLSocket) f.createSocket()) {
                socket.connect(new java.net.InetSocketAddress(host, port), 3000);
                socket.setSoTimeout(3000);
                socket.startHandshake();
                java.security.cert.Certificate[] chain = socket.getSession().getPeerCertificates();
                if (chain == null || chain.length == 0) return null;
                // 信任锚取 CA（chain[1]）；只有叶子时回退取 chain[0]
                java.security.cert.Certificate anchor = chain.length >= 2 ? chain[1] : chain[0];
                MessageDigest md = MessageDigest.getInstance("SHA-256");
                byte[] digest = md.digest(anchor.getEncoded());
                StringBuilder sb = new StringBuilder();
                for (byte b : digest) sb.append(String.format("%02x", b));
                return sb.toString();
            }
        } catch (Exception e) {
            return null;
        }
    }

    private void pinFingerprint(String origin, String fp) {
        // key 必须与 onReceivedSslError 里的查询一致：getHost() 不含端口
        String host = android.net.Uri.parse(origin).getHost();
        if (host == null) return;
        pinHost(host, fp);
    }

    /** 写入信任锚指纹（CA 指纹）。key 不含端口：同一台电脑换入口端口不变。 */
    private void pinHost(String host, String fp) {
        if (host == null || fp == null) return;
        prefs.edit().putString(KEY_FP_PREFIX + host, fp).apply();
    }

    private String groupFingerprint(String fp) {
        StringBuilder sb = new StringBuilder();
        for (int i = 0; i < fp.length(); i += 2) {
            if (i > 0 && i % 8 == 0) sb.append('\n');
            else if (i > 0) sb.append(' ');
            sb.append(fp, i, Math.min(i + 2, fp.length()));
        }
        return sb.toString();
    }

    /* ---------- 地址簿（多入口快速切换） ---------- */

    /** 地址簿条目：origin 全量地址、label 显示用（host:port）、last 最近使用时间。 */
    private static class AddrEntry {
        final String origin;
        final String label;
        final long last;
        AddrEntry(String origin, String label, long last) {
            this.origin = origin;
            this.label = label;
            this.last = last;
        }
    }

    /**
     * 读地址簿。JSON 解析失败（脏数据、手改过的 prefs、旧格式）一律当空地址簿，
     * 绝不让 APP 因为读 prefs 而崩——地址簿只是便捷入口，坏了也不该连不上。
     */
    private java.util.List<AddrEntry> loadAddrBook() {
        java.util.List<AddrEntry> list = new java.util.ArrayList<>();
        String raw = prefs.getString(KEY_ADDR_BOOK, null);
        if (raw == null || raw.isEmpty()) return list;
        try {
            JSONArray arr = new JSONArray(raw);
            for (int i = 0; i < arr.length(); i++) {
                JSONObject o = arr.optJSONObject(i);
                if (o == null) continue;
                String origin = o.optString("origin", "");
                if (origin.isEmpty()) continue;
                String label = o.optString("label", "");
                if (label.isEmpty()) label = originLabel(origin);
                list.add(new AddrEntry(origin, label, o.optLong("last", 0L)));
            }
        } catch (Exception e) {
            list.clear(); // 脏数据：当作没有地址簿
        }
        java.util.Collections.sort(list, new java.util.Comparator<AddrEntry>() {
            @Override
            public int compare(AddrEntry a, AddrEntry b) {
                return Long.compare(b.last, a.last); // 最近使用的排前面
            }
        });
        return list;
    }

    private void saveAddrBook(java.util.List<AddrEntry> list) {
        JSONArray arr = new JSONArray();
        for (AddrEntry e : list) {
            JSONObject o = new JSONObject();
            try {
                o.put("origin", e.origin);
                o.put("label", e.label);
                o.put("last", e.last);
            } catch (Exception ignored) {
                continue; // 单条序列化失败就跳过这一条，不影响其它条目
            }
            arr.put(o);
        }
        prefs.edit().putString(KEY_ADDR_BOOK, arr.toString()).apply();
    }

    /**
     * 记一次连接成功的 origin：同一 origin 只留一条（更新 label 与 last），
     * 按 last 倒序，超出上限丢最旧的。调用点是所有连接路径的汇合处 openWebView。
     */
    private void rememberOrigin(String origin) {
        if (origin == null || origin.isEmpty()) return;
        java.util.List<AddrEntry> list = loadAddrBook();
        for (int i = list.size() - 1; i >= 0; i--) {
            if (list.get(i).origin.equals(origin)) list.remove(i); // 同一地址只保留一条
        }
        list.add(new AddrEntry(origin, originLabel(origin), System.currentTimeMillis()));
        java.util.Collections.sort(list, new java.util.Comparator<AddrEntry>() {
            @Override
            public int compare(AddrEntry a, AddrEntry b) {
                return Long.compare(b.last, a.last);
            }
        });
        while (list.size() > MAX_ADDR_BOOK) {
            list.remove(list.size() - 1);
        }
        saveAddrBook(list);
    }

    /** 显示用标签：host:port（去掉 scheme），如 192.168.8.148:45679。 */
    private String originLabel(String origin) {
        android.net.Uri uri = android.net.Uri.parse(origin);
        String host = uri.getHost();
        if (host == null) return origin.replaceFirst("^https://", "");
        int port = uri.getPort();
        return port > 0 ? host + ":" + port : host;
    }

    /**
     * 渲染地址簿区块：每条一张白色圆角卡（label + 右侧「切换」pill），当前连接的
     * 那条加 indigo 圆点并把 pill 变成灰底「当前」（不可点）。空列表时整块不渲染。
     */
    private void refreshAddrBook() {
        if (addrBookBox == null) return;
        addrBookBox.removeAllViews();
        java.util.List<AddrEntry> list = loadAddrBook();
        if (list.isEmpty()) {
            addrBookBox.setVisibility(View.GONE);
            return;
        }
        addrBookBox.setVisibility(View.VISIBLE);

        TextView title = new TextView(this);
        title.setText("已保存的地址");
        title.setTextSize(13);
        title.setTextColor(C_FAINT);
        title.setPadding(0, 0, 0, dp(10));
        addrBookBox.addView(title, new LinearLayout.LayoutParams(
                ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT));

        for (AddrEntry e : list) {
            final String origin = e.origin;
            boolean isCurrent = origin.equals(currentOrigin);

            // 每条一张卡：白底 16dp 圆角，当前条加 indigo 描边
            LinearLayout rowCard = new LinearLayout(this);
            rowCard.setOrientation(LinearLayout.HORIZONTAL);
            rowCard.setGravity(Gravity.CENTER_VERTICAL);
            rowCard.setBackground(card(dp(16), isCurrent ? C_INDIGO : 0, isCurrent ? dp(1.5f) : 0));
            rowCard.setPadding(dp(14), dp(12), dp(8), dp(12));
            LinearLayout.LayoutParams cardLp = new LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.MATCH_PARENT, ViewGroup.LayoutParams.WRAP_CONTENT);
            cardLp.topMargin = dp(8);
            addrBookBox.addView(rowCard, cardLp);

            if (isCurrent) {
                View dot = new View(this);
                GradientDrawable dotBg = new GradientDrawable();
                dotBg.setColor(C_INDIGO);
                dotBg.setShape(GradientDrawable.OVAL);
                dot.setBackground(dotBg);
                LinearLayout.LayoutParams dotLp = new LinearLayout.LayoutParams(dp(8), dp(8));
                dotLp.setMarginEnd(dp(10));
                rowCard.addView(dot, dotLp);
            }

            LinearLayout col = new LinearLayout(this);
            col.setOrientation(LinearLayout.VERTICAL);
            TextView label = new TextView(this);
            label.setText(e.label);
            label.setTextSize(15);
            label.setTextColor(C_FG);
            label.setTypeface(isCurrent ? android.graphics.Typeface.DEFAULT_BOLD
                    : android.graphics.Typeface.DEFAULT);
            col.addView(label, new LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.WRAP_CONTENT, ViewGroup.LayoutParams.WRAP_CONTENT));
            rowCard.addView(col, new LinearLayout.LayoutParams(
                    0, ViewGroup.LayoutParams.WRAP_CONTENT, 1f));

            // 右侧操作：当前条显示灰底「当前」，其余给 indigo 浅底「切换」pill
            Button act = new Button(this);
            act.setTextSize(13);
            act.setAllCaps(false);
            act.setStateListAnimator(null);
            act.setMinWidth(0);
            act.setMinimumWidth(0);
            GradientDrawable pill = new GradientDrawable();
            pill.setCornerRadius(dp(14));
            if (isCurrent) {
                pill.setColor(0xFFF1F5F9);
                act.setText("当前");
                act.setTextColor(C_FAINT);
                act.setEnabled(false);
            } else {
                pill.setColor(C_PILL_BG);
                act.setText("切换");
                act.setTextColor(C_INDIGO);
                act.setOnClickListener(v -> {
                    prefs.edit().putString(KEY_ADDR, origin).apply();
                    openWebView(origin, null); // 与手输地址同一条路径：pin、地址簿、离线页都照旧
                });
            }
            act.setBackground(pill);
            act.setPadding(dp(14), 0, dp(14), 0);
            rowCard.addView(act, new LinearLayout.LayoutParams(
                    ViewGroup.LayoutParams.WRAP_CONTENT, dp(32)));
        }
    }

    /* ---------- 原生桥（网页 → 壳） ---------- */

    /**
     * 移动端网页需要的三件浏览器做不到的事，交给壳做：
     * ① 取当前服务器地址（网页登录页回填输入框）；
     * ② 切换服务器（网页改了地址 → 壳换 origin 重载，证书信任与地址记忆都在壳侧）；
     * ③ 扫码（网页点图标 → 壳起原生扫码页 → 结果回填网页）。
     * 网页侧封装见 web/src/mobile/native.js；浏览器直访时该桥不存在，一律降级。
     */
    private class NativeBridge {

        @JavascriptInterface
        public boolean isApp() {
            return true;
        }

        @JavascriptInterface
        public String getServerAddress() {
            String o = currentOrigin != null ? currentOrigin : prefs.getString(KEY_ADDR, null);
            return o == null ? "" : o;
        }

        @JavascriptInterface
        public void setServerAddress(String addr) {
            final String target = addr;
            runOnUiThread(() -> {
                String origin = normalizeAddr(target);
                if (origin == null) {
                    toast("地址无效：填 电脑IP:端口（例 192.168.10.242:45679）");
                    return;
                }
                prefs.edit().putString(KEY_ADDR, origin).apply();
                openWebView(origin, null);
            });
        }

        /**
         * 跳到另一个服务器（网页登录页换了地址，或扫到了别的电脑的码）。
         * 走壳的 connectTo：证书信任与地址记忆都在壳侧，配对链接的指纹随码 pin 也在壳侧做。
         */
        @JavascriptInterface
        public void connectTo(String url) {
            final String target = url;
            runOnUiThread(() -> connectToUrl(target));
        }

        @JavascriptInterface
        public void scanQrCode() {
            runOnUiThread(() -> {
                scanForWeb = true;
                startScan();
            });
        }

        /* ---------- 应用内更新（见 docs/APP-UPDATE.md §七） ---------- */

        /** 壳版本名（与 latest.json.version、APK 文件名同口径，构建时注入）。 */
        @JavascriptInterface
        public String getVersionName() {
            return BuildConfig.VERSION_NAME;
        }

        /** 壳版本码：系统安装器判断「能不能覆盖安装」的依据。 */
        @JavascriptInterface
        public int getVersionCode() {
            return BuildConfig.VERSION_CODE;
        }

        /** 已授权「安装未知应用」？未授权时页面先引导去授权，再回来点安装。 */
        @JavascriptInterface
        public boolean canInstall() {
            // minSdk 26（Android 8.0）：canRequestPackageInstalls 恒可用
            return getPackageManager().canRequestPackageInstalls();
        }

        /** 跳「安装未知应用」授权页（本包的），用户授权后回来再点一次安装。 */
        @JavascriptInterface
        public void openInstallPermissionSettings() {
            runOnUiThread(() -> {
                try {
                    Intent i = new Intent(android.provider.Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                            android.net.Uri.parse("package:" + getPackageName()));
                    startActivity(i);
                } catch (Exception e) {
                    toast("打不开授权设置，请到系统设置里手动允许安装应用");
                }
            });
        }

        /**
         * 下载 APK 并拉起系统安装器。URL 只接受 https（清单来自内核 /api/update，
         * 资产地址由它给出）；下载在后台线程，进度与结果经
         * window.__fridayUpdateEvent({state, received, total, message}) 回传页面
         * （网页侧封装见 native.js 的 onUpdateEvent）。
         *
         * 不做静默安装：下载校验完成后必然经过系统安装器确认（docs/APP-UPDATE.md §一.3）。
         */
        @JavascriptInterface
        public void downloadAndInstall(String url, String sha256, String version) {
            final String fUrl = url == null ? "" : url.trim();
            final String fSha = sha256 == null ? "" : sha256.trim();
            final String fVer = version == null ? "" : version.trim();
            if (!fUrl.startsWith("https://")) {
                notifyUpdateEvent("error", 0, 0, "更新地址不是 https，已拒绝下载");
                return;
            }
            if (fSha.length() != 64) {
                notifyUpdateEvent("error", 0, 0, "更新清单缺少有效的 sha256，已拒绝下载");
                return;
            }
            if (!getPackageManager().canRequestPackageInstalls()) {
                // 先引导授权再下载：免得下载完了才发现装不了。
                notifyUpdateEvent("permission", 0, 0, "需要「安装未知应用」授权");
                return;
            }
            new Thread(() -> downloadUpdateApk(fUrl, fSha, fVer)).start();
        }
    }

    /* ---------- 更新 APK 下载与安装 ---------- */

    /** 单飞：同一时刻只允许一个更新下载任务（重复调用直接忽略，页面自己轮询事件）。 */
    private volatile boolean updateDownloading = false;

    /**
     * 下载 → 校验 sha256 → FileProvider 拉起安装器。任何失败都删掉半成品并回传
     * state=error，绝不把校验不过的包交给系统安装器。
     */
    private void downloadUpdateApk(String url, String expectSha, String version) {
        if (updateDownloading) return;
        updateDownloading = true;
        java.io.File dst = null;
        try {
            java.io.File dir = new java.io.File(getCacheDir(), "update");
            if (!dir.exists() && !dir.mkdirs()) throw new Exception("无法创建更新目录");
            // 清掉上一次没装成的旧包：同版本重装、半成品都不该留
            for (java.io.File f : dir.listFiles()) f.delete();
            dst = new java.io.File(dir, version + ".apk");

            javax.net.ssl.HttpsURLConnection conn =
                    (javax.net.ssl.HttpsURLConnection) new java.net.URL(url).openConnection();
            conn.setConnectTimeout(15000);
            conn.setReadTimeout(30000);
            conn.setInstanceFollowRedirects(true);
            int code = conn.getResponseCode();
            if (code != 200) throw new Exception("下载失败：HTTP " + code);
            long total = conn.getContentLength();
            MessageDigest md = MessageDigest.getInstance("SHA-256");
            long received = 0, lastTick = 0;
            try (java.io.InputStream in = conn.getInputStream();
                 java.io.FileOutputStream out = new java.io.FileOutputStream(dst)) {
                byte[] buf = new byte[64 * 1024];
                int n;
                while ((n = in.read(buf)) > 0) {
                    out.write(buf, 0, n);
                    md.update(buf, 0, n);
                    received += n;
                    // 进度按 64KB 步进回传，不逐字节刷 WebView（evaluateJavascript 有开销）
                    if (received - lastTick >= 64 * 1024 || (total > 0 && received >= total)) {
                        lastTick = received;
                        notifyUpdateEvent("downloading", received, total, "");
                    }
                }
            }
            StringBuilder sb = new StringBuilder();
            for (byte b : md.digest()) sb.append(String.format("%02x", b));
            if (!sb.toString().equalsIgnoreCase(expectSha)) {
                dst.delete();
                throw new Exception("更新包校验失败（sha256 不符），已删除下载文件");
            }
            notifyUpdateEvent("ready", received, total, "");
            installUpdateApk(dst);
        } catch (Exception e) {
            if (dst != null) dst.delete();
            notifyUpdateEvent("error", 0, 0, e.getMessage() == null ? "下载更新失败" : e.getMessage());
        } finally {
            updateDownloading = false;
        }
    }

    /** 经 FileProvider 把 APK 交给系统安装器（用户在安装器里确认，进程会被杀掉）。 */
    private void installUpdateApk(java.io.File apk) {
        runOnUiThread(() -> {
            try {
                android.net.Uri uri = androidx.core.content.FileProvider.getUriForFile(
                        this, getPackageName() + ".fileprovider", apk);
                Intent i = new Intent(Intent.ACTION_VIEW);
                i.setDataAndType(uri, "application/vnd.android.package-archive");
                i.addFlags(Intent.FLAG_GRANT_READ_URI_PERMISSION | Intent.FLAG_ACTIVITY_NEW_TASK);
                // 装完把小五自动拉起来：安装会替换本包并杀掉当前进程，「装完再启动」
                // 的代码不会执行——只能等系统的 PACKAGE_ADDED 广播（见
                // UpdateRestartReceiver）。先把标记记上。
                prefs.edit().putBoolean(KEY_RESTART_AFTER_UPDATE, true).apply();
                startActivity(i);
                notifyUpdateEvent("installing", 0, 0, "安装完成后小五会自动重启");
            } catch (Exception e) {
                toast("拉起安装器失败：" + (e.getMessage() == null ? e : e.getMessage()));
                notifyUpdateEvent("error", 0, 0, "拉起安装器失败，请重试");
            }
        });
    }

    /** 把更新事件回传网页（必须在 UI 线程调 evaluateJavascript）。 */
    private void notifyUpdateEvent(String state, long received, long total, String message) {
        runOnUiThread(() -> {
            if (webView == null) return;
            try {
                JSONObject o = new JSONObject();
                o.put("state", state);
                o.put("received", received);
                o.put("total", total);
                o.put("message", message == null ? "" : message);
                webView.evaluateJavascript(
                        "window.__fridayUpdateEvent && window.__fridayUpdateEvent(" + o + ");", null);
            } catch (Exception e) {
                // 页面已刷新/未注册回调：忽略，用户重开弹层重新检查即可
            }
        });
    }

    /** 把网页注册的回调 window.__fridayScanCallback 叫起来，把扫描结果交回网页。 */
    private void notifyScanResult(String text) {
        if (webView == null) return;
        String js = "window.__fridayScanCallback && window.__fridayScanCallback("
                + JSONObject.quote(text == null ? "" : text) + ");";
        try {
            webView.evaluateJavascript(js, null);
        } catch (Exception e) {
            // 网页还没注册回调或已卸载：忽略（用户取消扫码是正常路径）
        }
    }

    /* ---------- 杂项 ---------- */

    private void toast(String msg) {
        Toast.makeText(this, msg, Toast.LENGTH_LONG).show();
    }

    private int dp(int v) {
        return Math.round(v * getResources().getDisplayMetrics().density);
    }

    private int dp(float v) {
        return Math.round(v * getResources().getDisplayMetrics().density);
    }
}
