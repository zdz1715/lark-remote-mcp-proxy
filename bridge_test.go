package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/huh/v2"
)

func reserveFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve free port: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return port
}

func TestLoginPersistsAuthStateAndSupportsLocalhostRedirectURI(t *testing.T) {
	homeDir := t.TempDir()
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	var gotAppReq appAccessTokenRequest
	var gotOIDCReq oidcTokenRequest
	var gotOIDCAuthHeader string
	oidcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method: %s", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app_access_token":
			if err := json.NewDecoder(r.Body).Decode(&gotAppReq); err != nil {
				t.Errorf("decode app token request: %v", err)
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","app_access_token":"a-test-app-token","expire":7200}`)
		case "/oidc/access_token":
			gotOIDCAuthHeader = r.Header.Get("Authorization")
			if err := json.NewDecoder(r.Body).Decode(&gotOIDCReq); err != nil {
				t.Errorf("decode oidc token request: %v", err)
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, `{
				"code": 0,
				"msg": "success",
				"data": {
					"access_token": "u-login-access-token",
					"refresh_token": "ur-login-refresh-token",
					"expires_in": 7200,
					"token_type": "Bearer"
				}
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer oidcSrv.Close()

	callbackPort := reserveFreePort(t)
	customRedirect := fmt.Sprintf("http://localhost:%d/oauth/callback", callbackPort)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var openedURL string
	var badStateStatus int
	var goodStateStatus int
	callbackDone := make(chan error, 1)

	app := &cliApp{
		homeDir:       func() (string, error) { return homeDir, nil },
		executable:    func() (string, error) { return "/usr/local/bin/lark-remote-mcp-proxy", nil },
		isInteractive: func() bool { return false },
		newAuthManager: func(configDir string) *AuthManager {
			m := NewAuthManager(configDir)
			m.appTokenEndpoint = oidcSrv.URL + "/app_access_token"
			m.oidcAccessEndpoint = oidcSrv.URL + "/oidc/access_token"
			m.nowFunc = func() time.Time { return fixedNow }
			m.openBrowserFunc = func(rawURL string) error {
				openedURL = rawURL
				go func() {
					fail := func(err error) {
						callbackDone <- err
						cancel()
					}
					parsed, err := url.Parse(rawURL)
					if err != nil {
						fail(err)
						return
					}
					q := parsed.Query()
					redirectURI := q.Get("redirect_uri")
					state := q.Get("state")

					// 1. Verify mismatched state is rejected with HTTP 400.
					badResp, err := http.Get(redirectURI + "?code=bad_code&state=wrong_state")
					if err != nil {
						fail(err)
						return
					}
					badStateStatus = badResp.StatusCode
					_ = badResp.Body.Close()

					// 2. Send valid state and code to localhost custom callback path.
					goodResp, err := http.Get(redirectURI + "?code=auth_code_123&state=" + url.QueryEscape(state))
					if err != nil {
						fail(err)
						return
					}
					goodStateStatus = goodResp.StatusCode
					_ = goodResp.Body.Close()
					callbackDone <- nil
				}()
				return nil
			}
			return m
		},
		newBridge: NewBridge,
	}

	var stdout, stderr bytes.Buffer
	cmd := newRootCmd(app)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{
		"login",
		"--app-id", "cli_test_app",
		"--app-secret", "sec_test_value",
		"--redirect-uri", customRedirect,
	})

	if err := cmd.ExecuteContext(ctx); err != nil {
		select {
		case cbErr := <-callbackDone:
			if cbErr != nil {
				t.Fatalf("login failed: %v (callback err: %v, stderr=%s)", err, cbErr, stderr.String())
			}
		default:
		}
		t.Fatalf("login failed: %v (stderr=%s)", err, stderr.String())
	}
	if err := <-callbackDone; err != nil {
		t.Fatalf("callback simulation failed: %v", err)
	}

	if badStateStatus != http.StatusBadRequest {
		t.Fatalf("expected invalid state HTTP 400, got %d", badStateStatus)
	}
	if goodStateStatus != http.StatusOK {
		t.Fatalf("expected valid callback HTTP 200, got %d", goodStateStatus)
	}

	parsedAuthURL, err := url.Parse(openedURL)
	if err != nil {
		t.Fatalf("parse openedURL: %v", err)
	}
	if parsedAuthURL.Path != "/open-apis/authen/v1/index" {
		t.Fatalf("authorize URL path = %q, want /open-apis/authen/v1/index", parsedAuthURL.Path)
	}
	if parsedAuthURL.Query().Get("app_id") != "cli_test_app" {
		t.Fatalf("authorize URL missing app_id=cli_test_app: %s", openedURL)
	}
	if parsedAuthURL.Query().Get("redirect_uri") != customRedirect {
		t.Fatalf("authorize URL redirect_uri = %q, want %q", parsedAuthURL.Query().Get("redirect_uri"), customRedirect)
	}
	if parsedAuthURL.Query().Has("scope") {
		t.Fatalf("OIDC v1 authorize URL must not include scope param: %s", openedURL)
	}

	if gotAppReq.AppID != "cli_test_app" || gotAppReq.AppSecret != "sec_test_value" {
		t.Fatalf("unexpected app_access_token request: %+v", gotAppReq)
	}
	if gotOIDCAuthHeader != "Bearer a-test-app-token" {
		t.Fatalf("unexpected OIDC Authorization header: %q", gotOIDCAuthHeader)
	}
	if gotOIDCReq.GrantType != "authorization_code" || gotOIDCReq.Code != "auth_code_123" {
		t.Fatalf("unexpected OIDC token exchange payload: %+v", gotOIDCReq)
	}

	auth := NewAuthManager(ConfigDirForHome(homeDir))
	authInfo, err := os.Stat(auth.AuthPath())
	if err != nil {
		t.Fatalf("stat auth.json: %v", err)
	}
	if perm := authInfo.Mode().Perm(); perm != 0o600 {
		t.Fatalf("auth.json perm = %o, want 0600", perm)
	}
	st, err := auth.LoadAuthState()
	if err != nil {
		t.Fatalf("load auth.json: %v", err)
	}
	wantExpiry := fixedNow.Add(7200 * time.Second)
	if st.AppID != "cli_test_app" ||
		st.AppSecret != "sec_test_value" ||
		st.RedirectURI != customRedirect ||
		st.Token.AccessToken != "u-login-access-token" ||
		st.Token.RefreshToken != "ur-login-refresh-token" ||
		!st.Token.ExpiresAt.Equal(wantExpiry) {
		t.Fatalf("unexpected auth state: %+v (want expires_at=%s)", st, wantExpiry)
	}
}

func TestParseRedirectURIValidation(t *testing.T) {
	validCases := []struct {
		in       string
		wantRaw  string
		wantHost string
		wantPort int
		wantPath string
	}{
		{"", defaultRedirectURI, "127.0.0.1", 3000, "/callback"},
		{"http://localhost:3000/callback", "http://localhost:3000/callback", "127.0.0.1", 3000, "/callback"},
		{"http://127.0.0.1:8080/oauth/cb", "http://127.0.0.1:8080/oauth/cb", "127.0.0.1", 8080, "/oauth/cb"},
		{"http://[::1]:3001/callback", "http://[::1]:3001/callback", "::1", 3001, "/callback"},
		{"http://localhost:3000", "http://localhost:3000/callback", "127.0.0.1", 3000, "/callback"},
	}
	for _, tc := range validCases {
		got, err := ParseRedirectURI(tc.in)
		if err != nil {
			t.Fatalf("ParseRedirectURI(%q) unexpected error: %v", tc.in, err)
		}
		if got.raw != tc.wantRaw || got.listenHost != tc.wantHost || got.port != tc.wantPort || got.path != tc.wantPath {
			t.Fatalf("ParseRedirectURI(%q) = %+v, want raw=%q host=%q port=%d path=%q",
				tc.in, got, tc.wantRaw, tc.wantHost, tc.wantPort, tc.wantPath)
		}
	}

	for _, bad := range []string{
		"https://localhost:3000/callback",
		"http://example.com:3000/callback",
		"http://localhost/callback",
		"http://localhost:99999/callback",
	} {
		if _, err := ParseRedirectURI(bad); err == nil {
			t.Fatalf("expected ParseRedirectURI(%q) to fail", bad)
		}
	}
}

func TestLoginMissingCredentialsNonInteractiveFails(t *testing.T) {
	homeDir := t.TempDir()
	app := &cliApp{
		homeDir:        func() (string, error) { return homeDir, nil },
		executable:     func() (string, error) { return "/usr/local/bin/lark-remote-mcp-proxy", nil },
		isInteractive:  func() bool { return false },
		newAuthManager: NewAuthManager,
		newBridge:      NewBridge,
	}

	cmd := newRootCmd(app)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"login"})

	if err := cmd.ExecuteContext(context.Background()); err == nil {
		t.Fatal("expected error when non-interactive login is missing credentials")
	}
}

func TestSetupAndStdioReuseAuthState(t *testing.T) {
	homeDir := t.TempDir()
	auth := NewAuthManager(ConfigDirForHome(homeDir))

	noBinLookPath := func(string) (string, error) { return "", os.ErrNotExist }
	baseApp := func(interactive bool, mcpURL string) *cliApp {
		return &cliApp{
			homeDir:       func() (string, error) { return homeDir, nil },
			executable:    func() (string, error) { return "/opt/bin/lark-remote-mcp-proxy", nil },
			lookPath:      noBinLookPath,
			isInteractive: func() bool { return interactive },
			selectClientsForSetup: func(_ string, candidates []ClientCandidate) ([]string, error) {
				out := make([]string, 0, len(candidates))
				for _, c := range candidates {
					out = append(out, c.Client)
				}
				return out, nil
			},
			newAuthManager: NewAuthManager,
			newBridge: func(a *AuthManager) *Bridge {
				b := NewBridge(a)
				if mcpURL != "" {
					b.mcpEndpoint = mcpURL
				}
				return b
			},
		}
	}

	// 1. setup without login (missing auth.json or empty token) must ask user to run login first.
	failNoAuthCmd := newRootCmd(baseApp(true, ""))
	failNoAuthCmd.SetOut(io.Discard)
	failNoAuthCmd.SetErr(io.Discard)
	failNoAuthCmd.SetArgs([]string{"setup"})
	if err := failNoAuthCmd.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "login") {
		t.Fatalf("expected setup to ask user to login first when auth.json missing, got: %v", err)
	}

	if err := auth.SaveAuthState(AuthState{AppID: "cli_logged_in", AppSecret: "sec_logged_in"}); err != nil {
		t.Fatalf("save auth state without token: %v", err)
	}
	failNoTokenCmd := newRootCmd(baseApp(true, ""))
	failNoTokenCmd.SetOut(io.Discard)
	failNoTokenCmd.SetErr(io.Discard)
	failNoTokenCmd.SetArgs([]string{"setup"})
	if err := failNoTokenCmd.ExecuteContext(context.Background()); err == nil || !strings.Contains(err.Error(), "login") {
		t.Fatalf("expected setup to ask user to login first when token missing, got: %v", err)
	}

	// 2. Once logged in (auth.json with token), setup detects local CLI and succeeds.
	if err := os.WriteFile(claudeConfigPath(homeDir), []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("seed claude config: %v", err)
	}
	if err := auth.SaveAuthState(AuthState{
		AppID:     "cli_logged_in",
		AppSecret: "sec_logged_in",
		Token: Token{
			AccessToken:  "u-valid-token",
			RefreshToken: "ur-valid-refresh",
			ExpiresAt:    time.Now().Add(1 * time.Hour).UTC(),
		},
	}); err != nil {
		t.Fatalf("save auth state: %v", err)
	}

	reuseSetupCmd := newRootCmd(baseApp(false, ""))
	reuseSetupCmd.SetOut(io.Discard)
	reuseSetupCmd.SetErr(io.Discard)
	reuseSetupCmd.SetArgs([]string{"setup"})
	if err := reuseSetupCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("setup after login failed: %v", err)
	}

	// 3. Default stdio mode reuses auth.json, sends all built-in tools, handles >64KB lines,
	//    and logs real MCP clientInfo to stderr & proxy.log without polluting stdout.
	var srvMu sync.Mutex
	var receivedCount int
	var gotHeaders http.Header
	var maxPayloadLen int
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		srvMu.Lock()
		receivedCount++
		gotHeaders = r.Header.Clone()
		if len(body) > maxPayloadLen {
			maxPayloadLen = len(body)
		}
		srvMu.Unlock()
		var req struct {
			ID json.RawMessage `json:"id"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set(headerMCPSessionID, "feishu-sess-42")
		_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"ok":true,"size":%d}}`, string(req.ID), len(body))
	}))
	defer mcpSrv.Close()

	initReq := `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{"clientInfo":{"name":"claude-code","version":"1.2.3"}}}`
	largeText := strings.Repeat("a", 100*1024) // > 64KB bufio.Scanner default token limit
	largeReq := fmt.Sprintf(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"update-doc","arguments":{"content":"%s"}}}`, largeText)
	stdinData := initReq + "\n" + `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n" + largeReq + "\n"

	var stdout, stderr bytes.Buffer
	stdioCmd := newRootCmd(baseApp(false, mcpSrv.URL))
	stdioCmd.SetIn(strings.NewReader(stdinData))
	stdioCmd.SetOut(&stdout)
	stdioCmd.SetErr(&stderr)
	stdioCmd.SetArgs([]string{})

	if err := stdioCmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("stdio bridge failed: %v (stderr=%s)", err, stderr.String())
	}

	if receivedCount != 3 {
		t.Fatalf("expected 3 MCP requests, got %d", receivedCount)
	}
	if gotHeaders.Get("Content-Type") != "application/json" {
		t.Fatalf("unexpected Content-Type: %q", gotHeaders.Get("Content-Type"))
	}
	if gotHeaders.Get(headerLarkMCPUAT) != "u-valid-token" {
		t.Fatalf("unexpected %s: %q", headerLarkMCPUAT, gotHeaders.Get(headerLarkMCPUAT))
	}
	if gotHeaders.Get(headerLarkMCPAllowedTools) != builtinAllowedTools {
		t.Fatalf("unexpected %s: %q", headerLarkMCPAllowedTools, gotHeaders.Get(headerLarkMCPAllowedTools))
	}
	if maxPayloadLen < 100*1024 {
		t.Fatalf("expected large payload >= 100KB to pass untruncated, got %d bytes", maxPayloadLen)
	}
	lines := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 JSON-RPC response lines on stdout, got %d: %q", len(lines), stdout.String())
	}
	for _, wantLog := range []string{
		"client=claude-code@1.2.3",
		"mcp_session=feishu-sess-42",
		"method=tools/call",
		"tool=update-doc",
		"pid=",
		"ppid=",
	} {
		if !strings.Contains(stderr.String(), wantLog) {
			t.Fatalf("expected stderr log to contain %q, got:\n%s", wantLog, stderr.String())
		}
	}
	proxyLogBytes, err := os.ReadFile(filepath.Join(ConfigDirForHome(homeDir), proxyLogFileName))
	if err != nil {
		t.Fatalf("read proxy.log: %v", err)
	}
	if !strings.Contains(string(proxyLogBytes), "client=claude-code@1.2.3") {
		t.Fatalf("expected proxy.log to contain client info, got:\n%s", proxyLogBytes)
	}
}

func TestConcurrentRefreshDoubleCheckDeduplication(t *testing.T) {
	homeDir := t.TempDir()
	configDir := ConfigDirForHome(homeDir)
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	seedAuth := NewAuthManager(configDir)
	// Expires in 120s (< 300s lead time), so every concurrent caller observes it needs refresh.
	if err := seedAuth.SaveAuthState(AuthState{
		AppID:       "cli_concurrent",
		AppSecret:   "sec_concurrent",
		RedirectURI: "http://localhost:3000/callback",
		Token: Token{
			AccessToken:  "u-expiring-token",
			RefreshToken: "ur-initial-refresh",
			ExpiresAt:    fixedNow.Add(120 * time.Second),
		},
	}); err != nil {
		t.Fatalf("save auth state: %v", err)
	}

	var refreshCalls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app_access_token":
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","app_access_token":"a-refresh-app-token","expire":7200}`)
		case "/oidc/refresh_access_token":
			if r.Header.Get("Authorization") != "Bearer a-refresh-app-token" {
				http.Error(w, "missing app_access_token", http.StatusUnauthorized)
				return
			}
			n := refreshCalls.Add(1)
			var req oidcTokenRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if req.GrantType != "refresh_token" || req.RefreshToken != "ur-initial-refresh" {
				http.Error(w, "invalid refresh request", http.StatusBadRequest)
				return
			}
			// Keep lock held briefly so sibling goroutines contend on mutex + flock.
			time.Sleep(60 * time.Millisecond)
			_, _ = fmt.Fprintf(w, `{
				"code": 0,
				"msg": "success",
				"data": {
					"access_token": "u-refreshed-%d",
					"refresh_token": "ur-rotated-%d",
					"expires_in": 7200
				}
			}`, n, n)
		default:
			http.NotFound(w, r)
		}
	}))
	defer oauthSrv.Close()

	makeManager := func() *AuthManager {
		m := NewAuthManager(configDir)
		m.appTokenEndpoint = oauthSrv.URL + "/app_access_token"
		m.oidcRefreshEndpoint = oauthSrv.URL + "/oidc/refresh_access_token"
		m.nowFunc = func() time.Time { return fixedNow }
		m.logWriter = io.Discard
		return m
	}

	// Mix same-instance callers (sync.Mutex) and separate-instance callers (syscall.Flock + disk double-check).
	sharedManager := makeManager()
	const totalWorkers = 12
	results := make([]string, totalWorkers)
	errs := make([]error, totalWorkers)

	startCh := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < totalWorkers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			mgr := sharedManager
			if idx%2 == 1 {
				mgr = makeManager()
			}
			<-startCh
			results[idx], errs[idx] = mgr.ValidAccessToken(context.Background())
		}(i)
	}
	close(startCh)
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d failed: %v", i, err)
		}
		if results[i] != "u-refreshed-1" {
			t.Fatalf("worker %d got token %q, want %q", i, results[i], "u-refreshed-1")
		}
	}
	if got := refreshCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 refresh HTTP call due to double-checked locking, got %d", got)
	}

	persisted, err := seedAuth.LoadAuthState()
	if err != nil {
		t.Fatalf("load persisted auth.json: %v", err)
	}
	if persisted.Token.AccessToken != "u-refreshed-1" ||
		persisted.Token.RefreshToken != "ur-rotated-1" ||
		persisted.RedirectURI != "http://localhost:3000/callback" {
		t.Fatalf("unexpected persisted auth state: %+v", persisted)
	}
	info, err := os.Stat(seedAuth.AuthPath())
	if err != nil {
		t.Fatalf("stat auth.json: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("auth.json perm = %o, want 0600", info.Mode().Perm())
	}
}

func TestBridgeUnauthorizedForcesRefreshAndRetries(t *testing.T) {
	homeDir := t.TempDir()
	configDir := ConfigDirForHome(homeDir)
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

	auth := NewAuthManager(configDir)
	auth.nowFunc = func() time.Time { return fixedNow }
	auth.logWriter = io.Discard

	if err := auth.SaveAuthState(AuthState{
		AppID:     "cli_401",
		AppSecret: "sec_401",
		Token: Token{
			AccessToken:  "u-stale-token",
			RefreshToken: "ur-refresh-401",
			ExpiresAt:    fixedNow.Add(1 * time.Hour),
		},
	}); err != nil {
		t.Fatalf("save auth state: %v", err)
	}

	var refreshCalls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/app_access_token":
			_, _ = io.WriteString(w, `{"code":0,"msg":"ok","app_access_token":"a-401-app-token","expire":7200}`)
		case "/oidc/refresh_access_token":
			refreshCalls.Add(1)
			_, _ = io.WriteString(w, `{
				"code": 0,
				"msg": "success",
				"data": {
					"access_token": "u-fresh-after-401",
					"refresh_token": "ur-next-after-401",
					"expires_in": 7200
				}
			}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer oauthSrv.Close()
	auth.appTokenEndpoint = oauthSrv.URL + "/app_access_token"
	auth.oidcRefreshEndpoint = oauthSrv.URL + "/oidc/refresh_access_token"

	var mcpCalls atomic.Int32
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mcpCalls.Add(1)
		if r.Header.Get(headerLarkMCPUAT) == "u-stale-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Header.Get(headerLarkMCPUAT) != "u-fresh-after-401" {
			http.Error(w, "unexpected token", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":9,"result":{"retried":true}}`)
	}))
	defer mcpSrv.Close()

	bridge := NewBridge(auth)
	bridge.mcpEndpoint = mcpSrv.URL
	var stdout, stderr bytes.Buffer
	bridge.stderr = &stderr

	in := strings.NewReader(`{"jsonrpc":"2.0","id":9,"method":"tools/list"}` + "\n")
	if err := bridge.Run(context.Background(), in, &stdout); err != nil {
		t.Fatalf("bridge.Run failed: %v", err)
	}

	if refreshCalls.Load() != 1 {
		t.Fatalf("expected 1 refresh call, got %d", refreshCalls.Load())
	}
	if mcpCalls.Load() != 2 {
		t.Fatalf("expected 2 MCP calls (initial 401 + retry), got %d", mcpCalls.Load())
	}
	wantOut := `{"jsonrpc":"2.0","id":9,"result":{"retried":true}}` + "\n"
	if stdout.String() != wantOut {
		t.Fatalf("stdout = %q, want %q", stdout.String(), wantOut)
	}
	if !strings.Contains(stderr.String(), "401") {
		t.Fatalf("expected 401 log on stderr, got: %q", stderr.String())
	}
}

func TestBridgeNotificationEmptyResponseFiltered(t *testing.T) {
	homeDir := t.TempDir()
	auth := NewAuthManager(ConfigDirForHome(homeDir))
	if err := auth.SaveAuthState(AuthState{
		AppID:     "cli_notif",
		AppSecret: "sec_notif",
		Token: Token{
			AccessToken:  "u-notif-token",
			RefreshToken: "ur-notif-refresh",
			ExpiresAt:    time.Now().Add(1 * time.Hour).UTC(),
		},
	}); err != nil {
		t.Fatalf("save auth state: %v", err)
	}

	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var msg map[string]json.RawMessage
		_ = json.Unmarshal(body, &msg)
		if _, hasID := msg["id"]; !hasID {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}`)
	}))
	defer mcpSrv.Close()

	bridge := NewBridge(auth)
	bridge.mcpEndpoint = mcpSrv.URL
	var stdout, stderr bytes.Buffer
	bridge.stderr = &stderr

	// Notification only: stdout must remain completely empty (no blank line).
	notifOnly := `{"jsonrpc":"2.0","method":"notifications/initialized"}` + "\n"
	if err := bridge.Run(context.Background(), strings.NewReader(notifOnly), &stdout); err != nil {
		t.Fatalf("bridge.Run (notif only) failed: %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("expected empty stdout for notification with empty response, got %q", stdout.String())
	}

	// Notification followed by normal request: only the request response appears on stdout.
	mixed := notifOnly + `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n"
	if err := bridge.Run(context.Background(), strings.NewReader(mixed), &stdout); err != nil {
		t.Fatalf("bridge.Run (mixed) failed: %v", err)
	}
	want := `{"jsonrpc":"2.0","id":1,"result":{"tools":[]}}` + "\n"
	if stdout.String() != want {
		t.Fatalf("stdout = %q, want %q", stdout.String(), want)
	}
}

func TestSetupIdempotentClientConfigsWithoutSecret(t *testing.T) {
	homeDir := t.TempDir()
	const secretValue = "super-secret-value-never-write"
	const execPath = "/usr/local/bin/lark-remote-mcp-proxy"

	auth := NewAuthManager(ConfigDirForHome(homeDir))
	if err := auth.SaveAuthState(AuthState{
		AppID:     "cli_install_test",
		AppSecret: secretValue,
		Token: Token{
			AccessToken:  "u-install-test",
			RefreshToken: "ur-install-test",
			ExpiresAt:    time.Now().Add(time.Hour).UTC(),
		},
	}); err != nil {
		t.Fatalf("save auth state: %v", err)
	}

	// Pre-populate all three client config files with existing services, fields, comments, and legacy env/secrets.
	agyPath := agyConfigPath(homeDir)
	if err := os.MkdirAll(filepath.Dir(agyPath), 0o755); err != nil {
		t.Fatalf("mkdir agy dir: %v", err)
	}
	initialAgy := `{
  "theme": "dark",
  "mcpServers": {
    "other-server": {
      "command": "/usr/bin/other",
      "args": ["--flag"]
    },
    "lark-remote-mcp-proxy": {
      "command": "/old/path",
      "args": ["--app-secret", "` + secretValue + `"],
      "env": {
        "LARK_SECRET": "` + secretValue + `"
      },
      "timeout": 30
    }
  }
}
`
	if err := os.WriteFile(agyPath, []byte(initialAgy), 0o644); err != nil {
		t.Fatalf("write initial agy config: %v", err)
	}

	claudePath := claudeConfigPath(homeDir)
	initialClaude := `{
  "numStartups": 42,
  "mcpServers": {
    "github": {
      "type": "stdio",
      "command": "npx",
      "args": ["-y", "@modelcontextprotocol/server-github"]
    }
  }
}
`
	if err := os.WriteFile(claudePath, []byte(initialClaude), 0o600); err != nil {
		t.Fatalf("write initial claude config: %v", err)
	}

	codexPath := codexConfigPath(homeDir)
	if err := os.MkdirAll(filepath.Dir(codexPath), 0o755); err != nil {
		t.Fatalf("mkdir codex dir: %v", err)
	}
	initialCodex := `# Top-level codex comment
model = "gpt-5"

[mcp_servers.other]
# Keep other service intact
command = "/usr/bin/other"
args = ["--serve"]

[mcp_servers."lark-remote-mcp-proxy"] # keep inline header comment
# Keep lark-remote-mcp-proxy section comment
command = "/old/binary"
args = [
  "--app-secret",
  "` + secretValue + `",
]
env = { SECRET = "` + secretValue + `" }
startup_timeout_sec = 45

[profiles.dev]
# Trailing profile comment
approval_policy = "on-request"
`
	if err := os.WriteFile(codexPath, []byte(initialCodex), 0o644); err != nil {
		t.Fatalf("write initial codex config: %v", err)
	}

	runSetup := func() {
		t.Helper()
		app := &cliApp{
			homeDir:        func() (string, error) { return homeDir, nil },
			executable:     func() (string, error) { return execPath, nil },
			lookPath:       func(string) (string, error) { return "", os.ErrNotExist },
			isInteractive:  func() bool { return false },
			newAuthManager: NewAuthManager,
			newBridge:      NewBridge,
		}
		cmd := newRootCmd(app)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"setup"})
		if err := cmd.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("setup failed: %v", err)
		}
	}

	runSetup()

	agyAfter1, err := os.ReadFile(agyPath)
	if err != nil {
		t.Fatalf("read agy config: %v", err)
	}
	claudeAfter1, err := os.ReadFile(claudePath)
	if err != nil {
		t.Fatalf("read claude config: %v", err)
	}
	codexAfter1, err := os.ReadFile(codexPath)
	if err != nil {
		t.Fatalf("read codex config: %v", err)
	}

	// Second setup must be byte-for-byte idempotent.
	runSetup()

	agyAfter2, _ := os.ReadFile(agyPath)
	claudeAfter2, _ := os.ReadFile(claudePath)
	codexAfter2, _ := os.ReadFile(codexPath)

	if !bytes.Equal(agyAfter1, agyAfter2) {
		t.Fatalf("agy config not idempotent:\nfirst:\n%s\nsecond:\n%s", agyAfter1, agyAfter2)
	}
	if !bytes.Equal(claudeAfter1, claudeAfter2) {
		t.Fatalf("claude config not idempotent:\nfirst:\n%s\nsecond:\n%s", claudeAfter1, claudeAfter2)
	}
	if !bytes.Equal(codexAfter1, codexAfter2) {
		t.Fatalf("codex config not idempotent:\nfirst:\n%s\nsecond:\n%s", codexAfter1, codexAfter2)
	}

	for name, content := range map[string]string{
		"agy":    string(agyAfter1),
		"claude": string(claudeAfter1),
		"codex":  string(codexAfter1),
	} {
		if strings.Contains(content, secretValue) || strings.Contains(content, "app-secret") {
			t.Fatalf("%s config leaked secret or app-secret:\n%s", name, content)
		}
		if strings.Contains(content, "--allowed-tools") {
			t.Fatalf("%s config must not contain --allowed-tools:\n%s", name, content)
		}
	}

	// Verify agy structure and preserved fields.
	var agyObj map[string]any
	if err := json.Unmarshal(agyAfter1, &agyObj); err != nil {
		t.Fatalf("parse agy json: %v", err)
	}
	if agyObj["theme"] != "dark" {
		t.Fatalf("agy top-level field lost: %+v", agyObj)
	}
	agyServers := agyObj["mcpServers"].(map[string]any)
	if _, ok := agyServers["other-server"]; !ok {
		t.Fatal("agy existing other-server lost")
	}
	agyEntry := agyServers["lark-remote-mcp-proxy"].(map[string]any)
	if agyEntry["command"] != execPath {
		t.Fatalf("agy command = %v, want %s", agyEntry["command"], execPath)
	}
	if _, hasEnv := agyEntry["env"]; hasEnv {
		t.Fatalf("agy lark-remote-mcp-proxy must not contain env: %+v", agyEntry)
	}
	if agyEntry["timeout"] != float64(30) {
		t.Fatalf("agy custom field timeout lost: %+v", agyEntry)
	}
	if len(agyEntry["args"].([]any)) != 0 {
		t.Fatalf("agy args should be empty, got %+v", agyEntry["args"])
	}

	// Verify claude structure, type="stdio", preserved fields, and permissions.
	var claudeObj map[string]any
	if err := json.Unmarshal(claudeAfter1, &claudeObj); err != nil {
		t.Fatalf("parse claude json: %v", err)
	}
	if claudeObj["numStartups"] != float64(42) {
		t.Fatalf("claude top-level field lost: %+v", claudeObj)
	}
	claudeServers := claudeObj["mcpServers"].(map[string]any)
	if _, ok := claudeServers["github"]; !ok {
		t.Fatal("claude existing github server lost")
	}
	claudeEntry := claudeServers["lark-remote-mcp-proxy"].(map[string]any)
	if claudeEntry["type"] != "stdio" {
		t.Fatalf("claude lark-remote-mcp-proxy type = %v, want stdio", claudeEntry["type"])
	}
	if claudeEntry["command"] != execPath {
		t.Fatalf("claude lark-remote-mcp-proxy command = %v, want %s", claudeEntry["command"], execPath)
	}
	if _, hasEnv := claudeEntry["env"]; hasEnv {
		t.Fatalf("claude lark-remote-mcp-proxy must not contain env: %+v", claudeEntry)
	}
	claudeInfo, _ := os.Stat(claudePath)
	if claudeInfo.Mode().Perm() != 0o600 {
		t.Fatalf("claude config perm changed to %o, want 0600", claudeInfo.Mode().Perm())
	}

	// Verify codex TOML comments, other sections, non-env fields, and single managed table.
	codexStr := string(codexAfter1)
	for _, wantSubstr := range []string{
		"# Top-level codex comment",
		`model = "gpt-5"`,
		"[mcp_servers.other]",
		"# Keep other service intact",
		"[mcp_servers.lark-remote-mcp-proxy] # keep inline header comment",
		"# Keep lark-remote-mcp-proxy section comment",
		`command = "` + execPath + `"`,
		`args = []`,
		`startup_timeout_sec = 45`,
		"[profiles.dev]",
		"# Trailing profile comment",
	} {
		if !strings.Contains(codexStr, wantSubstr) {
			t.Fatalf("codex config missing %q:\n%s", wantSubstr, codexStr)
		}
	}
	if strings.Contains(codexStr, "env =") {
		t.Fatalf("codex config must not contain env:\n%s", codexStr)
	}
	if strings.Count(codexStr, "[mcp_servers.lark-remote-mcp-proxy]") != 1 {
		t.Fatalf("expected exactly one [mcp_servers.lark-remote-mcp-proxy] section:\n%s", codexStr)
	}
}

func TestSetupDeclarativeSyncInstallAndUncheckRemove(t *testing.T) {
	homeDir := t.TempDir()
	configDir := ConfigDirForHome(homeDir)
	const execPath = "/usr/local/bin/lark-remote-mcp-proxy"

	auth := NewAuthManager(configDir)
	if err := auth.SaveAuthState(AuthState{
		AppID:     "cli_meta",
		AppSecret: "sec_meta",
		Token: Token{
			AccessToken:  "u-meta-token",
			RefreshToken: "ur-meta-refresh",
			ExpiresAt:    time.Now().Add(time.Hour).UTC(),
		},
	}); err != nil {
		t.Fatalf("save auth state: %v", err)
	}

	codexPath := codexConfigPath(homeDir)
	if err := os.MkdirAll(filepath.Dir(codexPath), 0o755); err != nil {
		t.Fatalf("mkdir codex: %v", err)
	}
	initialCodex := `# Top comment
model = "gpt-5"

[mcp_servers.other]
command = "/usr/bin/other"

[profiles.dev]
approval_policy = "on-request"
`
	if err := os.WriteFile(codexPath, []byte(initialCodex), 0o644); err != nil {
		t.Fatalf("write codex config: %v", err)
	}

	claudePath := claudeConfigPath(homeDir)
	initialClaude := `{
  "numStartups": 7,
  "mcpServers": {
    "github": {
      "type": "stdio",
      "command": "npx",
      "args": []
    }
  }
}
`
	if err := os.WriteFile(claudePath, []byte(initialClaude), 0o644); err != nil {
		t.Fatalf("write claude config: %v", err)
	}

	fakeLookPath := func(bin string) (string, error) {
		if bin == "claude" {
			return "/usr/local/bin/claude", nil
		}
		return "", os.ErrNotExist
	}

	// 1. First setup: only detected [claude, codex] appear (both Installed=false); user checks claude + codex.
	var firstCandidates []ClientCandidate
	setupApp := &cliApp{
		homeDir:       func() (string, error) { return homeDir, nil },
		executable:    func() (string, error) { return execPath, nil },
		lookPath:      fakeLookPath,
		isInteractive: func() bool { return true },
		selectClientsForSetup: func(_ string, candidates []ClientCandidate) ([]string, error) {
			firstCandidates = append([]ClientCandidate(nil), candidates...)
			return []string{"claude", "codex"}, nil
		},
		newAuthManager: NewAuthManager,
		newBridge:      NewBridge,
	}
	cmd1 := newRootCmd(setupApp)
	cmd1.SetOut(io.Discard)
	cmd1.SetErr(io.Discard)
	cmd1.SetArgs([]string{"setup"})
	if err := cmd1.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("first setup failed: %v", err)
	}

	if len(firstCandidates) != 2 ||
		firstCandidates[0].Client != "claude" || firstCandidates[0].Installed ||
		firstCandidates[1].Client != "codex" || firstCandidates[1].Installed {
		t.Fatalf("expected only detected uninstalled [claude, codex], got: %+v", firstCandidates)
	}
	if _, err := os.Stat(agyConfigPath(homeDir)); !os.IsNotExist(err) {
		t.Fatalf("undetected agy config should not be created, stat err=%v", err)
	}
	// Verify no redundant setup.json is created.
	if _, err := os.Stat(filepath.Join(configDir, "setup.json")); !os.IsNotExist(err) {
		t.Fatalf("setup.json must not be created, err=%v", err)
	}

	// 2. Second setup: agy appears locally (Installed=false), claude & codex show Installed=true;
	//    user checks agy + claude and UNCHECKS codex -> agy installed, codex cleanly removed!
	if err := os.MkdirAll(filepath.Join(homeDir, ".gemini"), 0o755); err != nil {
		t.Fatalf("mkdir .gemini: %v", err)
	}
	var secondCandidates []ClientCandidate
	setupApp.selectClientsForSetup = func(_ string, candidates []ClientCandidate) ([]string, error) {
		secondCandidates = append([]ClientCandidate(nil), candidates...)
		return []string{"agy", "claude"}, nil
	}
	cmd2 := newRootCmd(setupApp)
	cmd2.SetOut(io.Discard)
	cmd2.SetErr(io.Discard)
	cmd2.SetArgs([]string{"setup"})
	if err := cmd2.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("second setup failed: %v", err)
	}

	if len(secondCandidates) != 3 ||
		secondCandidates[0].Client != "agy" || secondCandidates[0].Installed ||
		secondCandidates[1].Client != "claude" || !secondCandidates[1].Installed ||
		secondCandidates[2].Client != "codex" || !secondCandidates[2].Installed {
		t.Fatalf("unexpected installed statuses on second setup: %+v", secondCandidates)
	}

	codexAfterUncheck, err := os.ReadFile(codexPath)
	if err != nil {
		t.Fatalf("read codex after uncheck: %v", err)
	}
	if strings.Contains(string(codexAfterUncheck), "lark-remote-mcp-proxy") {
		t.Fatalf("codex still contains lark-remote-mcp-proxy after unchecking:\n%s", codexAfterUncheck)
	}
	for _, want := range []string{"# Top comment", `model = "gpt-5"`, "[mcp_servers.other]", "[profiles.dev]"} {
		if !strings.Contains(string(codexAfterUncheck), want) {
			t.Fatalf("codex lost %q after unchecking:\n%s", want, codexAfterUncheck)
		}
	}

	// 3. Delete agy file manually, then user UNCHECKS ALL clients (selected = []).
	//    Remaining claude config is cleaned, and auth.json stays completely intact!
	_ = os.Remove(agyConfigPath(homeDir))
	setupApp.selectClientsForSetup = func(string, []ClientCandidate) ([]string, error) {
		return []string{}, nil
	}
	cmd3 := newRootCmd(setupApp)
	cmd3.SetOut(io.Discard)
	cmd3.SetErr(io.Discard)
	cmd3.SetArgs([]string{"setup"})
	if err := cmd3.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("uncheck-all setup failed: %v", err)
	}

	claudeAfterUncheck, err := os.ReadFile(claudePath)
	if err != nil {
		t.Fatalf("read claude after uncheck-all: %v", err)
	}
	var claudeObj map[string]any
	if err := json.Unmarshal(claudeAfterUncheck, &claudeObj); err != nil {
		t.Fatalf("parse claude json after uncheck-all: %v", err)
	}
	if claudeObj["numStartups"] != float64(7) {
		t.Fatalf("claude top-level key lost after uncheck-all: %+v", claudeObj)
	}
	claudeServers := claudeObj["mcpServers"].(map[string]any)
	if _, exists := claudeServers["lark-remote-mcp-proxy"]; exists {
		t.Fatalf("claude still contains lark-remote-mcp-proxy: %+v", claudeServers)
	}
	if _, ok := claudeServers["github"]; !ok {
		t.Fatalf("claude lost github server after uncheck-all: %+v", claudeServers)
	}
	if _, err := auth.LoadAuthState(); err != nil {
		t.Fatalf("auth.json must be preserved after unchecking all: %v", err)
	}
}

func TestInteractiveAbortNormalizedToCanceled(t *testing.T) {
	homeDir := t.TempDir()
	auth := NewAuthManager(ConfigDirForHome(homeDir))
	_ = auth.SaveAuthState(AuthState{
		AppID:     "cli_abort",
		AppSecret: "sec_abort",
		Token:     Token{AccessToken: "u-abort", RefreshToken: "ur-abort", ExpiresAt: time.Now().Add(time.Hour).UTC()},
	})
	_ = os.WriteFile(claudeConfigPath(homeDir), []byte("{}\n"), 0o644)

	app := &cliApp{
		homeDir:       func() (string, error) { return homeDir, nil },
		executable:    func() (string, error) { return "/bin/proxy", nil },
		lookPath:      func(string) (string, error) { return "", os.ErrNotExist },
		isInteractive: func() bool { return true },
		selectClientsForSetup: func(string, []ClientCandidate) ([]string, error) {
			return nil, huh.ErrUserAborted
		},
		newAuthManager: NewAuthManager,
		newBridge:      NewBridge,
	}
	cmd := newRootCmd(app)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"setup"})
	err := cmd.ExecuteContext(context.Background())
	if !errors.Is(err, errUserCanceled) {
		t.Fatalf("expected errUserCanceled on user abort, got: %v", err)
	}
}

func TestBridgeExitsImmediatelyOnContextCancel(t *testing.T) {
	homeDir := t.TempDir()
	auth := NewAuthManager(ConfigDirForHome(homeDir))
	if err := auth.SaveAuthState(AuthState{
		AppID:     "cli_ctx",
		AppSecret: "sec_ctx",
		Token: Token{
			AccessToken:  "u-ctx-token",
			RefreshToken: "ur-ctx-refresh",
			ExpiresAt:    time.Now().Add(time.Hour).UTC(),
		},
	}); err != nil {
		t.Fatalf("save auth state: %v", err)
	}

	pr, pw := io.Pipe()
	defer func() {
		_ = pw.Close()
		_ = pr.Close()
	}()

	ctx, cancel := context.WithCancel(context.Background())
	bridge := NewBridge(auth)
	bridge.stderr = io.Discard

	done := make(chan error, 1)
	go func() {
		done <- bridge.Run(ctx, pr, io.Discard)
	}()

	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got: %v", err)
		}
	case <-time.After(1 * time.Second):
		t.Fatal("bridge.Run blocked on stdin and failed to exit after context cancellation")
	}
}

func TestLoginInteractiveReuseOrResetCredentials(t *testing.T) {
	homeDir := t.TempDir()
	auth := NewAuthManager(ConfigDirForHome(homeDir))
	if err := auth.SaveAuthState(AuthState{
		AppID:       "cli_old",
		AppSecret:   "sec_old",
		RedirectURI: "http://localhost:3000/callback",
	}); err != nil {
		t.Fatalf("save existing auth state: %v", err)
	}

	// Verify Esc and Ctrl+C are both bound to Quit.
	km := larkKeyMap()
	quitKeys := km.Quit.Keys()
	hasEsc, hasCtrlC := false, false
	for _, k := range quitKeys {
		if k == "esc" {
			hasEsc = true
		}
		if k == "ctrl+c" {
			hasCtrlC = true
		}
	}
	if !hasEsc || !hasCtrlC {
		t.Fatalf("expected Quit keys to include esc and ctrl+c, got %v", quitKeys)
	}

	// Case 1: Reuse existing credentials (default choice) also preserves saved redirect_uri.
	prompted := false
	appReuse := &cliApp{
		isInteractive: func() bool { return true },
		confirmReuseCredentials: func(appID string) (bool, error) {
			if appID != "cli_old" {
				t.Fatalf("unexpected existing appID: %q", appID)
			}
			return true, nil
		},
		promptCredentials: func(Credentials) (Credentials, error) {
			prompted = true
			return Credentials{}, nil
		},
	}
	creds, redirectURI, err := appReuse.resolveLoginInput(auth, "", "", defaultRedirectURI, false)
	if err != nil {
		t.Fatalf("resolveLoginInput (reuse) failed: %v", err)
	}
	if prompted {
		t.Fatal("promptCredentials should not be called when user chooses to reuse existing credentials")
	}
	if creds.AppID != "cli_old" || creds.AppSecret != "sec_old" || redirectURI != "http://localhost:3000/callback" {
		t.Fatalf("unexpected reused input: creds=%+v redirect=%q", creds, redirectURI)
	}

	// Case 2: Reset and re-enter new credentials resets redirect_uri to default when not explicitly passed.
	appReset := &cliApp{
		isInteractive: func() bool { return true },
		confirmReuseCredentials: func(string) (bool, error) {
			return false, nil
		},
		promptCredentials: func(in Credentials) (Credentials, error) {
			if in.AppID != "" || in.AppSecret != "" {
				t.Fatalf("expected blank credentials on reset, got %+v", in)
			}
			return Credentials{AppID: "cli_new", AppSecret: "sec_new"}, nil
		},
	}
	newCreds, resetRedirect, err := appReset.resolveLoginInput(auth, "", "", defaultRedirectURI, false)
	if err != nil {
		t.Fatalf("resolveLoginInput (reset) failed: %v", err)
	}
	if newCreds.AppID != "cli_new" || newCreds.AppSecret != "sec_new" || resetRedirect != defaultRedirectURI {
		t.Fatalf("unexpected reset input: creds=%+v redirect=%q", newCreds, resetRedirect)
	}
}

func TestBridgeDetailedLoggingAndConcurrentRequests(t *testing.T) {
	homeDir := t.TempDir()
	auth := NewAuthManager(ConfigDirForHome(homeDir))
	if err := auth.SaveAuthState(AuthState{
		AppID:     "cli_conc",
		AppSecret: "sec_conc",
		Token: Token{
			AccessToken:  "u-conc-token",
			RefreshToken: "ur-conc-refresh",
			ExpiresAt:    time.Now().Add(time.Hour).UTC(),
		},
	}); err != nil {
		t.Fatalf("save auth state: %v", err)
	}

	slowStarted := make(chan struct{})
	fastDone := make(chan struct{})
	mcpSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Params.Name {
		case "slow-tool":
			close(slowStarted)
			select {
			case <-fastDone:
			case <-time.After(2 * time.Second):
				t.Error("fast-tool was blocked behind slow-tool")
			}
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"content":[{"type":"text","text":"ok"}]}}`, string(req.ID))
		case "list-docs":
			<-slowStarted
			defer close(fastDone)
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{"isError":true,"content":[{"type":"text","text":"GetWikiNode failed: errorCode=99991679"}]}}`, string(req.ID))
		default:
			_, _ = fmt.Fprintf(w, `{"jsonrpc":"2.0","id":%s,"result":{}}`, string(req.ID))
		}
	}))
	defer mcpSrv.Close()

	bridge := NewBridge(auth)
	bridge.mcpEndpoint = mcpSrv.URL
	var stdout, stderr bytes.Buffer
	bridge.stderr = &stderr

	stdin := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"slow-tool","arguments":{"k":"v"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list-docs","arguments":{"doc_id":"https://feishu.cn/wiki/abc"}}}`,
	}, "\n") + "\n"

	if err := bridge.Run(context.Background(), strings.NewReader(stdin), &stdout); err != nil {
		t.Fatalf("bridge.Run failed: %v", err)
	}

	outLines := strings.Split(strings.TrimSuffix(stdout.String(), "\n"), "\n")
	if len(outLines) != 2 {
		t.Fatalf("expected 2 stdout lines, got %d: %q", len(outLines), stdout.String())
	}
	joinedOut := stdout.String()
	if !strings.Contains(joinedOut, `"id":1`) || !strings.Contains(joinedOut, `"id":2`) {
		t.Fatalf("expected both id=1 and id=2 responses on stdout, got: %q", joinedOut)
	}

	logs := stderr.String()
	for _, want := range []string{
		"mcp request received",
		"req_bytes=",
		"resp_bytes=",
		`args="{\"doc_id\":\"https://feishu.cn/wiki/abc\"}"`,
		"WARN",
		"mcp response contains error",
		"99991679",
	} {
		if !strings.Contains(logs, want) {
			t.Fatalf("expected detailed log to contain %q, got:\n%s", want, logs)
		}
	}
}

func TestVersionCommand(t *testing.T) {
	var stdout bytes.Buffer
	cmd := newRootCmd(defaultCLIApp())
	cmd.SetOut(&stdout)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"version"})
	if err := cmd.ExecuteContext(context.Background()); err != nil {
		t.Fatalf("version command failed: %v", err)
	}
	got := strings.TrimSpace(stdout.String())
	if got == "" || strings.Contains(got, "\n") {
		t.Fatalf("expected single-line version string, got: %q", stdout.String())
	}
}

func TestResolveClientCommand(t *testing.T) {
	inPath := func(name string) (string, error) {
		if name == mcpServerName {
			return "/Users/test/go/bin/lark-remote-mcp-proxy", nil
		}
		return "", os.ErrNotExist
	}
	notInPath := func(string) (string, error) {
		return "", os.ErrNotExist
	}

	// Installed in PATH -> write command name only.
	if got := resolveClientCommand("/Users/test/go/bin/lark-remote-mcp-proxy", inPath); got != mcpServerName {
		t.Fatalf("expected %q when in PATH, got %q", mcpServerName, got)
	}
	// Not in PATH (e.g. local debug build / go run / downloaded binary) -> fall back to absolute path.
	localBin := "/Users/test/work/lark-remote-mcp-proxy"
	if got := resolveClientCommand(localBin, notInPath); got != localBin {
		t.Fatalf("expected %q when not in PATH, got %q", localBin, got)
	}
	winBin := `C:\Tools\lark-remote-mcp-proxy\lark-remote-mcp-proxy.exe`
	if got := resolveClientCommand(winBin, notInPath); got != winBin {
		t.Fatalf("expected %q when not in PATH on Windows, got %q", winBin, got)
	}
}

func TestOpenBrowserCommand(t *testing.T) {
	url := "https://open.feishu.cn/open-apis/authen/v1/index?app_id=cli_x&state=abc"

	tests := []struct {
		goos     string
		wantName string
		wantArgs []string
		wantErr  bool
	}{
		{
			goos:     "darwin",
			wantName: "open",
			wantArgs: []string{url},
		},
		{
			goos:     "linux",
			wantName: "xdg-open",
			wantArgs: []string{url},
		},
		{
			goos:     "windows",
			wantName: "rundll32",
			wantArgs: []string{"url.dll,FileProtocolHandler", url},
		},
		{
			goos:    "plan9",
			wantErr: true,
		},
	}

	for _, tc := range tests {
		name, args, err := openBrowserCommand(tc.goos, url)
		if tc.wantErr {
			if err == nil {
				t.Fatalf("goos=%s: expected error, got nil", tc.goos)
			}
			continue
		}
		if err != nil {
			t.Fatalf("goos=%s: unexpected error: %v", tc.goos, err)
		}
		if name != tc.wantName {
			t.Fatalf("goos=%s: name = %q, want %q", tc.goos, name, tc.wantName)
		}
		if len(args) != len(tc.wantArgs) {
			t.Fatalf("goos=%s: args = %v, want %v", tc.goos, args, tc.wantArgs)
		}
		for i := range args {
			if args[i] != tc.wantArgs[i] {
				t.Fatalf("goos=%s: args[%d] = %q, want %q", tc.goos, i, args[i], tc.wantArgs[i])
			}
		}
	}
}
