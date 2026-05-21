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

type callbackResult struct {
	Code string
	Err  error
}

type oauthFlow struct {
	Verifier  string
	CreatedAt time.Time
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
<html>
<head>
  <meta charset="utf-8">
  <title>gpt2api Credential Helper</title>
  <style>
    :root { color-scheme: light; --border: #d0d7de; --muted: #57606a; --bg: #f6f8fa; --ink: #24292f; --accent: #0969da; }
    body { font-family: -apple-system, BlinkMacSystemFont, "Segoe UI", sans-serif; max-width: 920px; margin: 48px auto; padding: 0 20px 40px; line-height: 1.5; color: var(--ink); }
    h1 { margin: 0 0 8px; font-size: 28px; }
    p { color: var(--muted); }
    .choices { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); gap: 16px; margin-top: 24px; }
    .choice { border: 1px solid var(--border); border-radius: 8px; padding: 18px; background: #fff; text-decoration: none; color: inherit; }
    .choice:hover { border-color: var(--accent); box-shadow: 0 6px 20px rgba(9, 105, 218, .08); }
    .choice strong { display: block; margin-bottom: 8px; font-size: 18px; }
    .choice span { display: block; color: var(--muted); }
    code { background: #eff2f5; padding: 2px 5px; border-radius: 4px; }
    @media (max-width: 760px) { .choices { grid-template-columns: 1fr; } }
  </style>
</head>
<body>
  <h1>gpt2api Credential Helper</h1>
  <p>Choose which local credential flow you want to use. Sensitive values stay in this local browser page unless an OAuth flow explicitly saves a token JSON file.</p>
  <div class="choices">
    <a class="choice" href="/auth/start">
      <strong>ChatGPT / Codex OAuth</strong>
      <span>Start the OpenAI Codex OAuth flow and exchange the callback for <code>access_token</code> and <code>refresh_token</code>.</span>
    </a>
    <a class="choice" href="/grok">
      <strong>Grok Token</strong>
      <span>Read or parse the <code>sso</code> / <code>sso-rw</code> cookies from a logged-in Grok browser profile for the admin account form.</span>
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
<html>
<head>
  <meta charset="utf-8">
  <title>Grok Token Helper</title>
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
      <h1>Grok Token Helper</h1>
      <p>This page helps fill the gpt2api admin form: <code>Provider=GROK</code>, auth type <code>Grok Token</code>, token from the Grok Web <code>sso</code> cookie.</p>
    </div>
    <a class="button" href="/">Back</a>
  </div>

  <section class="panel">
    <h2>1. Extension Bridge</h2>
    <p>A normal localhost page cannot read <code>grok.com</code> cookies. Install the local Chrome extension once, then this page can ask it to read the logged-in Grok profile cookies.</p>
    <p><span id="extension-status" class="status">Extension not detected yet</span></p>
    <div class="actions">
      <a class="button" href="/grok/extension.zip">Download Chrome Extension ZIP</a>
      <a class="button" href="https://grok.com/" target="_blank" rel="noreferrer">Open Grok</a>
      <button type="button" id="fetch-grok-token" class="primary">Get Grok Token</button>
    </div>
    <p class="muted">Install steps: download the ZIP, unzip it, open <code>chrome://extensions</code>, enable Developer mode, then use Load unpacked to select the unzipped folder.</p>
  </section>

  <section class="panel">
    <h2>2. Manual Fallback</h2>
    <p>If the extension is not installed, paste a pure token, <code>sso=...</code>, or a full Cookie header here. Parsing happens only in this page.</p>
    <textarea id="manual-grok-cookie" spellcheck="false" placeholder="Paste sso value or Cookie header, for example: sso=...; sso-rw=..."></textarea>
    <div class="actions">
      <button type="button" id="parse-manual-grok">Parse Pasted Token</button>
      <button type="button" id="clear-grok-token">Clear</button>
    </div>
  </section>

  <section class="panel">
    <h2>3. Admin Fill Hints</h2>
    <div class="grid">
      <div class="kv"><strong>Provider</strong><span id="hint-provider">GROK</span></div>
      <div class="kv"><strong>Auth Type</strong><span id="hint-auth-type">Grok Token</span></div>
      <div class="kv"><strong>Name</strong><span id="hint-name">-</span></div>
      <div class="kv"><strong>Grok Token</strong><span id="hint-token">-</span></div>
      <div class="kv"><strong>sso-rw</strong><span id="hint-sso-rw">-</span></div>
      <div class="kv"><strong>cf_clearance</strong><span id="hint-cf">-</span></div>
    </div>
    <h3>Copyable Result</h3>
    <pre id="grok-result">No Grok token parsed yet.</pre>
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
      return { ok: false, provider: "GROK", auth_type: "Grok Token", error: "empty input" };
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
    if (!sso) out.error = "No sso cookie found. Log in to https://grok.com first, then try again.";
    return out;
  }

  function renderSummary(summary) {
    hintName.textContent = summary.recommended_name || "-";
    hintToken.textContent = summary.recommended_grok_token || "-";
    hintSSORW.textContent = summary.has_sso_rw ? "found" : "not found";
    hintCF.textContent = summary.has_cf_clearance ? "found" : "not found";
    resultEl.textContent = JSON.stringify(summary, null, 2);
  }

  window.addEventListener("message", function (event) {
    if (event.source !== window || !event.data || event.data.source !== extensionSource) return;
    if (event.data.type === "GROK_EXTENSION_READY") {
      setStatus("ok", "Extension ready");
      return;
    }
    if (event.data.type !== "GROK_COOKIES_RESULT") return;
    if (fetchTimer) {
      window.clearTimeout(fetchTimer);
      fetchTimer = null;
    }
    if (!event.data.ok) {
      setStatus("fail", event.data.error || "Extension failed to read Grok cookies");
      renderSummary({ ok: false, provider: "GROK", auth_type: "Grok Token", error: event.data.error || "Extension failed" });
      return;
    }
    setStatus("ok", "Extension ready");
    renderSummary(parseCookieObjects(event.data.cookies || []));
  });

  fetchButton.addEventListener("click", function () {
    setStatus("", "Waiting for extension response...");
    window.postMessage({ source: bridgeSource, type: "GET_GROK_COOKIES" }, "*");
    if (fetchTimer) window.clearTimeout(fetchTimer);
    fetchTimer = window.setTimeout(function () {
      setStatus("fail", "Extension not detected. Install or reload the extension, then refresh this page.");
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
    resultEl.textContent = "No Grok token parsed yet.";
    manualInput.focus();
  });

  if (document.documentElement.getAttribute("data-gpt2api-grok-extension") === "ready") {
    setStatus("ok", "Extension ready");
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
	return `gpt2api Grok Token Helper Extension

Install:
1. Open chrome://extensions
2. Enable Developer mode
3. Click "Load unpacked"
4. Select this unzipped folder
5. Log in to https://grok.com in the same Chrome profile
6. Return to http://127.0.0.1:1455/grok and click "Get Grok Token"

The extension only reads sso, sso-rw, and cf_clearance cookies from grok.com and returns them to the local helper page.
If the helper page was already open before installation, refresh http://127.0.0.1:1455/grok once.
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
	s.flows[state] = oauthFlow{Verifier: verifier, CreatedAt: time.Now()}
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

	token, err := exchangeCode(ctx, code, flow.Verifier, s.redirectURI, s.client)
	if err != nil {
		renderTokenExchangeError(w, r.Context(), s.client, err)
		return
	}
	if strings.TrimSpace(token.RefreshToken) == "" {
		renderOAuthDebugPage(w, r.Context(), s.client, http.StatusBadGateway, "Token response missing refresh_token", "The token endpoint returned an access token, but offline access was not granted.", "", token, map[string]any{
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

	renderTokenSaved(w, r.Context(), s.client, visiblePath, token)
}

func renderTokenSaved(w http.ResponseWriter, ctx context.Context, client *http.Client, visiblePath string, token *tokenResponse) {
	renderOAuthDebugPage(w, ctx, client, http.StatusOK, "Token saved", "The token JSON was saved locally. Keep that file private because the refresh_token can mint new access tokens.", visiblePath, token, nil)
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
<html>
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
    <h2>1. Local Exchange Environment</h2>
    <p>This is the network egress used by the local helper/backend when it talks to <code>auth.openai.com</code>. It can differ from the LovBrowser proxy.</p>
    %s
    <div class="grid">
      <div class="kv"><strong>IP</strong>%s</div>
      <div class="kv"><strong>Country / Region / City</strong>%s</div>
      <div class="kv"><strong>ASN / Org</strong>%s</div>
      <div class="kv"><strong>Timezone</strong>%s</div>
    </div>
    <h3>Environment JSON</h3>
    <pre>%s</pre>
  </section>

  <section class="panel">
    <h2>2. Current Auth / OAuth Result</h2>
    <p>Use the decoded <code>client_id</code> with the matching <code>refresh_token</code> when saving this account in the admin panel.</p>
    <div class="grid">
      <div class="kv"><strong>Saved File</strong>%s</div>
      <div class="kv"><strong>Recommended Client ID</strong>%s</div>
      <div class="kv"><strong>Session ID</strong>%s</div>
      <div class="kv"><strong>Expires At</strong>%s</div>
    </div>
    %s
    <h3>Admin Fill Hints</h3>
    <pre>%s</pre>
    <h3>Decoded OAuth Access Token</h3>
    <pre>%s</pre>
    <h3>OAuth Token JSON</h3>
    <pre class="dark">%s</pre>
  </section>

  <section class="panel">
    <h2>3. ChatGPT Web Session</h2>
    <p>Open the session endpoint in the browser that is already logged in to ChatGPT, copy the full JSON, then paste it below. Parsing happens only in this local page.</p>
    <p>
      <a class="button" href="%s" target="_blank" rel="noreferrer">Open ChatGPT Web Session JSON</a>
      <button type="button" id="format-web-session">Format JSON</button>
      <button type="button" id="clear-web-session">Clear</button>
    </p>
    <textarea id="web-session-input" spellcheck="false" placeholder="Paste the full JSON from https://chatgpt.com/api/auth/session here"></textarea>
    <h3>Parsed ChatGPT Web Session</h3>
    <pre id="web-session-output">No Web session JSON parsed yet.</pre>
    <h3>OAuth vs Web Token Comparison</h3>
    <pre id="token-compare-output">Paste Web session JSON to compare client_id, session_id, scope, account, and user fields.</pre>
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
  var emptyOutput = "No Web session JSON parsed yet.";
  var emptyCompare = "Paste Web session JSON to compare client_id, session_id, scope, account, and user fields.";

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
        note: "Different client_id values are normal when one token comes from Codex OAuth and the other comes from ChatGPT Web."
      }, null, 2);
      return session;
    } catch (err) {
      output.textContent = "Invalid JSON: " + String(err);
      compareOutput.textContent = "Fix the pasted JSON before comparing.";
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
	return `<div class="alert">OpenAI token endpoint reported <code>unsupported_country_region_territory</code>. The helper/backend egress country or region is not supported for this OAuth exchange. Configure the helper or gpt2api backend to use a supported-region proxy, then start a new OAuth flow.</div>`
}

func exchangeSection(exchangeJSON string) string {
	if strings.TrimSpace(exchangeJSON) == "null" || strings.TrimSpace(exchangeJSON) == "" {
		return ""
	}
	return `<h3>Token Endpoint Error</h3><pre>` + html.EscapeString(exchangeJSON) + `</pre>`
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
	renderOAuthDebugPage(w, ctx, client, http.StatusBadGateway, "Token exchange failed", "The authorization callback reached this local helper, but the token endpoint returned an error.", "", nil, tokenExchangeDebug(err))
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
