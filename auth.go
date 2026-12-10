package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nexuer/log"
)

const (
	defaultAuthorizeEndpoint   = "https://open.feishu.cn/open-apis/authen/v1/index"
	defaultAppTokenEndpoint    = "https://open.feishu.cn/open-apis/auth/v3/app_access_token/internal"
	defaultOIDCAccessEndpoint  = "https://open.feishu.cn/open-apis/authen/v1/oidc/access_token"
	defaultOIDCRefreshEndpoint = "https://open.feishu.cn/open-apis/authen/v1/oidc/refresh_access_token"
	defaultRedirectURI         = "http://127.0.0.1:3000/callback"
	defaultRefreshLeadTime     = 300 * time.Second
	defaultLoginTimeout        = 5 * time.Minute

	authFileName     = "auth.json"
	authLockFileName = "auth.lock"
)

// Credentials holds the Feishu/Lark application credentials.
type Credentials struct {
	AppID     string `json:"app_id"`
	AppSecret string `json:"app_secret"`
}

// Token holds the user access token, refresh token, and expiration timestamp.
type Token struct {
	AccessToken  string    `json:"access_token"`
	RefreshToken string    `json:"refresh_token"`
	ExpiresAt    time.Time `json:"expires_at"`
}

// AuthState is persisted as ~/.config/lark-remote-mcp-proxy/auth.json (0600).
type AuthState struct {
	AppID       string `json:"app_id"`
	AppSecret   string `json:"app_secret"`
	RedirectURI string `json:"redirect_uri,omitempty"`
	Token       Token  `json:"token"`
}

type parsedRedirectURI struct {
	raw        string
	listenHost string
	port       int
	path       string
}

type appAccessTokenRequest struct {
	AppID     string `json:"app_id"`
	AppSecret string `json:"app_secret"`
}

type appAccessTokenResponse struct {
	Code           int    `json:"code"`
	Msg            string `json:"msg"`
	AppAccessToken string `json:"app_access_token"`
	Expire         int64  `json:"expire"`
}

type oidcTokenRequest struct {
	GrantType    string `json:"grant_type"`
	Code         string `json:"code,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
}

type oidcTokenData struct {
	AccessToken      string `json:"access_token"`
	RefreshToken     string `json:"refresh_token"`
	TokenType        string `json:"token_type"`
	ExpiresIn        int64  `json:"expires_in"`
	RefreshExpiresIn int64  `json:"refresh_expires_in"`
}

type oidcTokenResponse struct {
	Code int           `json:"code"`
	Msg  string        `json:"msg"`
	Data oidcTokenData `json:"data"`
}

// AuthManager coordinates auth.json storage, OIDC login, and concurrent token refresh.
type AuthManager struct {
	configDir           string
	authorizeEndpoint   string
	appTokenEndpoint    string
	oidcAccessEndpoint  string
	oidcRefreshEndpoint string
	refreshLeadTime     time.Duration
	loginTimeout        time.Duration
	httpClient          *http.Client
	nowFunc             func() time.Time
	openBrowserFunc     func(rawURL string) error
	logWriter           io.Writer
	logger              *log.Logger

	mu    sync.Mutex
	logMu sync.RWMutex
}

// ConfigDirForHome returns the state directory under the specified home directory.
func ConfigDirForHome(homeDir string) string {
	return filepath.Join(homeDir, ".config", "lark-remote-mcp-proxy")
}

// NewAuthManager constructs an AuthManager rooted at configDir.
func NewAuthManager(configDir string) *AuthManager {
	return &AuthManager{
		configDir:           configDir,
		authorizeEndpoint:   defaultAuthorizeEndpoint,
		appTokenEndpoint:    defaultAppTokenEndpoint,
		oidcAccessEndpoint:  defaultOIDCAccessEndpoint,
		oidcRefreshEndpoint: defaultOIDCRefreshEndpoint,
		refreshLeadTime:     defaultRefreshLeadTime,
		loginTimeout:        defaultLoginTimeout,
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
		nowFunc:         time.Now,
		openBrowserFunc: openBrowserMacOS,
		logWriter:       os.Stderr,
	}
}

func (m *AuthManager) now() time.Time {
	if m.nowFunc != nil {
		return m.nowFunc()
	}
	return time.Now()
}

func (m *AuthManager) logf(format string, args ...any) {
	if m.logWriter == nil {
		return
	}
	_, _ = fmt.Fprintf(m.logWriter, format+"\n", args...)
}

// SetLogger attaches a structured logger used for token refresh diagnostics in stdio mode.
func (m *AuthManager) SetLogger(l *log.Logger) {
	m.logMu.Lock()
	m.logger = l
	m.logMu.Unlock()
}

func (m *AuthManager) getLogger() *log.Logger {
	m.logMu.RLock()
	l := m.logger
	m.logMu.RUnlock()
	return l
}

func (m *AuthManager) AuthPath() string {
	return filepath.Join(m.configDir, authFileName)
}

func (m *AuthManager) AuthLockPath() string {
	return filepath.Join(m.configDir, authLockFileName)
}

func (m *AuthManager) ensureConfigDir() error {
	if err := os.MkdirAll(m.configDir, 0o700); err != nil {
		return fmt.Errorf("create config dir %s: %w", m.configDir, err)
	}
	return nil
}

// LoadAuthState reads ~/.config/lark-remote-mcp-proxy/auth.json.
func (m *AuthManager) LoadAuthState() (AuthState, error) {
	data, err := os.ReadFile(m.AuthPath())
	if err != nil {
		return AuthState{}, err
	}
	var st AuthState
	if err := json.Unmarshal(data, &st); err != nil {
		return AuthState{}, fmt.Errorf("parse %s: %w", m.AuthPath(), err)
	}
	st.AppID = strings.TrimSpace(st.AppID)
	st.AppSecret = strings.TrimSpace(st.AppSecret)
	st.RedirectURI = strings.TrimSpace(st.RedirectURI)
	st.Token.AccessToken = strings.TrimSpace(st.Token.AccessToken)
	st.Token.RefreshToken = strings.TrimSpace(st.Token.RefreshToken)
	return st, nil
}

// SaveAuthState atomically writes auth.json with 0600 permissions via temp file + os.Rename.
func (m *AuthManager) SaveAuthState(st AuthState) error {
	st.AppID = strings.TrimSpace(st.AppID)
	st.AppSecret = strings.TrimSpace(st.AppSecret)
	st.RedirectURI = strings.TrimSpace(st.RedirectURI)
	if st.AppID == "" || st.AppSecret == "" {
		return errors.New("app_id and app_secret are required")
	}
	if err := m.ensureConfigDir(); err != nil {
		return err
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return fmt.Errorf("encode auth state: %w", err)
	}
	data = append(data, '\n')
	return atomicWriteFile(m.AuthPath(), data, 0o600)
}

func atomicWriteFile(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %s: %w", dir, err)
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file %s: %w", tmpPath, err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file %s: %w", tmpPath, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fmt.Errorf("rename temp file to %s: %w", path, err)
	}
	cleanup = false
	return nil
}

func (m *AuthManager) withFileLock(fn func() error) error {
	if err := m.ensureConfigDir(); err != nil {
		return err
	}
	lockFile, err := os.OpenFile(m.AuthLockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open lock file %s: %w", m.AuthLockPath(), err)
	}
	defer func() {
		_ = lockFile.Close()
	}()

	if err := syscall.Flock(int(lockFile.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("acquire flock on %s: %w", m.AuthLockPath(), err)
	}
	defer func() {
		_ = syscall.Flock(int(lockFile.Fd()), syscall.LOCK_UN)
	}()

	return fn()
}

func (m *AuthManager) needsRefresh(tok Token) bool {
	if strings.TrimSpace(tok.AccessToken) == "" || tok.ExpiresAt.IsZero() {
		return true
	}
	return tok.ExpiresAt.Sub(m.now()) < m.refreshLeadTime
}

// EnsureLoggedIn verifies that auth.json exists and contains valid app credentials and an access token.
func (m *AuthManager) EnsureLoggedIn() error {
	st, err := m.LoadAuthState()
	if err != nil || st.AppID == "" || st.AppSecret == "" || st.Token.AccessToken == "" {
		return errors.New("尚未登录飞书账号，请先执行 `lark-remote-mcp-proxy login`")
	}
	return nil
}

// ValidAccessToken returns a valid user access token, refreshing with double-checked locking if expiring within 300s.
func (m *AuthManager) ValidAccessToken(ctx context.Context) (string, error) {
	st, err := m.LoadAuthState()
	if err != nil {
		return "", fmt.Errorf("load auth (%s): %w (please run `lark-remote-mcp-proxy login`)", m.AuthPath(), err)
	}
	if !m.needsRefresh(st.Token) {
		return st.Token.AccessToken, nil
	}
	return m.refreshToken(ctx, st.Token.AccessToken, false)
}

// ForceRefreshAccessToken acquires both in-process and cross-process locks and refreshes the token after double-checking.
func (m *AuthManager) ForceRefreshAccessToken(ctx context.Context, failedAccessToken string) (string, error) {
	return m.refreshToken(ctx, failedAccessToken, true)
}

func (m *AuthManager) refreshToken(ctx context.Context, observedAccessToken string, force bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	var resultToken string
	err := m.withFileLock(func() error {
		latest, err := m.LoadAuthState()
		if err != nil {
			return fmt.Errorf("reload auth under lock: %w", err)
		}

		if !force {
			if !m.needsRefresh(latest.Token) {
				if l := m.getLogger(); l != nil {
					l.Infow("token already refreshed by peer", "expires_at", latest.Token.ExpiresAt.Format(time.RFC3339))
				}
				resultToken = latest.Token.AccessToken
				return nil
			}
		} else {
			if latest.Token.AccessToken != "" && latest.Token.AccessToken != observedAccessToken && !m.needsRefresh(latest.Token) {
				if l := m.getLogger(); l != nil {
					l.Infow("token already rotated by peer after 401", "expires_at", latest.Token.ExpiresAt.Format(time.RFC3339))
				}
				resultToken = latest.Token.AccessToken
				return nil
			}
		}

		if latest.Token.RefreshToken == "" {
			return errors.New("refresh_token is empty; please run `lark-remote-mcp-proxy login` again")
		}
		if latest.AppID == "" || latest.AppSecret == "" {
			return errors.New("auth.json is missing app_id or app_secret")
		}

		if l := m.getLogger(); l != nil {
			l.Infow("refreshing user_access_token", "force", force, "prev_expires_at", latest.Token.ExpiresAt.Format(time.RFC3339))
		}

		appToken, err := m.fetchAppAccessToken(ctx, Credentials{
			AppID:     latest.AppID,
			AppSecret: latest.AppSecret,
		})
		if err != nil {
			return fmt.Errorf("fetch app_access_token for refresh: %w", err)
		}

		resp, err := m.requestOIDCToken(ctx, m.oidcRefreshEndpoint, appToken, oidcTokenRequest{
			GrantType:    "refresh_token",
			RefreshToken: latest.Token.RefreshToken,
		})
		if err != nil {
			return fmt.Errorf("refresh access token: %w", err)
		}

		nextRefreshToken := strings.TrimSpace(resp.RefreshToken)
		if nextRefreshToken == "" {
			nextRefreshToken = latest.Token.RefreshToken
		}
		latest.Token = Token{
			AccessToken:  strings.TrimSpace(resp.AccessToken),
			RefreshToken: nextRefreshToken,
			ExpiresAt:    m.now().Add(time.Duration(resp.ExpiresIn) * time.Second).UTC(),
		}
		if err := m.SaveAuthState(latest); err != nil {
			return fmt.Errorf("persist refreshed auth state: %w", err)
		}
		if l := m.getLogger(); l != nil {
			l.Infow("refreshed user_access_token", "expires_at", latest.Token.ExpiresAt.Format(time.RFC3339))
		}
		resultToken = latest.Token.AccessToken
		return nil
	})
	if err != nil {
		return "", err
	}
	return resultToken, nil
}

func (m *AuthManager) fetchAppAccessToken(ctx context.Context, creds Credentials) (string, error) {
	bodyBytes, err := json.Marshal(appAccessTokenRequest{
		AppID:     creds.AppID,
		AppSecret: creds.AppSecret,
	})
	if err != nil {
		return "", fmt.Errorf("marshal app_access_token request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.appTokenEndpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return "", fmt.Errorf("build app_access_token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("send app_access_token request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	rawBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("read app_access_token response: %w", err)
	}

	var parsed appAccessTokenResponse
	if len(bytes.TrimSpace(rawBody)) > 0 {
		if err := json.Unmarshal(rawBody, &parsed); err != nil {
			return "", fmt.Errorf("decode app_access_token response (HTTP %d): %w", resp.StatusCode, err)
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || parsed.Code != 0 {
		detail := firstNonEmpty(parsed.Msg, strings.TrimSpace(string(rawBody)))
		return "", fmt.Errorf("feishu app_access_token error (http=%d code=%d): %s", resp.StatusCode, parsed.Code, detail)
	}
	token := strings.TrimSpace(parsed.AppAccessToken)
	if token == "" {
		return "", errors.New("feishu app_access_token response missing app_access_token")
	}
	return token, nil
}

func (m *AuthManager) requestOIDCToken(ctx context.Context, endpoint, appAccessToken string, payload oidcTokenRequest) (oidcTokenData, error) {
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return oidcTokenData{}, fmt.Errorf("marshal oidc token request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(bodyBytes))
	if err != nil {
		return oidcTokenData{}, fmt.Errorf("build oidc token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer "+appAccessToken)

	resp, err := m.httpClient.Do(req)
	if err != nil {
		return oidcTokenData{}, fmt.Errorf("send oidc token request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	rawBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return oidcTokenData{}, fmt.Errorf("read oidc token response: %w", err)
	}

	var parsed oidcTokenResponse
	if len(bytes.TrimSpace(rawBody)) > 0 {
		if err := json.Unmarshal(rawBody, &parsed); err != nil {
			return oidcTokenData{}, fmt.Errorf("decode oidc token response (HTTP %d): %w", resp.StatusCode, err)
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 || parsed.Code != 0 {
		detail := firstNonEmpty(parsed.Msg, strings.TrimSpace(string(rawBody)))
		return oidcTokenData{}, fmt.Errorf("feishu oidc error (http=%d code=%d): %s", resp.StatusCode, parsed.Code, detail)
	}
	if strings.TrimSpace(parsed.Data.AccessToken) == "" {
		return oidcTokenData{}, errors.New("feishu oidc response missing data.access_token")
	}
	if parsed.Data.ExpiresIn <= 0 {
		return oidcTokenData{}, fmt.Errorf("feishu oidc response has invalid expires_in=%d", parsed.Data.ExpiresIn)
	}
	return parsed.Data, nil
}

// ParseRedirectURI validates that raw is a local HTTP callback URL (localhost, 127.0.0.1, or ::1).
func ParseRedirectURI(raw string) (parsedRedirectURI, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		trimmed = defaultRedirectURI
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return parsedRedirectURI{}, fmt.Errorf("无效的 --redirect-uri %q: %w", raw, err)
	}
	if u.Scheme != "http" {
		return parsedRedirectURI{}, fmt.Errorf("无效的 --redirect-uri %q：仅支持本地 http 回调地址", raw)
	}
	host := strings.ToLower(u.Hostname())
	var listenHost string
	switch host {
	case "127.0.0.1", "localhost":
		listenHost = "127.0.0.1"
	case "::1":
		listenHost = "::1"
	default:
		return parsedRedirectURI{}, fmt.Errorf("无效的 --redirect-uri %q：主机名必须为 localhost、127.0.0.1 或 ::1", raw)
	}

	portStr := u.Port()
	if portStr == "" {
		return parsedRedirectURI{}, fmt.Errorf("无效的 --redirect-uri %q：请显式指定端口（如 http://localhost:3000/callback）", raw)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return parsedRedirectURI{}, fmt.Errorf("无效的 --redirect-uri %q：端口必须在 1~65535 之间", raw)
	}

	path := u.Path
	if path == "" || path == "/" {
		path = "/callback"
		u.Path = path
		trimmed = u.String()
	}

	return parsedRedirectURI{
		raw:        trimmed,
		listenHost: listenHost,
		port:       port,
		path:       path,
	}, nil
}

// Login runs the local callback OIDC v1 flow, exchanges the authorization code, and writes auth.json.
func (m *AuthManager) Login(ctx context.Context, creds Credentials, redirectURI string) (Token, error) {
	creds.AppID = strings.TrimSpace(creds.AppID)
	creds.AppSecret = strings.TrimSpace(creds.AppSecret)
	if creds.AppID == "" || creds.AppSecret == "" {
		return Token{}, errors.New("app_id and app_secret are required")
	}

	parsedRedirect, err := ParseRedirectURI(redirectURI)
	if err != nil {
		return Token{}, err
	}

	state, err := generateRandomState(32)
	if err != nil {
		return Token{}, fmt.Errorf("generate oauth state: %w", err)
	}

	listenAddr := net.JoinHostPort(parsedRedirect.listenHost, strconv.Itoa(parsedRedirect.port))
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return Token{}, fmt.Errorf("listen on %s: %w", listenAddr, err)
	}
	defer func() {
		_ = ln.Close()
	}()

	authURL, err := m.buildAuthorizeURL(creds.AppID, parsedRedirect.raw, state)
	if err != nil {
		return Token{}, err
	}

	type callbackResult struct {
		code string
		err  error
	}
	resultCh := make(chan callbackResult, 1)
	var deliverOnce sync.Once
	deliver := func(res callbackResult) {
		deliverOnce.Do(func() {
			resultCh <- res
		})
	}

	mux := http.NewServeMux()
	mux.HandleFunc(parsedRedirect.path, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		q := r.URL.Query()
		if errCode := strings.TrimSpace(q.Get("error")); errCode != "" {
			errDesc := strings.TrimSpace(q.Get("error_description"))
			msg := firstNonEmpty(errDesc, errCode)
			http.Error(w, "Authorization failed: "+msg, http.StatusBadRequest)
			deliver(callbackResult{err: fmt.Errorf("authorization rejected: %s", msg)})
			return
		}
		gotState := q.Get("state")
		if len(gotState) != len(state) || subtle.ConstantTimeCompare([]byte(gotState), []byte(state)) != 1 {
			http.Error(w, "invalid oauth state", http.StatusBadRequest)
			return
		}
		code := strings.TrimSpace(q.Get("code"))
		if code == "" {
			http.Error(w, "missing authorization code", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "<!doctype html><html><body><h2>授权成功</h2><p>可以关闭此页面并返回终端。</p></body></html>")
		deliver(callbackResult{code: code})
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	serverErrCh := make(chan error, 1)
	go func() {
		if serveErr := srv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			serverErrCh <- serveErr
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()

	m.logf("正在打开飞书授权页面，请在浏览器中确认授权...")
	m.logf("  回调地址: %s", parsedRedirect.raw)
	m.logf("  授权链接: %s", authURL)
	if m.openBrowserFunc != nil {
		if openErr := m.openBrowserFunc(authURL); openErr != nil {
			m.logf("未能自动打开浏览器（%v），请手动复制上方链接访问。", openErr)
		}
	}

	waitCtx := ctx
	var cancel context.CancelFunc
	if m.loginTimeout > 0 {
		waitCtx, cancel = context.WithTimeout(ctx, m.loginTimeout)
		defer cancel()
	}

	var authCode string
	select {
	case res := <-resultCh:
		if res.err != nil {
			return Token{}, res.err
		}
		authCode = res.code
	case serveErr := <-serverErrCh:
		return Token{}, fmt.Errorf("callback server error: %w", serveErr)
	case <-waitCtx.Done():
		return Token{}, fmt.Errorf("waiting for oauth callback: %w", waitCtx.Err())
	}

	appToken, err := m.fetchAppAccessToken(ctx, creds)
	if err != nil {
		return Token{}, fmt.Errorf("fetch app_access_token: %w", err)
	}

	resp, err := m.requestOIDCToken(ctx, m.oidcAccessEndpoint, appToken, oidcTokenRequest{
		GrantType: "authorization_code",
		Code:      authCode,
	})
	if err != nil {
		return Token{}, fmt.Errorf("exchange authorization code: %w", err)
	}

	tok := Token{
		AccessToken:  strings.TrimSpace(resp.AccessToken),
		RefreshToken: strings.TrimSpace(resp.RefreshToken),
		ExpiresAt:    m.now().Add(time.Duration(resp.ExpiresIn) * time.Second).UTC(),
	}
	if tok.RefreshToken == "" {
		m.logf("警告：飞书未返回 refresh_token，到期后可能需要重新执行 login。")
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.withFileLock(func() error {
		return m.SaveAuthState(AuthState{
			AppID:       creds.AppID,
			AppSecret:   creds.AppSecret,
			RedirectURI: parsedRedirect.raw,
			Token:       tok,
		})
	}); err != nil {
		return Token{}, fmt.Errorf("save auth state: %w", err)
	}
	return tok, nil
}

func (m *AuthManager) buildAuthorizeURL(appID, redirectURI, state string) (string, error) {
	u, err := url.Parse(m.authorizeEndpoint)
	if err != nil {
		return "", fmt.Errorf("parse authorize endpoint: %w", err)
	}
	q := u.Query()
	q.Set("app_id", appID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func generateRandomState(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func openBrowserMacOS(rawURL string) error {
	return exec.Command("open", rawURL).Run()
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}
