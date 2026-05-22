package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/kleinai/backend/pkg/proxyx"
)

const (
	codexOAuthClientID     = "app_EMoamEEZ73f0CkXaXp7hrann"
	codexOAuthAuthorizeURL = "https://auth.openai.com/oauth/authorize"
	codexOAuthTokenURL     = "https://auth.openai.com/oauth/token"
	codexOAuthRedirectURI  = "http://localhost:1455/auth/callback"
	codexOAuthScope        = "openid profile email offline_access"

	defaultListenAddr = "127.0.0.1:1455"
	defaultOutputName = "chatgpt-refresh-token"
	callbackPath      = "/auth/callback"
	startPath         = "/auth/start"
	grokPath          = "/grok"
	grokExtensionPath = "/grok/extension.zip"
	egressProbeURL    = "https://ipinfo.io/json"
	webSessionURL     = "https://chatgpt.com/api/auth/session"
	grokWebURL        = "https://grok.com/"
)

var detectEgress = detectEgressInfo

var newOAuthHTTPClient = buildOAuthHTTPClient

var exchangeCodeFunc = exchangeCode

type callbackResult struct {
	Code string
	Err  error
}

type oauthFlow struct {
	Verifier  string
	CreatedAt time.Time
	ProxyURL  string
}

type tokenResponse struct {
	AccessToken  string `json:"access_token,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	IDToken      string `json:"id_token,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	Scope        string `json:"scope,omitempty"`
	ExpiresIn    int    `json:"expires_in,omitempty"`
	ExpiresAt    string `json:"expires_at,omitempty"`
}

type tokenExchangeHTTPError struct {
	StatusCode int
	Body       []byte
	Message    string
}

func (e *tokenExchangeHTTPError) Error() string {
	return fmt.Sprintf("token exchange failed: status=%d body=%s", e.StatusCode, e.Message)
}

type localEnvironmentInfo struct {
	OK         bool   `json:"ok"`
	ProbeURL   string `json:"probe_url,omitempty"`
	IP         string `json:"ip,omitempty"`
	City       string `json:"city,omitempty"`
	Region     string `json:"region,omitempty"`
	Country    string `json:"country,omitempty"`
	Org        string `json:"org,omitempty"`
	Timezone   string `json:"timezone,omitempty"`
	DetectedAt string `json:"detected_at"`
	Error      string `json:"error,omitempty"`
}

type grokTokenParseResult struct {
	OK              bool     `json:"ok"`
	SSO             string   `json:"sso,omitempty"`
	SSORW           string   `json:"sso_rw,omitempty"`
	CFClearance     string   `json:"cf_clearance,omitempty"`
	Recommended     string   `json:"recommended_grok_token,omitempty"`
	RecommendedName string   `json:"recommended_name,omitempty"`
	Provider        string   `json:"provider"`
	AuthType        string   `json:"auth_type"`
	HasSSORW        bool     `json:"has_sso_rw"`
	HasCFClearance  bool     `json:"has_cf_clearance"`
	CookieNames     []string `json:"cookie_names,omitempty"`
	Error           string   `json:"error,omitempty"`
}

type oauthServer struct {
	redirectURI      string
	outputDir        string
	displayOutputDir string
	client           *http.Client

	mu    sync.Mutex
	flows map[string]oauthFlow
}

func main() {
	var (
		serve       = flag.Bool("serve", false, "run a persistent local OAuth helper server")
		listen      = flag.String("listen", defaultListenAddr, "listen address")
		redirectURI = flag.String("redirect-uri", codexOAuthRedirectURI, "OAuth redirect URI")
		outputDir   = flag.String("output-dir", defaultDesktopDir(), "directory where token JSON files are saved")
		displayDir  = flag.String("display-output-dir", "", "path shown to the user when it differs from output-dir")
		timeout     = flag.Duration("timeout", 5*time.Minute, "one-shot callback timeout")
	)
	flag.Parse()

	if *serve {
		if err := runServeMode(*listen, *redirectURI, *outputDir, *displayDir); err != nil {
			exitErr(err)
		}
		return
	}

	if err := runOneShotMode(*listen, *redirectURI, *outputDir, *displayDir, *timeout); err != nil {
		exitErr(err)
	}
}

func runServeMode(listenAddr string, redirectURI string, outputDir string, displayOutputDir string) error {
	app := &oauthServer{
		redirectURI:      redirectURI,
		outputDir:        outputDir,
		displayOutputDir: displayOutputDir,
		client:           &http.Client{Timeout: 20 * time.Second},
		flows:            make(map[string]oauthFlow),
	}

	server := &http.Server{
		Addr:              listenAddr,
		Handler:           app.routes(),
		ReadHeaderTimeout: 5 * time.Second,
	}

	fmt.Println("ChatGPT refresh token helper is running:")
	fmt.Println("  http://127.0.0.1:1455")
	fmt.Println("Token JSON files will be saved to:")
	fmt.Println("  " + app.userVisibleOutputDir())
	fmt.Println("Press Ctrl+C through scripts/start.sh to stop it with the local stack.")
	return server.ListenAndServe()
}

func runOneShotMode(listenAddr string, redirectURI string, outputDir string, displayOutputDir string, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	state, err := randomHex(16)
	if err != nil {
		return err
	}
	verifier, challenge, err := generatePKCEPair()
	if err != nil {
		return err
	}

	resultCh := make(chan callbackResult, 1)
	server := &http.Server{
		Addr:              listenAddr,
		ReadHeaderTimeout: 5 * time.Second,
		Handler:           oneShotCallbackHandler(state, resultCh),
	}

	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen %s failed; the OpenAI Codex redirect_uri requires port 1455: %w", listenAddr, err)
	}
	defer ln.Close()

	go func() {
		if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			resultCh <- callbackResult{Err: err}
		}
	}()
	defer shutdownServer(server)

	authorizeURL, err := buildAuthorizeURL(state, challenge, redirectURI)
	if err != nil {
		return err
	}

	fmt.Println("Open this URL and sign in with the ChatGPT account you want to authorize:")
	fmt.Println(authorizeURL)
	fmt.Println()
	fmt.Println("Waiting for callback on " + redirectURI)
	if err := openBrowser(authorizeURL); err != nil {
		fmt.Println("Browser was not opened automatically:", err)
	}

	var cb callbackResult
	select {
	case cb = <-resultCh:
	case <-ctx.Done():
		return errors.New("timed out waiting for OAuth callback")
	}
	if cb.Err != nil {
		return cb.Err
	}

	token, err := exchangeCode(ctx, cb.Code, verifier, redirectURI, &http.Client{Timeout: 20 * time.Second})
	if err != nil {
		return err
	}
	if strings.TrimSpace(token.RefreshToken) == "" {
		return errors.New("token endpoint did not return refresh_token; offline access was not granted")
	}
	token.ExpiresAt = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second).Format(time.RFC3339)

	savePath, err := writeTokenFile(outputDir, token)
	if err != nil {
		return err
	}
	fmt.Println()
	fmt.Println("Token JSON saved to: " + visibleOutputPath(outputDir, displayOutputDir, savePath))
	fmt.Fprintln(os.Stderr, "Keep that file private. The refresh_token can mint new access tokens.")
	return nil
}

func (s *oauthServer) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", s.home)
	mux.HandleFunc(startPath, s.start)
	mux.HandleFunc(callbackPath, s.callback)
	mux.HandleFunc(grokPath, s.grokTokenPage)
	mux.HandleFunc(grokExtensionPath, s.grokExtensionZip)
	return mux
}

func (s *oauthServer) home(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <title>gpt2api Credential Helper / 凭证助手</title>
  <style>
    :root { color-scheme: light; --border: #d0d7de; --muted: #57606a; --bg: #f6f8fa; --ink: #24292f; --accent: #0969da; }
    body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; max-width: 920px; margin: 48px auto; padding: 0 20px 40px; line-height: 1.5; color: var(--ink); }
    h1 { margin: 0 0 8px; font-size: 28px; }
    p { color: var(--muted); }
    .choices { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; margin-top: 24px; align-items: stretch; }
    .choice { border: 1px solid var(--border); border-radius: 8px; padding: 18px; background: #fff; text-decoration: none; color: inherit; }
    .choice:hover { border-color: var(--accent); box-shadow: 0 6px 20px rgba(9, 105, 218, .08); }
    .choice strong { display: block; margin-bottom: 8px; font-size: 18px; }
    .choice span { display: block; color: var(--muted); }
    .oauth-form { margin: 0; }
    .field { display: block; margin-top: 14px; font-size: 13px; font-weight: 600; color: var(--ink); }
    input { width: 100%; box-sizing: border-box; margin-top: 6px; border: 1px solid var(--border); border-radius: 6px; padding: 9px 10px; font: 14px ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
    small { display: block; margin-top: 6px; color: var(--muted); }
    button { margin-top: 14px; border: 1px solid var(--accent); border-radius: 6px; padding: 9px 12px; color: #fff; background: var(--accent); font: inherit; font-weight: 600; cursor: pointer; }
    button:hover { background: #0757b6; }
    code { background: #eff2f5; padding: 2px 5px; border-radius: 4px; }
    @media (max-width: 760px) { .choices { grid-template-columns: 1fr; } }
  </style>
</head>
<body>
  <h1>gpt2api Credential Helper / 凭证助手</h1>
  <p>请选择要使用的本地凭证获取流程。除 OAuth 流程会明确保存 token JSON 文件外，敏感内容只在这个本地浏览器页面中展示。</p>
  <div class="choices">
    <form class="choice oauth-form" method="post" action="/auth/start" autocomplete="off">
      <strong>ChatGPT / Codex OAuth</strong>
      <span>启动 OpenAI Codex OAuth 授权流程，并把回调 code 兑换成 <code>access_token</code> 和 <code>refresh_token</code>。</span>
      <label class="field" for="oauth-proxy-url">Proxy URL (optional)</label>
      <input id="oauth-proxy-url" name="proxy_url" type="text" inputmode="url" spellcheck="false" autocapitalize="none" placeholder="http://user:pass@host:port">
      <small>只用于本地 helper 服务端 token exchange 和出口探测；浏览器登录页仍走浏览器自身网络。</small>
      <button type="submit">Start OAuth Authorization</button>
    </form>
    <a class="choice" href="/grok">
      <strong>Grok Token / Grok 令牌</strong>
      <span>从已登录 Grok 的浏览器 Profile 读取或解析 <code>sso</code> / <code>sso-rw</code> Cookie，用于填写后台账号表单。</span>
    </a>
  </div>
</body>
</html>`)
}

func (s *oauthServer) grokTokenPage(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != grokPath {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <title>Grok Token Helper / Grok 令牌助手</title>
  <style>
    :root { color-scheme: light; --border: #d0d7de; --muted: #57606a; --bg: #f6f8fa; --ink: #24292f; --ok: #1a7f37; --fail: #cf222e; --warn: #9a6700; --accent: #0969da; }
    body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; max-width: 1120px; margin: 40px auto; padding: 0 20px 40px; line-height: 1.5; color: var(--ink); background: #fff; }
    h1 { margin: 0 0 6px; font-size: 28px; }
    h2 { margin: 0 0 12px; font-size: 20px; }
    h3 { margin: 18px 0 8px; font-size: 15px; }
    p { margin: 8px 0; color: var(--muted); }
    code { background: #eff2f5; padding: 2px 5px; border-radius: 4px; }
    a.button, button { display: inline-block; border: 1px solid var(--border); border-radius: 6px; padding: 8px 12px; color: var(--accent); background: #fff; text-decoration: none; font: inherit; cursor: pointer; }
    button.primary { background: var(--accent); color: #fff; border-color: var(--accent); }
    button:disabled { cursor: not-allowed; opacity: .55; }
    .top { display: flex; justify-content: space-between; gap: 20px; align-items: flex-start; margin-bottom: 20px; }
    .panel { border: 1px solid var(--border); border-radius: 8px; padding: 18px; margin: 16px 0; background: #fff; }
    .grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 14px; }
    .kv { border: 1px solid var(--border); border-radius: 6px; padding: 10px 12px; background: var(--bg); }
    .kv strong { display: block; margin-bottom: 3px; font-size: 12px; color: var(--muted); text-transform: uppercase; }
    .status { display: inline-flex; align-items: center; gap: 8px; border-radius: 999px; padding: 5px 10px; font-size: 13px; font-weight: 600; background: #fff8c5; color: var(--warn); }
    .status.ok { background: #dafbe1; color: var(--ok); }
    .status.fail { background: #ffebe9; color: var(--fail); }
    .actions { display: flex; flex-wrap: wrap; gap: 10px; margin-top: 12px; }
    .alert { padding: 12px 14px; border-radius: 6px; border: 1px solid #d4a72c; background: #fff8c5; color: var(--warn); margin: 12px 0; }
    textarea { width: 100%; min-height: 180px; box-sizing: border-box; border: 1px solid var(--border); border-radius: 6px; padding: 12px; font: 13px ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
    pre { white-space: pre-wrap; word-break: break-all; overflow: auto; padding: 14px; border-radius: 6px; border: 1px solid var(--border); background: var(--bg); color: var(--ink); max-height: 460px; }
    .muted { color: var(--muted); }
    @media (max-width: 760px) { .top, .grid { display: block; } .kv { margin: 10px 0; } }
  </style>
</head>
	<body>
  <div class="top">
    <div>
      <h1>Grok Token Helper / Grok 令牌助手</h1>
      <p>这个页面用于辅助填写 gpt2api 管理后台账号表单：<code>Provider=GROK</code>，认证类型为 <code>Grok Token</code>，令牌来自 Grok Web 的 <code>sso</code> Cookie。</p>
    </div>
    <a class="button" href="/">返回首页</a>
  </div>

  <section class="panel">
    <h2>1. 扩展桥接 / Extension Bridge</h2>
    <p>普通 localhost 页面不能直接读取 <code>grok.com</code> Cookie。安装一次本地 Chrome 扩展后，本页面就可以请求扩展读取当前已登录 Grok Profile 的 Cookie。</p>
    <p><span id="extension-status" class="status">尚未检测到扩展</span></p>
    <div class="actions">
      <a class="button" href="/grok/extension.zip">下载 Chrome 扩展 ZIP</a>
      <a class="button" href="https://grok.com/" target="_blank" rel="noreferrer">打开 Grok</a>
      <button type="button" id="fetch-grok-token" class="primary">获取 Grok Token</button>
    </div>
    <p class="muted">安装步骤：下载 ZIP 并解压，打开 <code>chrome://extensions</code>，启用开发者模式，然后点击“加载已解压的扩展程序”选择解压后的文件夹。</p>
  </section>

  <section class="panel">
    <h2>2. 手动粘贴备用 / Manual Fallback</h2>
    <p>如果暂时不安装扩展，也可以在这里粘贴纯 token、<code>sso=...</code>，或者完整 Cookie header。解析只在本页面内完成。</p>
    <textarea id="manual-grok-cookie" spellcheck="false" placeholder="粘贴 sso 值或 Cookie header，例如：sso=...; sso-rw=..."></textarea>
    <div class="actions">
      <button type="button" id="parse-manual-grok">解析粘贴的 Token</button>
      <button type="button" id="clear-grok-token">清空</button>
    </div>
  </section>

  <section class="panel">
    <h2>3. 后台填写建议 / Admin Fill Hints</h2>
    <div class="grid">
      <div class="kv"><strong>Provider</strong><span id="hint-provider">GROK</span></div>
      <div class="kv"><strong>Auth Type</strong><span id="hint-auth-type">Grok Token</span></div>
      <div class="kv"><strong>Name</strong><span id="hint-name">-</span></div>
      <div class="kv"><strong>Grok Token</strong><span id="hint-token">-</span></div>
      <div class="kv"><strong>sso-rw</strong><span id="hint-sso-rw">-</span></div>
      <div class="kv"><strong>cf_clearance</strong><span id="hint-cf">-</span></div>
    </div>
    <h3>可复制结果 / Copyable Result</h3>
    <pre id="grok-result">尚未解析 Grok token。</pre>
  </section>

  <script>
(function () {
  var bridgeSource = "gpt2api-grok-helper";
  var extensionSource = "gpt2api-grok-extension";
  var statusEl = document.getElementById("extension-status");
  var fetchButton = document.getElementById("fetch-grok-token");
  var manualInput = document.getElementById("manual-grok-cookie");
  var parseManualButton = document.getElementById("parse-manual-grok");
  var clearButton = document.getElementById("clear-grok-token");
  var resultEl = document.getElementById("grok-result");
  var hintName = document.getElementById("hint-name");
  var hintToken = document.getElementById("hint-token");
  var hintSSORW = document.getElementById("hint-sso-rw");
  var hintCF = document.getElementById("hint-cf");
  var fetchTimer = null;

  function setStatus(kind, text) {
    statusEl.className = "status" + (kind ? " " + kind : "");
    statusEl.textContent = text;
  }

  function normalizeToken(value) {
    value = String(value || "").trim();
    value = value.replace(/^Bearer\s+/i, "");
    value = value.replace(/^[\u200b\ufeff]+|[\u200b\ufeff]+$/g, "");
    value = value.replace(/\s+/g, "");
    return value;
  }

  function extractCookieHeader(raw) {
    raw = String(raw || "").trim();
    var lines = raw.split(/\r?\n/);
    for (var i = 0; i < lines.length; i++) {
      var line = lines[i].trim();
      var idx = line.toLowerCase().indexOf("cookie:");
      if (idx >= 0) {
        line = line.slice(idx + "cookie:".length).trim();
        line = line.replace(/^['"]+|['"]+$/g, "");
        return line;
      }
    }
    return raw.replace(/^Cookie:\s*/i, "");
  }

	  function parseCookieText(raw) {
	    raw = extractCookieHeader(raw);
	    var cookies = {};
	    var names = [];
	    if (!raw) {
	      return { ok: false, provider: "GROK", auth_type: "Grok Token", error: "输入为空 / empty input" };
	    }
    if (raw.indexOf("=") < 0) {
      cookies.sso = normalizeToken(raw);
      names.push("sso");
    } else {
      raw.split(";").forEach(function (part) {
        part = part.trim();
        if (!part) return;
        var idx = part.indexOf("=");
        if (idx <= 0) return;
        var name = part.slice(0, idx).trim();
        var value = part.slice(idx + 1).trim();
        if (!name) return;
        cookies[name] = value;
        names.push(name);
      });
    }
    return summarizeCookies(cookies, names);
  }

  function parseCookieObjects(cookieObjects) {
    var cookies = {};
    var names = [];
    (cookieObjects || []).forEach(function (cookie) {
      if (!cookie || !cookie.name) return;
      cookies[cookie.name] = cookie.value || "";
      names.push(cookie.name);
    });
    return summarizeCookies(cookies, names);
  }

  function summarizeCookies(cookies, names) {
    var sso = normalizeToken(cookies.sso || "");
    var ssoRW = normalizeToken(cookies["sso-rw"] || "");
    var cf = normalizeToken(cookies.cf_clearance || "");
    var out = {
      ok: Boolean(sso),
      provider: "GROK",
      auth_type: "Grok Token",
      sso: sso,
      sso_rw: ssoRW,
      cf_clearance: cf,
      recommended_grok_token: sso,
      recommended_name: sso ? "grok-" + sso.slice(0, 10) : "",
      has_sso_rw: Boolean(ssoRW),
      has_cf_clearance: Boolean(cf),
      cookie_names: names
	    };
	    if (!sso) out.error = "没有找到 sso Cookie。请先登录 https://grok.com，然后重试。";
	    return out;
	  }

  function renderSummary(summary) {
    hintName.textContent = summary.recommended_name || "-";
    hintToken.textContent = summary.recommended_grok_token || "-";
	    hintSSORW.textContent = summary.has_sso_rw ? "已找到" : "未找到";
	    hintCF.textContent = summary.has_cf_clearance ? "已找到" : "未找到";
	    resultEl.textContent = JSON.stringify(summary, null, 2);
	  }

  window.addEventListener("message", function (event) {
    if (event.source !== window || !event.data || event.data.source !== extensionSource) return;
	    if (event.data.type === "GROK_EXTENSION_READY") {
	      setStatus("ok", "扩展已就绪");
	      return;
	    }
    if (event.data.type !== "GROK_COOKIES_RESULT") return;
    if (fetchTimer) {
      window.clearTimeout(fetchTimer);
      fetchTimer = null;
    }
	    if (!event.data.ok) {
	      setStatus("fail", event.data.error || "扩展读取 Grok Cookie 失败");
	      renderSummary({ ok: false, provider: "GROK", auth_type: "Grok Token", error: event.data.error || "扩展失败" });
	      return;
	    }
	    setStatus("ok", "扩展已就绪");
	    renderSummary(parseCookieObjects(event.data.cookies || []));
	  });

	  fetchButton.addEventListener("click", function () {
	    setStatus("", "等待扩展响应...");
	    window.postMessage({ source: bridgeSource, type: "GET_GROK_COOKIES" }, "*");
	    if (fetchTimer) window.clearTimeout(fetchTimer);
	    fetchTimer = window.setTimeout(function () {
	      setStatus("fail", "未检测到扩展。请安装或重新加载扩展，然后刷新本页面。");
	    }, 1600);
	  });

  parseManualButton.addEventListener("click", function () {
    renderSummary(parseCookieText(manualInput.value));
  });
  manualInput.addEventListener("input", function () {
    if (manualInput.value.trim()) renderSummary(parseCookieText(manualInput.value));
  });
  clearButton.addEventListener("click", function () {
    manualInput.value = "";
    hintName.textContent = "-";
	    hintToken.textContent = "-";
	    hintSSORW.textContent = "-";
	    hintCF.textContent = "-";
	    resultEl.textContent = "尚未解析 Grok token。";
	    manualInput.focus();
	  });

	  if (document.documentElement.getAttribute("data-gpt2api-grok-extension") === "ready") {
	    setStatus("ok", "扩展已就绪");
	  }
})();
  </script>
</body>
</html>`)
}

func (s *oauthServer) grokExtensionZip(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != grokExtensionPath {
		http.NotFound(w, r)
		return
	}
	body, err := buildGrokExtensionZip()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", `attachment; filename="gpt2api-grok-token-helper-extension.zip"`)
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	_, _ = w.Write(body)
}

func buildGrokExtensionZip() ([]byte, error) {
	files := []struct {
		name string
		body string
	}{
		{name: "manifest.json", body: grokExtensionManifest()},
		{name: "background.js", body: grokExtensionBackgroundJS()},
		{name: "content.js", body: grokExtensionContentJS()},
		{name: "README.txt", body: grokExtensionReadme()},
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, file := range files {
		w, err := zw.Create(file.name)
		if err != nil {
			_ = zw.Close()
			return nil, err
		}
		if _, err := io.WriteString(w, file.body); err != nil {
			_ = zw.Close()
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func grokExtensionManifest() string {
	return `{
  "manifest_version": 3,
  "name": "gpt2api Grok Token Helper",
  "version": "1.0.1",
  "description": "Reads Grok Web sso cookies for the local gpt2api helper page.",
  "permissions": ["cookies", "scripting", "tabs"],
  "host_permissions": [
    "https://grok.com/*",
    "http://127.0.0.1/*",
    "http://localhost/*"
  ],
  "background": {
    "service_worker": "background.js"
  },
  "content_scripts": [
    {
      "matches": [
        "http://127.0.0.1/*",
        "http://localhost/*"
      ],
      "js": ["content.js"],
      "run_at": "document_idle"
    }
  ]
}
`
}

func grokExtensionBackgroundJS() string {
	return `const ALLOWED_COOKIE_NAMES = new Set(["sso", "sso-rw", "cf_clearance"]);
const HELPER_URL_PATTERNS = ["http://127.0.0.1/*", "http://localhost/*"];

function isHelperURL(rawURL) {
  try {
    const url = new URL(rawURL || "");
    return (url.hostname === "127.0.0.1" || url.hostname === "localhost") && url.port === "1455";
  } catch (_) {
    return false;
  }
}

async function injectIntoOpenHelperTabs() {
  try {
    const tabs = await chrome.tabs.query({ url: HELPER_URL_PATTERNS });
    await Promise.all((tabs || []).filter((tab) => isHelperURL(tab.url)).map((tab) =>
      chrome.scripting.executeScript({ target: { tabId: tab.id }, files: ["content.js"] }).catch(() => {})
    ));
  } catch (_) {
    // Best effort only. Normal page reload still injects the content script.
  }
}

chrome.runtime.onInstalled.addListener(() => {
  injectIntoOpenHelperTabs();
});

chrome.runtime.onStartup.addListener(() => {
  injectIntoOpenHelperTabs();
});

chrome.runtime.onMessage.addListener((message, sender, sendResponse) => {
  if (!message || message.type !== "GET_GROK_COOKIES") {
    return false;
  }
  if (!sender || !sender.url || !isHelperURL(sender.url)) {
    sendResponse({ ok: false, error: "request is not from http://127.0.0.1:1455 or http://localhost:1455" });
    return false;
  }

  chrome.cookies.getAll({ url: "https://grok.com/" }, (cookies) => {
    const err = chrome.runtime.lastError;
    if (err) {
      sendResponse({ ok: false, error: err.message || String(err) });
      return;
    }

    const filtered = (cookies || [])
      .filter((cookie) => ALLOWED_COOKIE_NAMES.has(cookie.name))
      .map((cookie) => ({
        name: cookie.name,
        value: cookie.value,
        domain: cookie.domain,
        path: cookie.path,
        expirationDate: cookie.expirationDate || null,
        httpOnly: Boolean(cookie.httpOnly),
        secure: Boolean(cookie.secure),
        sameSite: cookie.sameSite || ""
      }));

    sendResponse({ ok: true, cookies: filtered });
  });

  return true;
});
`
}

func grokExtensionContentJS() string {
	return `(() => {
const PAGE_SOURCE = "gpt2api-grok-helper";
const EXTENSION_SOURCE = "gpt2api-grok-extension";

function isAllowedHelperPage() {
  return (location.hostname === "127.0.0.1" || location.hostname === "localhost") && location.port === "1455";
}

if (!isAllowedHelperPage()) {
  return;
}

if (window.__gpt2apiGrokTokenHelperInjected) {
  window.postMessage({ source: EXTENSION_SOURCE, type: "GROK_EXTENSION_READY" }, "*");
  return;
}
window.__gpt2apiGrokTokenHelperInjected = true;

document.documentElement.setAttribute("data-gpt2api-grok-extension", "ready");
window.postMessage({ source: EXTENSION_SOURCE, type: "GROK_EXTENSION_READY" }, "*");

window.addEventListener("message", (event) => {
  if (event.source !== window || !event.data || event.data.source !== PAGE_SOURCE) {
    return;
  }
  if (event.data.type !== "GET_GROK_COOKIES") {
    return;
  }

  chrome.runtime.sendMessage({ type: "GET_GROK_COOKIES" }, (response) => {
    const err = chrome.runtime.lastError;
    if (err) {
      window.postMessage({
        source: EXTENSION_SOURCE,
        type: "GROK_COOKIES_RESULT",
        ok: false,
        error: err.message || String(err)
      }, "*");
      return;
    }

    window.postMessage({
      source: EXTENSION_SOURCE,
      type: "GROK_COOKIES_RESULT",
      ok: Boolean(response && response.ok),
      cookies: response && response.cookies ? response.cookies : [],
      error: response && response.error ? response.error : ""
    }, "*");
  });
});
})();
`
}

func grokExtensionReadme() string {
	return `gpt2api Grok Token Helper Extension / Grok 令牌助手扩展

安装步骤：
1. 打开 chrome://extensions
2. 启用“开发者模式”
3. 点击“加载已解压的扩展程序”
4. 选择这个解压后的文件夹
5. 在同一个 Chrome Profile 登录 https://grok.com
6. 回到 http://127.0.0.1:1455/grok，点击“获取 Grok Token”

这个扩展只读取 grok.com 的 sso、sso-rw 和 cf_clearance Cookie，并把结果返回给本地 helper 页面。
如果安装扩展前 helper 页面已经打开，请刷新一次 http://127.0.0.1:1455/grok。
`
}

func parseGrokTokenInput(raw string) grokTokenParseResult {
	result := grokTokenParseResult{
		Provider: "GROK",
		AuthType: "Grok Token",
	}
	raw = extractCookieHeader(raw)
	if raw == "" {
		result.Error = "empty input"
		return result
	}

	cookies := map[string]string{}
	names := []string{}
	if !strings.Contains(raw, "=") {
		cookies["sso"] = normalizeGrokTokenValue(raw)
		names = append(names, "sso")
	} else {
		for _, part := range strings.Split(raw, ";") {
			part = strings.TrimSpace(part)
			if part == "" {
				continue
			}
			idx := strings.Index(part, "=")
			if idx <= 0 {
				continue
			}
			name := strings.TrimSpace(part[:idx])
			value := strings.TrimSpace(part[idx+1:])
			if name == "" {
				continue
			}
			cookies[name] = value
			names = append(names, name)
		}
	}

	result.SSO = normalizeGrokTokenValue(cookies["sso"])
	result.SSORW = normalizeGrokTokenValue(cookies["sso-rw"])
	result.CFClearance = normalizeGrokTokenValue(cookies["cf_clearance"])
	result.Recommended = result.SSO
	result.HasSSORW = result.SSORW != ""
	result.HasCFClearance = result.CFClearance != ""
	result.CookieNames = names
	if result.SSO != "" {
		result.OK = true
		result.RecommendedName = "grok-" + shortGrokTokenName(result.SSO)
		return result
	}
	result.Error = "missing sso cookie"
	return result
}

func extractCookieHeader(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		idx := strings.Index(strings.ToLower(line), "cookie:")
		if idx < 0 {
			continue
		}
		value := strings.TrimSpace(line[idx+len("cookie:"):])
		value = strings.Trim(value, `'"`)
		return strings.TrimSpace(value)
	}
	return strings.TrimSpace(strings.TrimPrefix(raw, "Cookie:"))
}

func normalizeGrokTokenValue(token string) string {
	token = strings.TrimSpace(token)
	token = strings.TrimPrefix(token, "Bearer ")
	token = strings.TrimPrefix(token, "bearer ")
	token = strings.TrimPrefix(token, "sso=")
	token = strings.ReplaceAll(token, "\u200b", "")
	token = strings.ReplaceAll(token, "\ufeff", "")
	return strings.Join(strings.Fields(token), "")
}

func shortGrokTokenName(token string) string {
	token = normalizeGrokTokenValue(token)
	if len(token) <= 10 {
		return token
	}
	return token[:10]
}

func (s *oauthServer) start(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodGet+", "+http.MethodPost)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	proxyURL := ""
	if r.Method == http.MethodPost {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "parse form failed", http.StatusBadRequest)
			return
		}
		proxyURL = strings.TrimSpace(r.Form.Get("proxy_url"))
		if err := validateOAuthProxyURL(proxyURL); err != nil {
			renderProxyConfigError(w, proxyURL)
			return
		}
	}

	state, err := randomHex(16)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	verifier, challenge, err := generatePKCEPair()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	s.mu.Lock()
	s.dropExpiredFlowsLocked(time.Now())
	s.flows[state] = oauthFlow{Verifier: verifier, CreatedAt: time.Now(), ProxyURL: proxyURL}
	s.mu.Unlock()

	authorizeURL, err := buildAuthorizeURL(state, challenge, s.redirectURI)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	http.Redirect(w, r, authorizeURL, http.StatusFound)
}

func (s *oauthServer) callback(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if errText := strings.TrimSpace(q.Get("error")); errText != "" {
		http.Error(w, "authorization failed: "+errText+" "+q.Get("error_description"), http.StatusBadRequest)
		return
	}

	state := strings.TrimSpace(q.Get("state"))
	code := strings.TrimSpace(q.Get("code"))
	if state == "" || code == "" {
		http.Error(w, "missing code or state", http.StatusBadRequest)
		return
	}

	s.mu.Lock()
	flow, ok := s.flows[state]
	delete(s.flows, state)
	s.mu.Unlock()
	if !ok {
		http.Error(w, "state expired or not found; start authorization again", http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()

	client := s.client
	if strings.TrimSpace(flow.ProxyURL) != "" {
		var err error
		client, err = newOAuthHTTPClient(flow.ProxyURL, 20*time.Second)
		if err != nil {
			renderProxyConfigError(w, flow.ProxyURL)
			return
		}
	}
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}

	token, err := exchangeCodeFunc(ctx, code, flow.Verifier, s.redirectURI, client)
	if err != nil {
		renderTokenExchangeError(w, r.Context(), client, err)
		return
	}
	if strings.TrimSpace(token.RefreshToken) == "" {
		renderOAuthDebugPage(w, r.Context(), client, http.StatusBadGateway, "Token response missing refresh_token / 响应缺少 refresh_token", "Token endpoint 返回了 access_token，但没有授予 offline access，因此没有 refresh_token。", "", token, map[string]any{
			"ok":      false,
			"message": "token endpoint did not return refresh_token; offline access was not granted",
		})
		return
	}
	token.ExpiresAt = time.Now().Add(time.Duration(token.ExpiresIn) * time.Second).Format(time.RFC3339)

	savePath, err := writeTokenFile(s.outputDir, token)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	visiblePath := visibleOutputPath(s.outputDir, s.displayOutputDir, savePath)

	renderTokenSaved(w, r.Context(), client, visiblePath, token)
}

func renderTokenSaved(w http.ResponseWriter, ctx context.Context, client *http.Client, visiblePath string, token *tokenResponse) {
	renderOAuthDebugPage(w, ctx, client, http.StatusOK, "Token saved / Token 已保存", "Token JSON 已保存到本地。请妥善保管这个文件，因为 refresh_token 可以继续换取新的 access token。", visiblePath, token, nil)
}

func renderOAuthDebugPage(w http.ResponseWriter, ctx context.Context, client *http.Client, status int, title string, summary string, visiblePath string, token *tokenResponse, exchangeInfo map[string]any) {
	env := detectEgress(ctx, client)
	oauthInfo := map[string]any{
		"ok": false,
	}
	fillHints := map[string]string{}
	compareSummary := map[string]any{}
	tokenJSON := "null"
	if token != nil {
		oauthInfo = accessTokenDebugInfo(token.AccessToken)
		fillHints = adminFillHints(token, oauthInfo)
		compareSummary = oauthComparisonSummary(oauthInfo)
		tokenJSON = prettyJSON(token)
	}
	exchangeJSON := "null"
	unsupportedRegion := false
	if exchangeInfo != nil {
		exchangeJSON = prettyJSON(exchangeInfo)
		if v, ok := exchangeInfo["unsupported_country_region_territory"].(bool); ok {
			unsupportedRegion = v
		}
	}
	statusClass := "ok"
	if status >= 400 {
		statusClass = "fail"
	}
	envJSON := prettyJSON(env)
	oauthJSON := prettyJSON(oauthInfo)
	hintsJSON := prettyJSON(fillHints)

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <title>%s</title>
  <style>
    :root { color-scheme: light; --border: #d0d7de; --muted: #57606a; --bg: #f6f8fa; --ink: #24292f; --ok: #1a7f37; --fail: #cf222e; --warn: #9a6700; }
    body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; max-width: 1180px; margin: 40px auto; padding: 0 20px 40px; line-height: 1.5; color: var(--ink); background: #ffffff; }
    h1 { margin: 0 0 6px; font-size: 28px; }
    h2 { margin: 0 0 12px; font-size: 20px; }
    h3 { margin: 22px 0 8px; font-size: 15px; }
    p { margin: 8px 0; color: var(--muted); }
    code { background: #eff2f5; padding: 2px 5px; border-radius: 4px; }
    a.button, button { display: inline-block; border: 1px solid var(--border); border-radius: 6px; padding: 8px 12px; color: #0969da; background: #fff; text-decoration: none; font: inherit; cursor: pointer; }
    .top { display: flex; justify-content: space-between; gap: 20px; align-items: flex-start; margin-bottom: 20px; }
    .badge { border-radius: 999px; padding: 4px 10px; font-size: 13px; font-weight: 600; background: #dafbe1; color: var(--ok); }
    .badge.fail { background: #ffebe9; color: var(--fail); }
    .panel { border: 1px solid var(--border); border-radius: 8px; padding: 18px; margin: 16px 0; background: #fff; }
    .panel.warning { border-color: #d4a72c; background: #fff8c5; }
    .grid { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 14px; }
    .kv { border: 1px solid var(--border); border-radius: 6px; padding: 10px 12px; background: var(--bg); }
    .kv strong { display: block; margin-bottom: 3px; font-size: 12px; color: var(--muted); text-transform: uppercase; }
    pre { white-space: pre-wrap; word-break: break-all; overflow: auto; padding: 14px; border-radius: 6px; border: 1px solid var(--border); background: var(--bg); color: var(--ink); max-height: 520px; }
    pre.dark { background: #0d1117; color: #e6edf3; border-color: #30363d; }
    textarea { width: 100%%; min-height: 220px; box-sizing: border-box; border: 1px solid var(--border); border-radius: 6px; padding: 12px; font: 13px ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; }
    .alert { padding: 12px 14px; border-radius: 6px; border: 1px solid #d4a72c; background: #fff8c5; color: var(--warn); margin: 12px 0; }
    .muted { color: var(--muted); }
    @media (max-width: 760px) { .top, .grid { display: block; } .kv { margin: 10px 0; } }
  </style>
</head>
<body>
  <div class="top">
    <div>
      <h1>%s</h1>
      <p>%s</p>
    </div>
    <span class="badge %s">HTTP %d</span>
  </div>

	  <section class="panel%s">
	    <h2>1. 本地兑换环境 / Local Exchange Environment</h2>
	    <p>这里显示本地 helper/backend 访问 <code>auth.openai.com</code> 时使用的网络出口。它可能和 LovBrowser 或 Chrome 浏览器代理不一致。</p>
	    %s
	    <div class="grid">
	      <div class="kv"><strong>IP</strong>%s</div>
	      <div class="kv"><strong>国家 / 地区 / 城市</strong>%s</div>
	      <div class="kv"><strong>ASN / Org</strong>%s</div>
	      <div class="kv"><strong>时区 / Timezone</strong>%s</div>
	    </div>
	    <h3>环境 JSON / Environment JSON</h3>
	    <pre>%s</pre>
	  </section>

	  <section class="panel">
	    <h2>2. 当前 Auth / OAuth 结果 / Current Auth / OAuth Result</h2>
	    <p>在管理后台保存这个账号时，请使用解析出的 <code>client_id</code>，并与同一响应里的 <code>refresh_token</code> 配套填写。</p>
	    <div class="grid">
	      <div class="kv"><strong>保存文件 / Saved File</strong>%s</div>
	      <div class="kv"><strong>建议 Client ID</strong>%s</div>
	      <div class="kv"><strong>Session ID</strong>%s</div>
	      <div class="kv"><strong>过期时间 / Expires At</strong>%s</div>
	    </div>
	    %s
	    <h3>后台填写建议 / Admin Fill Hints</h3>
	    <pre>%s</pre>
	    <h3>解析后的 OAuth Access Token</h3>
	    <pre>%s</pre>
	    <h3>OAuth Token JSON 原文</h3>
	    <pre class="dark">%s</pre>
	  </section>

	  <section class="panel">
	    <h2>3. ChatGPT Web Session / 网页会话</h2>
	    <p>请在已经登录 ChatGPT 的浏览器里打开 session 接口，复制完整 JSON 后粘贴到下面。解析只在这个本地页面里完成，不会提交到后端。</p>
	    <p>
	      <a class="button" href="%s" target="_blank" rel="noreferrer">打开 ChatGPT Web Session JSON</a>
	      <button type="button" id="format-web-session">格式化 JSON / Format JSON</button>
	      <button type="button" id="clear-web-session">清空</button>
	    </p>
	    <textarea id="web-session-input" spellcheck="false" placeholder="在这里粘贴 https://chatgpt.com/api/auth/session 返回的完整 JSON"></textarea>
	    <h3>解析后的 ChatGPT Web Session</h3>
	    <pre id="web-session-output">尚未解析 Web session JSON。</pre>
	    <h3>OAuth 与 Web Token 对比</h3>
	    <pre id="token-compare-output">粘贴 Web session JSON 后，将对比 client_id、session_id、scope、account 和 user 字段。</pre>
	  </section>

  <script id="oauth-summary-json" type="application/json">%s</script>
  <script>
(function () {
  var oauthSummary = JSON.parse(document.getElementById("oauth-summary-json").textContent || "{}");
  var input = document.getElementById("web-session-input");
  var output = document.getElementById("web-session-output");
  var compareOutput = document.getElementById("token-compare-output");
  var formatButton = document.getElementById("format-web-session");
  var clearButton = document.getElementById("clear-web-session");
	  var emptyOutput = "尚未解析 Web session JSON。";
	  var emptyCompare = "粘贴 Web session JSON 后，将对比 client_id、session_id、scope、account 和 user 字段。";

  function decodeJWT(token) {
    if (!token || typeof token !== "string") return {};
    var parts = token.split(".");
    if (parts.length < 2) return { decode_error: "token is not a JWT" };
    try {
      var b64 = parts[1].replace(/-/g, "+").replace(/_/g, "/");
      while (b64.length %% 4) b64 += "=";
      var raw = atob(b64);
      var text = "";
      for (var i = 0; i < raw.length; i++) {
        text += "%%" + ("00" + raw.charCodeAt(i).toString(16)).slice(-2);
      }
      return JSON.parse(decodeURIComponent(text));
    } catch (err) {
      return { decode_error: String(err) };
    }
  }

  function epochToISO(value) {
    if (typeof value !== "number") return "";
    return new Date(value * 1000).toISOString();
  }

  function webSummary(session) {
    var claims = decodeJWT(session.accessToken || "");
    return {
      warning_banner_present: Boolean(session.WARNING_BANNER),
      user: session.user || null,
      account: session.account || null,
      auth_provider: session.authProvider || "",
      has_access_token: Boolean(session.accessToken),
      has_session_token: Boolean(session.sessionToken),
      session_token_length: session.sessionToken ? session.sessionToken.length : 0,
      access_token_client_id: claims.client_id || "",
      session_id: claims.session_id || "",
      scope: claims.scp || [],
      expires_at: epochToISO(claims.exp),
      access_token_claims: claims
    };
  }

  function compactOAuth(summary) {
    return {
      client_id: summary.client_id || "",
      session_id: summary.session_id || "",
      scope: summary.scope || [],
      account_id: summary.account_id || "",
      user_id: summary.user_id || "",
      expires_at: summary.expires_at || ""
    };
  }

  function compactWeb(summary) {
    return {
      client_id: summary.access_token_client_id || "",
      session_id: summary.session_id || "",
      scope: summary.scope || [],
      account_id: summary.account && summary.account.id ? summary.account.id : "",
      user_id: summary.user && summary.user.id ? summary.user.id : "",
      expires_at: summary.expires_at || "",
      has_session_token: summary.has_session_token
    };
  }

  function renderSession(raw) {
    if (!raw) {
      output.textContent = emptyOutput;
      compareOutput.textContent = emptyCompare;
      return null;
    }
    try {
      var session = JSON.parse(raw);
      var summary = webSummary(session);
      output.textContent = JSON.stringify(summary, null, 2);
      compareOutput.textContent = JSON.stringify({
        oauth_token: compactOAuth(oauthSummary),
        chatgpt_web_token: compactWeb(summary),
	        note: "当一个 token 来自 Codex OAuth，另一个来自 ChatGPT Web 时，client_id 不同是正常现象。"
	      }, null, 2);
      return session;
    } catch (err) {
	      output.textContent = "JSON 无效 / Invalid JSON: " + String(err);
	      compareOutput.textContent = "请先修复粘贴的 JSON，然后再进行对比。";
      return null;
    }
  }

  function formatInputIfValid() {
    var raw = input.value.trim();
    var session = renderSession(raw);
    if (!session) return;
    var formatted = JSON.stringify(session, null, 2);
    if (input.value !== formatted) {
      input.value = formatted;
    }
  }

  input.addEventListener("input", function () {
    renderSession(input.value.trim());
  });
  input.addEventListener("paste", function () {
    window.setTimeout(formatInputIfValid, 0);
  });
  input.addEventListener("change", formatInputIfValid);
  input.addEventListener("blur", formatInputIfValid);
  formatButton.addEventListener("click", formatInputIfValid);
  clearButton.addEventListener("click", function () {
    input.value = "";
    output.textContent = emptyOutput;
    compareOutput.textContent = emptyCompare;
    input.focus();
  });
})();
  </script>
</body>
</html>`,
		html.EscapeString(title),
		html.EscapeString(title),
		html.EscapeString(summary),
		statusClass,
		status,
		conditionalClass(unsupportedRegion, " warning"),
		unsupportedRegionAlert(unsupportedRegion),
		html.EscapeString(valueOrDash(env.IP)),
		html.EscapeString(joinNonEmpty(" / ", env.Country, env.Region, env.City)),
		html.EscapeString(valueOrDash(env.Org)),
		html.EscapeString(valueOrDash(env.Timezone)),
		html.EscapeString(envJSON),
		html.EscapeString(valueOrDash(visiblePath)),
		html.EscapeString(valueOrDash(fillHints["client_id"])),
		html.EscapeString(valueOrDash(fmt.Sprint(oauthInfo["session_id"]))),
		html.EscapeString(valueOrDash(fmt.Sprint(oauthInfo["expires_at"]))),
		exchangeSection(exchangeJSON),
		html.EscapeString(hintsJSON),
		html.EscapeString(oauthJSON),
		html.EscapeString(tokenJSON),
		webSessionURL,
		scriptJSON(compareSummary),
	)
}

func accessTokenDebugInfo(accessToken string) map[string]any {
	debug := map[string]any{
		"ok":                        false,
		"oauth_authorize_client_id": codexOAuthClientID,
	}
	claims, err := decodeJWTClaims(accessToken)
	if err != nil {
		debug["decode_error"] = err.Error()
		return debug
	}
	debug["ok"] = true
	debug["client_id"] = stringClaim(claims, "client_id")
	debug["session_id"] = stringClaim(claims, "session_id")
	debug["iss"] = claims["iss"]
	debug["aud"] = claims["aud"]
	debug["scope"] = claims["scp"]
	debug["sub"] = stringClaim(claims, "sub")
	if exp, ok := unixTimeClaim(claims, "exp"); ok {
		debug["expires_at"] = exp.Format(time.RFC3339)
	}
	if iat, ok := unixTimeClaim(claims, "iat"); ok {
		debug["issued_at"] = iat.Format(time.RFC3339)
	}
	if auth, ok := claims["https://api.openai.com/auth"].(map[string]any); ok {
		debug["account_id"] = stringClaim(auth, "chatgpt_account_id")
		debug["account_user_id"] = stringClaim(auth, "chatgpt_account_user_id")
		debug["user_id"] = stringClaim(auth, "chatgpt_user_id")
		debug["plan_type"] = stringClaim(auth, "chatgpt_plan_type")
		debug["auth"] = auth
	}
	if profile, ok := claims["https://api.openai.com/profile"].(map[string]any); ok {
		debug["profile"] = profile
	}
	debug["claims"] = claims
	return debug
}

func adminFillHints(token *tokenResponse, oauthInfo map[string]any) map[string]string {
	if token == nil {
		return map[string]string{}
	}
	clientID := strings.TrimSpace(fmt.Sprint(oauthInfo["client_id"]))
	if clientID == "" {
		clientID = codexOAuthClientID
	}
	return map[string]string{
		"access_token":  token.AccessToken,
		"refresh_token": token.RefreshToken,
		"client_id":     clientID,
		"session_id":    strings.TrimSpace(fmt.Sprint(oauthInfo["session_id"])),
	}
}

func oauthComparisonSummary(oauthInfo map[string]any) map[string]any {
	return map[string]any{
		"client_id":  oauthInfo["client_id"],
		"session_id": oauthInfo["session_id"],
		"scope":      oauthInfo["scope"],
		"account_id": oauthInfo["account_id"],
		"user_id":    oauthInfo["user_id"],
		"expires_at": oauthInfo["expires_at"],
	}
}

func detectEgressInfo(ctx context.Context, client *http.Client) localEnvironmentInfo {
	return detectEgressInfoAt(ctx, client, egressProbeURL)
}

func detectEgressInfoAt(ctx context.Context, client *http.Client, endpoint string) localEnvironmentInfo {
	info := localEnvironmentInfo{
		ProbeURL:   endpoint,
		DetectedAt: time.Now().UTC().Format(time.RFC3339),
	}
	if strings.TrimSpace(endpoint) == "" {
		info.Error = "empty probe URL"
		return info
	}
	if client == nil {
		client = http.DefaultClient
	}
	probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "chatgpt-refresh-token-helper/1.0")

	resp, err := client.Do(req)
	if err != nil {
		info.Error = err.Error()
		return info
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		info.Error = err.Error()
		return info
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		info.Error = fmt.Sprintf("probe returned HTTP %d: %s", resp.StatusCode, truncateTokenErrorMessage(string(body)))
		return info
	}

	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		info.Error = "parse probe response failed: " + err.Error()
		return info
	}
	info.OK = true
	info.IP = mapString(payload, "ip")
	info.City = mapString(payload, "city")
	info.Region = mapString(payload, "region")
	info.Country = mapString(payload, "country")
	info.Org = mapString(payload, "org")
	info.Timezone = mapString(payload, "timezone")
	return info
}

func mapString(values map[string]any, key string) string {
	value, ok := values[key]
	if !ok || value == nil {
		return ""
	}
	if text, ok := value.(string); ok {
		return strings.TrimSpace(text)
	}
	return strings.TrimSpace(fmt.Sprint(value))
}

func prettyJSON(value any) string {
	out, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Sprintf(`{"error":%q}`, err.Error())
	}
	return string(out)
}

func scriptJSON(value any) string {
	out, err := json.Marshal(value)
	if err != nil {
		return "{}"
	}
	text := string(out)
	text = strings.ReplaceAll(text, "<", "\\u003c")
	text = strings.ReplaceAll(text, ">", "\\u003e")
	text = strings.ReplaceAll(text, "&", "\\u0026")
	text = strings.ReplaceAll(text, "\u2028", "\\u2028")
	text = strings.ReplaceAll(text, "\u2029", "\\u2029")
	return text
}

func conditionalClass(ok bool, className string) string {
	if ok {
		return className
	}
	return ""
}

func unsupportedRegionAlert(show bool) string {
	if !show {
		return ""
	}
	return `<div class="alert">OpenAI token endpoint 返回 <code>unsupported_country_region_territory</code>。这表示 helper/backend 当前出口国家或地区不支持本次 OAuth token exchange。请给 helper 或 gpt2api 后端配置可用地区代理，然后重新发起 OAuth 流程。</div>`
}

func validateOAuthProxyURL(raw string) error {
	_, err := parseOAuthProxyURL(raw)
	return err
}

func buildOAuthHTTPClient(rawProxyURL string, timeout time.Duration) (*http.Client, error) {
	proxyURL, err := parseOAuthProxyURL(rawProxyURL)
	if err != nil {
		return nil, err
	}
	if proxyURL == nil {
		if timeout <= 0 {
			timeout = 20 * time.Second
		}
		return &http.Client{Timeout: timeout}, nil
	}
	return proxyx.BuildClient(proxyURL, timeout)
}

func parseOAuthProxyURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	proxyURL, err := proxyx.Parse(raw)
	if err != nil {
		return nil, err
	}
	if proxyURL != nil && strings.TrimSpace(proxyURL.Port()) == "" {
		return nil, fmt.Errorf("%w: missing port", proxyx.ErrInvalidProxy)
	}
	return proxyURL, nil
}

func renderProxyConfigError(w http.ResponseWriter, rawProxyURL string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusBadRequest)
	_, _ = fmt.Fprintf(w, `<!doctype html>
<html lang="zh-CN">
<head>
  <meta charset="utf-8">
  <title>Proxy URL invalid / 代理配置无效</title>
  <style>
    body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; max-width: 760px; margin: 48px auto; padding: 0 20px; line-height: 1.5; color: #24292f; }
    p { color: #57606a; }
    code { background: #eff2f5; padding: 2px 5px; border-radius: 4px; }
    a { color: #0969da; }
  </style>
</head>
<body>
  <h1>Proxy URL invalid / 代理配置无效</h1>
  <p>请填写完整的代理 URL，例如 <code>http://user:pass@host:port</code>、<code>https://user:pass@host:port</code>、<code>socks5://user:pass@host:port</code> 或 <code>socks5h://user:pass@host:port</code>。</p>
  <p>当前值：<code>%s</code></p>
  <p><a href="/">返回 1455 凭证助手首页</a></p>
</body>
</html>`, html.EscapeString(safeProxyURLSummary(rawProxyURL)))
}

func safeProxyURLSummary(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "-"
	}
	proxyURL, err := url.Parse(raw)
	if err != nil || strings.TrimSpace(proxyURL.Scheme) == "" || strings.TrimSpace(proxyURL.Host) == "" {
		return "proxy URL"
	}
	return strings.ToLower(proxyURL.Scheme) + "://" + proxyURL.Host
}

func exchangeSection(exchangeJSON string) string {
	if strings.TrimSpace(exchangeJSON) == "null" || strings.TrimSpace(exchangeJSON) == "" {
		return ""
	}
	return `<h3>Token Endpoint 错误</h3><pre>` + html.EscapeString(exchangeJSON) + `</pre>`
}

func valueOrDash(value string) string {
	value = strings.TrimSpace(value)
	if value == "" || value == "<nil>" {
		return "-"
	}
	return value
}

func joinNonEmpty(sep string, values ...string) string {
	parts := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value != "" {
			parts = append(parts, value)
		}
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, sep)
}

func decodeJWTClaims(token string) (map[string]any, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 {
		return nil, errors.New("access_token is not a JWT")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		payload, err = base64.URLEncoding.DecodeString(parts[1])
	}
	if err != nil {
		return nil, fmt.Errorf("decode access_token payload failed: %w", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(payload, &claims); err != nil {
		return nil, fmt.Errorf("parse access_token payload failed: %w", err)
	}
	return claims, nil
}

func stringClaim(claims map[string]any, key string) string {
	value, ok := claims[key]
	if !ok || value == nil {
		return ""
	}
	text, ok := value.(string)
	if ok {
		return text
	}
	return fmt.Sprint(value)
}

func unixTimeClaim(claims map[string]any, key string) (time.Time, bool) {
	value, ok := claims[key]
	if !ok {
		return time.Time{}, false
	}
	switch v := value.(type) {
	case float64:
		return time.Unix(int64(v), 0), true
	case int64:
		return time.Unix(v, 0), true
	case json.Number:
		n, err := v.Int64()
		if err != nil {
			return time.Time{}, false
		}
		return time.Unix(n, 0), true
	default:
		return time.Time{}, false
	}
}

func renderTokenExchangeError(w http.ResponseWriter, ctx context.Context, client *http.Client, err error) {
	renderOAuthDebugPage(w, ctx, client, http.StatusBadGateway, "Token exchange failed / Token 兑换失败", "授权回调已经到达本地 helper，但 token endpoint 返回了错误。", "", nil, tokenExchangeDebug(err))
}

func tokenExchangeDebug(err error) map[string]any {
	payload := map[string]any{
		"ok":    false,
		"error": err.Error(),
	}
	var httpErr *tokenExchangeHTTPError
	if errors.As(err, &httpErr) {
		payload["token_endpoint_status"] = httpErr.StatusCode
		payload["message"] = httpErr.Message
		payload["response"] = tokenEndpointResponseObject(httpErr.Body)
		payload["unsupported_country_region_territory"] = isUnsupportedRegionError(httpErr.Message, httpErr.Body)
	}
	return payload
}

func isUnsupportedRegionError(message string, body []byte) bool {
	text := strings.ToLower(message + " " + string(body))
	return strings.Contains(text, "unsupported_country_region_territory") ||
		strings.Contains(text, "country, region, or territory not supported")
}

func (s *oauthServer) dropExpiredFlowsLocked(now time.Time) {
	for state, flow := range s.flows {
		if now.Sub(flow.CreatedAt) > 10*time.Minute {
			delete(s.flows, state)
		}
	}
}

func oneShotCallbackHandler(expectedState string, resultCh chan<- callbackResult) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(callbackPath, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if errText := strings.TrimSpace(q.Get("error")); errText != "" {
			resultCh <- callbackResult{Err: fmt.Errorf("authorization failed: %s %s", errText, q.Get("error_description"))}
			http.Error(w, "Authorization failed. You can close this tab.", http.StatusBadRequest)
			return
		}

		state := strings.TrimSpace(q.Get("state"))
		if state == "" || state != expectedState {
			resultCh <- callbackResult{Err: errors.New("state mismatch")}
			http.Error(w, "State mismatch. You can close this tab.", http.StatusBadRequest)
			return
		}

		code := strings.TrimSpace(q.Get("code"))
		if code == "" {
			resultCh <- callbackResult{Err: errors.New("missing authorization code")}
			http.Error(w, "Missing authorization code. You can close this tab.", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, "<!doctype html><html><body><h3>Authorization received.</h3><p>You can close this tab and return to the terminal.</p></body></html>")
		resultCh <- callbackResult{Code: code}
	})
	return mux
}

func buildAuthorizeURL(state string, challenge string, redirectURI string) (string, error) {
	u, err := url.Parse(codexOAuthAuthorizeURL)
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", codexOAuthClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", codexOAuthScope)
	q.Set("code_challenge", challenge)
	q.Set("code_challenge_method", "S256")
	q.Set("state", state)
	q.Set("id_token_add_organizations", "true")
	q.Set("codex_cli_simplified_flow", "true")
	q.Set("originator", "codex_cli_rs")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func exchangeCode(ctx context.Context, code string, verifier string, redirectURI string, client *http.Client) (*tokenResponse, error) {
	return exchangeCodeAt(ctx, codexOAuthTokenURL, code, verifier, redirectURI, client)
}

func exchangeCodeAt(ctx context.Context, tokenURL string, code string, verifier string, redirectURI string, client *http.Client) (*tokenResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("client_id", codexOAuthClientID)
	form.Set("code", strings.TrimSpace(code))
	form.Set("code_verifier", strings.TrimSpace(verifier))
	form.Set("redirect_uri", redirectURI)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &tokenExchangeHTTPError{
			StatusCode: resp.StatusCode,
			Body:       body,
			Message:    tokenEndpointErrorMessage(body),
		}
	}

	var payload tokenResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, fmt.Errorf("parse token response failed: %w", err)
	}
	if strings.TrimSpace(payload.AccessToken) == "" {
		return nil, errors.New("token endpoint returned empty access_token")
	}
	return &payload, nil
}

func tokenEndpointErrorMessage(body []byte) string {
	raw := strings.TrimSpace(string(body))
	if raw == "" {
		return "empty response body"
	}

	var payload map[string]json.RawMessage
	if err := json.Unmarshal(body, &payload); err == nil {
		for _, key := range []string{"error_description", "error", "message"} {
			if msg := tokenErrorFieldSummary(payload[key]); msg != "" {
				return truncateTokenErrorMessage(msg)
			}
		}
	}

	return truncateTokenErrorMessage(raw)
}

func tokenEndpointResponseObject(body []byte) any {
	raw := strings.TrimSpace(string(body))
	if raw == "" {
		return "empty response body"
	}
	var value any
	if err := json.Unmarshal(body, &value); err == nil {
		return value
	}
	return raw
}

func tokenErrorFieldSummary(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}

	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return text
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err == nil {
		for _, key := range []string{"message", "description", "error_description", "error", "type"} {
			if msg := tokenErrorFieldSummary(obj[key]); msg != "" {
				return msg
			}
		}
		if compact, err := json.Marshal(obj); err == nil {
			return string(compact)
		}
	}

	var value any
	if err := json.Unmarshal(raw, &value); err == nil && value != nil {
		return fmt.Sprint(value)
	}
	return strings.TrimSpace(string(raw))
}

func truncateTokenErrorMessage(msg string) string {
	msg = strings.Join(strings.Fields(msg), " ")
	if msg == "" {
		return "empty response body"
	}
	if len(msg) > 500 {
		return msg[:500]
	}
	return msg
}

func generatePKCEPair() (verifier string, challenge string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(b)
	sum := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(sum[:])
	return verifier, challenge, nil
}

func randomHex(nBytes int) (string, error) {
	if nBytes <= 0 {
		return "", errors.New("invalid random length")
	}
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func writeTokenFile(outputDir string, token *tokenResponse) (string, error) {
	dir := strings.TrimSpace(outputDir)
	if dir == "" {
		dir = defaultDesktopDir()
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	out, err := json.MarshalIndent(token, "", "  ")
	if err != nil {
		return "", err
	}
	name := fmt.Sprintf("%s-%s.json", defaultOutputName, time.Now().Format("20060102-150405"))
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, append(out, '\n'), 0o600); err != nil {
		return "", err
	}
	return path, nil
}

func defaultDesktopDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "."
	}
	return filepath.Join(home, "Desktop")
}

func visibleOutputPath(outputDir string, displayOutputDir string, actualPath string) string {
	displayDir := strings.TrimSpace(displayOutputDir)
	if displayDir == "" {
		return actualPath
	}
	rel, err := filepath.Rel(outputDir, actualPath)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return filepath.Join(displayDir, filepath.Base(actualPath))
	}
	return filepath.Join(displayDir, rel)
}

func (s *oauthServer) userVisibleOutputDir() string {
	if strings.TrimSpace(s.displayOutputDir) != "" {
		return s.displayOutputDir
	}
	return s.outputDir
}

func openBrowser(target string) error {
	switch runtime.GOOS {
	case "darwin":
		return exec.Command("open", target).Start()
	case "windows":
		return exec.Command("rundll32", "url.dll,FileProtocolHandler", target).Start()
	default:
		return exec.Command("xdg-open", target).Start()
	}
}

func shutdownServer(server *http.Server) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = server.Shutdown(ctx)
}

func exitErr(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}
