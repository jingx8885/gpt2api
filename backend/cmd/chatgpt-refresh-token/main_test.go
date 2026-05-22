package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestExchangeCodeAtObjectError(t *testing.T) {
	server := newTokenEndpointTestServer(t, http.StatusBadRequest, `{"error":{"message":"bad code","type":"invalid_request_error","code":"secret-auth-code"}}`)
	defer server.Close()

	_, err := exchangeCodeAt(context.Background(), server.URL, "secret-auth-code", "verifier", codexOAuthRedirectURI, server.Client())
	if err == nil {
		t.Fatal("expected error")
	}

	got := err.Error()
	if !strings.Contains(got, "bad code") {
		t.Fatalf("expected parsed error message, got %q", got)
	}
	if strings.Contains(got, "cannot unmarshal") {
		t.Fatalf("expected tolerant error parsing, got %q", got)
	}
}

func TestExchangeCodeAtStringErrorPrefersDescription(t *testing.T) {
	server := newTokenEndpointTestServer(t, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"authorization code expired"}`)
	defer server.Close()

	_, err := exchangeCodeAt(context.Background(), server.URL, "code", "verifier", codexOAuthRedirectURI, server.Client())
	if err == nil {
		t.Fatal("expected error")
	}

	got := err.Error()
	if !strings.Contains(got, "authorization code expired") {
		t.Fatalf("expected error_description, got %q", got)
	}
}

func TestExchangeCodeAtObjectErrorDescription(t *testing.T) {
	server := newTokenEndpointTestServer(t, http.StatusBadRequest, `{"error":"invalid_request","error_description":{"message":"verifier mismatch","type":"oauth_error"}}`)
	defer server.Close()

	_, err := exchangeCodeAt(context.Background(), server.URL, "code", "verifier", codexOAuthRedirectURI, server.Client())
	if err == nil {
		t.Fatal("expected error")
	}

	got := err.Error()
	if !strings.Contains(got, "verifier mismatch") {
		t.Fatalf("expected object error_description message, got %q", got)
	}
}

func TestTokenEndpointResponseObjectPreservesRawFields(t *testing.T) {
	got, ok := tokenEndpointResponseObject([]byte(`{"error":{"message":"bad code","code":"secret-auth-code","type":"invalid_request_error"}}`)).(map[string]any)
	if !ok {
		t.Fatalf("expected object response, got %#v", got)
	}
	errObj, ok := got["error"].(map[string]any)
	if !ok {
		t.Fatalf("expected nested error object, got %#v", got["error"])
	}
	if errObj["code"] != "secret-auth-code" {
		t.Fatalf("expected raw code field to be preserved, got %#v", errObj["code"])
	}
}

func TestExchangeCodeAtSuccess(t *testing.T) {
	server := newTokenEndpointTestServer(t, http.StatusOK, `{"access_token":"access-token","refresh_token":"refresh-token","expires_in":3600,"token_type":"Bearer"}`)
	defer server.Close()

	token, err := exchangeCodeAt(context.Background(), server.URL, "code", "verifier", codexOAuthRedirectURI, server.Client())
	if err != nil {
		t.Fatalf("expected success, got %v", err)
	}
	if token.AccessToken != "access-token" {
		t.Fatalf("unexpected access token %q", token.AccessToken)
	}
	if token.RefreshToken != "refresh-token" {
		t.Fatalf("unexpected refresh token %q", token.RefreshToken)
	}
	if token.ExpiresIn != 3600 {
		t.Fatalf("unexpected expires_in %d", token.ExpiresIn)
	}
	if token.TokenType != "Bearer" {
		t.Fatalf("unexpected token_type %q", token.TokenType)
	}
}

func TestAccessTokenDebugInfoExtractsClaims(t *testing.T) {
	token := testJWT(t, map[string]any{
		"client_id":  "app_test",
		"session_id": "authsess_test",
		"scp":        []string{"openid", "profile", "offline_access"},
		"exp":        float64(1780000000),
		"iat":        float64(1770000000),
		"sub":        "google-oauth2|123",
		"https://api.openai.com/auth": map[string]any{
			"chatgpt_account_id": "account-test",
			"chatgpt_user_id":    "user-test",
			"chatgpt_plan_type":  "free",
		},
	})

	got := accessTokenDebugInfo(token)
	if got["client_id"] != "app_test" {
		t.Fatalf("expected client_id, got %#v", got["client_id"])
	}
	if got["session_id"] != "authsess_test" {
		t.Fatalf("expected session_id, got %#v", got["session_id"])
	}
	if got["account_id"] != "account-test" {
		t.Fatalf("expected account_id, got %#v", got["account_id"])
	}
	if got["user_id"] != "user-test" {
		t.Fatalf("expected user_id, got %#v", got["user_id"])
	}
	if got["expires_at"] == "" {
		t.Fatalf("expected expires_at, got %#v", got["expires_at"])
	}
}

func TestTokenExchangeDebugUnsupportedRegion(t *testing.T) {
	err := &tokenExchangeHTTPError{
		StatusCode: http.StatusForbidden,
		Message:    "Country, region, or territory not supported",
		Body:       []byte(`{"error":{"code":"unsupported_country_region_territory","message":"Country, region, or territory not supported","type":"request_forbidden"}}`),
	}

	got := tokenExchangeDebug(err)
	if got["unsupported_country_region_territory"] != true {
		t.Fatalf("expected unsupported region flag, got %#v", got)
	}
	if got["token_endpoint_status"] != http.StatusForbidden {
		t.Fatalf("expected status, got %#v", got["token_endpoint_status"])
	}
}

func TestDetectEgressInfoAtSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ip":"69.33.8.104","city":"New York City","region":"New York","country":"US","org":"AS213607 WORLD FIRST COMMUNICATION LTD","timezone":"America/New_York"}`))
	}))
	defer server.Close()

	got := detectEgressInfoAt(context.Background(), server.Client(), server.URL)
	if !got.OK {
		t.Fatalf("expected OK probe, got %#v", got)
	}
	if got.Country != "US" || got.City != "New York City" {
		t.Fatalf("unexpected location %#v", got)
	}
}

func TestDetectEgressInfoAtFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "blocked", http.StatusForbidden)
	}))
	defer server.Close()

	got := detectEgressInfoAt(context.Background(), server.Client(), server.URL)
	if got.OK {
		t.Fatalf("expected failed probe, got %#v", got)
	}
	if !strings.Contains(got.Error, "HTTP 403") {
		t.Fatalf("expected HTTP status in error, got %#v", got)
	}
}

func TestHomeShowsCredentialChoices(t *testing.T) {
	server := &oauthServer{}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/", nil)

	server.home(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{
		"gpt2api Credential Helper",
		"ChatGPT / Codex OAuth",
		"Grok Token",
		`method="post"`,
		`action="/auth/start"`,
		`name="proxy_url"`,
		`Proxy URL (optional)`,
		`href="/grok"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected home page to contain %q, got %s", want, body)
		}
	}
}

func TestStartGetKeepsDirectOAuthFlow(t *testing.T) {
	server := &oauthServer{
		redirectURI: codexOAuthRedirectURI,
		flows:       map[string]oauthFlow{},
	}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, startPath, nil)

	server.start(rr, req)

	if rr.Code != http.StatusFound {
		t.Fatalf("expected redirect, got %d body=%s", rr.Code, rr.Body.String())
	}
	state := redirectedState(t, rr)
	flow, ok := server.flows[state]
	if !ok {
		t.Fatalf("expected flow for state %q", state)
	}
	if flow.ProxyURL != "" {
		t.Fatalf("expected direct flow proxy to be empty, got %q", flow.ProxyURL)
	}
}

func TestStartPostWithProxyCreatesFlowAndRedirects(t *testing.T) {
	proxyURL := "http://user:secret@127.0.0.1:8080"
	server := &oauthServer{
		redirectURI: codexOAuthRedirectURI,
		flows:       map[string]oauthFlow{},
	}
	form := url.Values{"proxy_url": {proxyURL}}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, startPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	server.start(rr, req)

	if rr.Code != http.StatusFound {
		t.Fatalf("expected redirect, got %d body=%s", rr.Code, rr.Body.String())
	}
	state := redirectedState(t, rr)
	flow, ok := server.flows[state]
	if !ok {
		t.Fatalf("expected flow for state %q", state)
	}
	if flow.ProxyURL != proxyURL {
		t.Fatalf("expected flow proxy %q, got %q", proxyURL, flow.ProxyURL)
	}
}

func TestStartPostWithInvalidProxyDoesNotEchoPassword(t *testing.T) {
	secret := "super-secret-password"
	proxyURL := "ftp://user:" + secret + "@example.com:21"
	server := &oauthServer{
		redirectURI: codexOAuthRedirectURI,
		flows:       map[string]oauthFlow{},
	}
	form := url.Values{"proxy_url": {proxyURL}}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, startPath, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	server.start(rr, req)

	if rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400, got %d", rr.Code)
	}
	body := rr.Body.String()
	if strings.Contains(body, secret) {
		t.Fatalf("proxy password leaked in response: %s", body)
	}
	if !strings.Contains(body, "ftp://example.com:21") {
		t.Fatalf("expected sanitized proxy summary, got %s", body)
	}
	if len(server.flows) != 0 {
		t.Fatalf("invalid proxy should not create flow, got %#v", server.flows)
	}
}

func TestCallbackUsesFlowProxyClient(t *testing.T) {
	proxyURL := "http://user:secret@127.0.0.1:8080"
	oldExchangeCode := exchangeCodeFunc
	oldDetectEgress := detectEgress
	exchangeCalled := false
	detectCalled := false
	exchangeCodeFunc = func(ctx context.Context, code string, verifier string, redirectURI string, client *http.Client) (*tokenResponse, error) {
		exchangeCalled = true
		assertClientUsesHTTPProxy(t, client, proxyURL)
		return &tokenResponse{
			AccessToken: testJWT(t, map[string]any{
				"client_id":  "app_test",
				"session_id": "authsess_test",
				"scp":        []string{"openid", "offline_access"},
				"exp":        float64(1780000000),
			}),
			RefreshToken: "refresh-token",
			TokenType:    "Bearer",
			ExpiresIn:    3600,
		}, nil
	}
	detectEgress = func(ctx context.Context, client *http.Client) localEnvironmentInfo {
		detectCalled = true
		assertClientUsesHTTPProxy(t, client, proxyURL)
		return localEnvironmentInfo{
			OK:         true,
			ProbeURL:   "https://example.test/ip",
			IP:         "203.0.113.10",
			Country:    "US",
			DetectedAt: "2026-05-22T00:00:00Z",
		}
	}
	t.Cleanup(func() {
		exchangeCodeFunc = oldExchangeCode
		detectEgress = oldDetectEgress
	})

	server := &oauthServer{
		redirectURI: codexOAuthRedirectURI,
		outputDir:   t.TempDir(),
		client:      &http.Client{Timeout: 20 * time.Second},
		flows: map[string]oauthFlow{
			"state-test": {
				Verifier:  "verifier",
				CreatedAt: time.Now(),
				ProxyURL:  proxyURL,
			},
		},
	}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, callbackPath+"?code=code-test&state=state-test", nil)

	server.callback(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d body=%s", rr.Code, rr.Body.String())
	}
	if !exchangeCalled {
		t.Fatal("expected token exchange to be called")
	}
	if !detectCalled {
		t.Fatal("expected egress detection to be called")
	}
	if _, ok := server.flows["state-test"]; ok {
		t.Fatal("expected callback to delete consumed flow")
	}
}

func TestGrokTokenPageContent(t *testing.T) {
	server := &oauthServer{}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, grokPath, nil)

	server.grokTokenPage(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	body := rr.Body.String()
	for _, want := range []string{
		"Grok Token Helper",
		"/grok/extension.zip",
		"https://grok.com/",
		"fetch-grok-token",
		"manual-grok-cookie",
		"Admin Fill Hints",
		"gpt2api-grok-helper",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected Grok page to contain %q, got %s", want, body)
		}
	}
}

func TestGrokExtensionZipContainsBridgeFiles(t *testing.T) {
	server := &oauthServer{}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, grokExtensionPath, nil)

	server.grokExtensionZip(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	zr, err := zip.NewReader(bytes.NewReader(rr.Body.Bytes()), int64(rr.Body.Len()))
	if err != nil {
		t.Fatalf("expected valid zip: %v", err)
	}
	files := map[string]string{}
	for _, file := range zr.File {
		rc, err := file.Open()
		if err != nil {
			t.Fatalf("open zip file %s: %v", file.Name, err)
		}
		raw, err := io.ReadAll(rc)
		_ = rc.Close()
		if err != nil {
			t.Fatalf("read zip file %s: %v", file.Name, err)
		}
		files[file.Name] = string(raw)
	}
	for _, name := range []string{"manifest.json", "background.js", "content.js"} {
		if files[name] == "" {
			t.Fatalf("expected extension zip to contain %s, got %#v", name, files)
		}
	}
	for _, want := range []string{
		`"manifest_version": 3`,
		`"permissions": ["cookies", "scripting", "tabs"]`,
		`https://grok.com/*`,
		`http://127.0.0.1/*`,
		`http://localhost/*`,
	} {
		if !strings.Contains(files["manifest.json"], want) {
			t.Fatalf("expected manifest to contain %q, got %s", want, files["manifest.json"])
		}
	}
	if !strings.Contains(files["background.js"], "chrome.cookies.getAll") {
		t.Fatalf("expected background script to read cookies, got %s", files["background.js"])
	}
	if !strings.Contains(files["background.js"], "chrome.scripting.executeScript") {
		t.Fatalf("expected background script to inject into open helper tabs, got %s", files["background.js"])
	}
	if !strings.Contains(files["content.js"], "GROK_COOKIES_RESULT") {
		t.Fatalf("expected content script bridge response, got %s", files["content.js"])
	}
	if !strings.Contains(files["content.js"], "__gpt2apiGrokTokenHelperInjected") {
		t.Fatalf("expected content script to be idempotent, got %s", files["content.js"])
	}
}

func TestParseGrokTokenInput(t *testing.T) {
	tests := []struct {
		name          string
		input         string
		wantOK        bool
		wantSSO       string
		wantSSORW     string
		wantCF        string
		wantName      string
		wantErrorText string
	}{
		{
			name:     "pure token",
			input:    "abc123456789",
			wantOK:   true,
			wantSSO:  "abc123456789",
			wantName: "grok-abc1234567",
		},
		{
			name:     "sso assignment",
			input:    "sso=abc",
			wantOK:   true,
			wantSSO:  "abc",
			wantName: "grok-abc",
		},
		{
			name:      "full cookie",
			input:     "other=x; sso=abc; sso-rw=def; cf_clearance=cf",
			wantOK:    true,
			wantSSO:   "abc",
			wantSSORW: "def",
			wantCF:    "cf",
			wantName:  "grok-abc",
		},
		{
			name:      "cookie header",
			input:     "Cookie: sso=abc; sso-rw=def",
			wantOK:    true,
			wantSSO:   "abc",
			wantSSORW: "def",
			wantName:  "grok-abc",
		},
		{
			name:          "missing sso",
			input:         "foo=bar; cf_clearance=cf",
			wantOK:        false,
			wantCF:        "cf",
			wantErrorText: "missing sso",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseGrokTokenInput(tt.input)
			if got.OK != tt.wantOK {
				t.Fatalf("expected ok=%v, got %#v", tt.wantOK, got)
			}
			if got.SSO != tt.wantSSO {
				t.Fatalf("expected sso=%q, got %#v", tt.wantSSO, got)
			}
			if got.SSORW != tt.wantSSORW {
				t.Fatalf("expected sso-rw=%q, got %#v", tt.wantSSORW, got)
			}
			if got.CFClearance != tt.wantCF {
				t.Fatalf("expected cf=%q, got %#v", tt.wantCF, got)
			}
			if got.RecommendedName != tt.wantName {
				t.Fatalf("expected name=%q, got %#v", tt.wantName, got)
			}
			if tt.wantErrorText != "" && !strings.Contains(got.Error, tt.wantErrorText) {
				t.Fatalf("expected error containing %q, got %#v", tt.wantErrorText, got)
			}
		})
	}
}

func TestRenderOAuthDebugPageKeepsAuthInfoWhenEgressProbeFails(t *testing.T) {
	oldDetect := detectEgress
	detectEgress = func(ctx context.Context, client *http.Client) localEnvironmentInfo {
		return localEnvironmentInfo{
			OK:         false,
			ProbeURL:   "https://example.invalid/json",
			DetectedAt: "2026-05-20T00:00:00Z",
			Error:      "probe failed",
		}
	}
	t.Cleanup(func() { detectEgress = oldDetect })

	token := &tokenResponse{
		AccessToken: testJWT(t, map[string]any{
			"client_id":  "app_test",
			"session_id": "authsess_test",
			"scp":        []string{"openid"},
			"exp":        float64(1780000000),
		}),
		RefreshToken: "refresh-token",
		TokenType:    "Bearer",
	}
	rr := httptest.NewRecorder()

	renderOAuthDebugPage(rr, context.Background(), nil, http.StatusOK, "Token saved", "summary", "/tmp/token.json", token, nil)

	body := rr.Body.String()
	for _, want := range []string{
		"Local Exchange Environment",
		"Current Auth / OAuth Result",
		"ChatGPT Web Session",
		"format-web-session",
		"clear-web-session",
		"Format JSON",
		"probe failed",
		"app_test",
		"authsess_test",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("expected page to contain %q, got %s", want, body)
		}
	}
}

func newTokenEndpointTestServer(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("expected POST, got %s", r.Method)
		}
		if got := r.Header.Get("Content-Type"); got != "application/x-www-form-urlencoded" {
			t.Errorf("unexpected content type %q", got)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
}

func redirectedState(t *testing.T, rr *httptest.ResponseRecorder) string {
	t.Helper()
	location := rr.Header().Get("Location")
	if location == "" {
		t.Fatal("expected redirect Location header")
	}
	redirectURL, err := url.Parse(location)
	if err != nil {
		t.Fatalf("parse redirect URL: %v", err)
	}
	if redirectURL.Host != "auth.openai.com" {
		t.Fatalf("expected auth.openai.com redirect, got %s", location)
	}
	state := strings.TrimSpace(redirectURL.Query().Get("state"))
	if state == "" {
		t.Fatalf("expected state query in redirect, got %s", location)
	}
	return state
}

func assertClientUsesHTTPProxy(t *testing.T, client *http.Client, want string) {
	t.Helper()
	if client == nil || client.Transport == nil {
		t.Fatalf("expected client with transport, got %#v", client)
	}
	tr, ok := client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("expected *http.Transport, got %T", client.Transport)
	}
	if tr.Proxy == nil {
		t.Fatal("expected HTTP proxy function")
	}
	targetURL, err := url.Parse("https://auth.openai.com/oauth/token")
	if err != nil {
		t.Fatal(err)
	}
	got, err := tr.Proxy(&http.Request{URL: targetURL})
	if err != nil {
		t.Fatalf("resolve proxy: %v", err)
	}
	if got == nil {
		t.Fatal("expected proxy URL, got nil")
	}
	if got.String() != want {
		t.Fatalf("expected proxy %q, got %q", want, got.String())
	}
}

func testJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	header, err := json.Marshal(map[string]any{"alg": "none", "typ": "JWT"})
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(header) + "." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}
