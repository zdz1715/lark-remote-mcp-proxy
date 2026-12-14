package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nexuer/log"
)

const (
	defaultMCPEndpoint  = "https://mcp.feishu.cn/mcp"
	builtinAllowedTools = "get-user,search-user,search-doc,fetch-doc,create-doc,update-doc,list-docs,fetch-file,get-comments,add-comments"
	proxyLogFileName    = "proxy.log"

	headerLarkMCPUAT          = "X-Lark-MCP-UAT"
	headerLarkMCPAllowedTools = "X-Lark-MCP-Allowed-Tools"
	headerMCPSessionID        = "Mcp-Session-Id"

	maxLoggedArgsRunes  = 200
	maxLoggedErrorRunes = 300
)

// Bridge forwards line-delimited JSON-RPC 2.0 traffic between stdio and Feishu remote MCP.
type Bridge struct {
	auth         *AuthManager
	mcpEndpoint  string
	allowedTools string
	httpClient   *http.Client
	stderr       io.Writer
	logger       *log.Logger

	logMu        sync.RWMutex
	outMu        sync.Mutex
	baseLogger   *log.Logger
	clientLabel  string
	mcpSessionID string
}

// NewBridge creates a Bridge configured for the Feishu remote MCP endpoint with all built-in official tools.
func NewBridge(auth *AuthManager) *Bridge {
	return &Bridge{
		auth:         auth,
		mcpEndpoint:  defaultMCPEndpoint,
		allowedTools: builtinAllowedTools,
		httpClient: &http.Client{
			Timeout: 120 * time.Second,
		},
		stderr: os.Stderr,
	}
}

func newProxyLogger(w io.Writer) *log.Logger {
	if w == nil {
		w = os.Stderr
	}
	return log.New(
		log.WithWriter(w),
		log.WithHandler(log.NewTextHandler(&log.HandlerOptions{
			LoggerName: mcpServerName,
		})),
	).WithFields(log.Timestamp("ts", time.RFC3339))
}

func openProxyLogFile(configDir string) (*log.FileWriter, error) {
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		return nil, err
	}
	return &log.FileWriter{
		Filename:   filepath.Join(configDir, proxyLogFileName),
		MaxSize:    5 << 20, // 5 MiB
		MaxBackups: 3,
		MaxAge:     7,
	}, nil
}

func detectParentProcessName(ppid int) string {
	if ppid <= 0 || runtime.GOOS == "windows" {
		return ""
	}
	if runtime.GOOS == "linux" {
		if data, err := os.ReadFile(fmt.Sprintf("/proc/%d/comm", ppid)); err == nil {
			if name := strings.TrimSpace(string(data)); name != "" {
				return filepath.Base(name)
			}
		}
	}
	out, err := exec.Command("ps", "-o", "comm=", "-p", strconv.Itoa(ppid)).Output()
	if err != nil {
		return ""
	}
	name := strings.TrimSpace(string(out))
	if name == "" {
		return ""
	}
	return filepath.Base(name)
}

func (b *Bridge) initLogger() {
	b.logMu.Lock()
	defer b.logMu.Unlock()

	root := b.logger
	if root == nil {
		root = newProxyLogger(b.stderr)
	}
	pid := os.Getpid()
	ppid := os.Getppid()
	fields := []any{"pid", pid, "ppid", ppid}
	if parent := detectParentProcessName(ppid); parent != "" {
		fields = append(fields, "parent", parent)
	}
	b.baseLogger = root.With(fields...)
	b.logger = b.baseLogger
	if b.auth != nil {
		b.auth.SetLogger(b.logger)
	}
}

func (b *Bridge) updateSessionContext(clientLabel, mcpSessionID string) (clientChanged bool) {
	b.logMu.Lock()
	defer b.logMu.Unlock()

	changed := false
	if clientLabel != "" && clientLabel != b.clientLabel {
		b.clientLabel = clientLabel
		clientChanged = true
		changed = true
	}
	if mcpSessionID != "" && mcpSessionID != b.mcpSessionID {
		b.mcpSessionID = mcpSessionID
		changed = true
	}
	if !changed || b.baseLogger == nil {
		return clientChanged
	}

	var kvs []any
	if b.clientLabel != "" {
		kvs = append(kvs, "client", b.clientLabel)
	}
	if b.mcpSessionID != "" {
		kvs = append(kvs, "mcp_session", b.mcpSessionID)
	}
	if len(kvs) == 0 {
		b.logger = b.baseLogger
	} else {
		b.logger = b.baseLogger.With(kvs...)
	}
	if b.auth != nil {
		b.auth.SetLogger(b.logger)
	}
	return clientChanged
}

func (b *Bridge) activeLogger() *log.Logger {
	b.logMu.RLock()
	l := b.logger
	b.logMu.RUnlock()
	if l != nil {
		return l
	}
	b.initLogger()
	b.logMu.RLock()
	l = b.logger
	b.logMu.RUnlock()
	return l
}

// Run reads JSON-RPC messages line-by-line from in, forwards them to remote MCP, and writes responses to out.
func (b *Bridge) Run(ctx context.Context, in io.Reader, out io.Writer) error {
	if err := b.auth.EnsureLoggedIn(); err != nil {
		return err
	}

	b.initLogger()
	b.activeLogger().Infow("stdio bridge started", "endpoint", b.mcpEndpoint, "allowed_tools", b.allowedTools)
	defer func() {
		b.activeLogger().Info("stdio bridge stopped")
	}()

	type readResult struct {
		line []byte
		err  error
	}
	lineCh := make(chan readResult)
	go func() {
		reader := bufio.NewReaderSize(in, 64*1024)
		for {
			line, readErr := reader.ReadBytes('\n')
			select {
			case lineCh <- readResult{line: line, err: readErr}:
			case <-ctx.Done():
				return
			}
			if readErr != nil {
				return
			}
		}
	}()

	var wg sync.WaitGroup
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case res := <-lineCh:
			if len(res.line) > 0 {
				trimmed := bytes.TrimSpace(res.line)
				if len(trimmed) > 0 {
					msg := append([]byte(nil), trimmed...)
					meta := inspectJSONRPC(msg)
					if meta.method == "initialize" {
						// Handle initialize synchronously so client identity is attached before subsequent requests.
						if err := b.handleMessage(ctx, msg, meta, out); err != nil {
							b.activeLogger().Errorw("handle message failed", log.Err(err))
						}
					} else {
						wg.Add(1)
						go func(payload []byte, m jsonRPCMeta) {
							defer wg.Done()
							if err := b.handleMessage(ctx, payload, m, out); err != nil {
								b.activeLogger().Errorw("handle message failed", log.Err(err))
							}
						}(msg, meta)
					}
				}
			}
			if res.err != nil {
				if errors.Is(res.err, io.EOF) {
					wg.Wait()
					return nil
				}
				wg.Wait()
				return fmt.Errorf("read stdin: %w", res.err)
			}
		}
	}
}

type jsonRPCMeta struct {
	isObject      bool
	hasID         bool
	idRaw         json.RawMessage
	method        string
	toolName      string
	argsSummary   string
	clientName    string
	clientVersion string
}

func (b *Bridge) handleMessage(ctx context.Context, payload []byte, meta jsonRPCMeta, out io.Writer) error {
	isNotification := meta.isObject && !meta.hasID

	if meta.method == "initialize" && meta.clientName != "" {
		label := meta.clientName
		if meta.clientVersion != "" {
			label += "@" + meta.clientVersion
		}
		if b.updateSessionContext(label, "") {
			b.activeLogger().Infow("mcp client connected", "client_name", meta.clientName, "client_version", meta.clientVersion)
		}
	}

	baseFields := make([]any, 0, 12)
	if meta.method != "" {
		baseFields = append(baseFields, "method", meta.method)
	}
	if meta.toolName != "" {
		baseFields = append(baseFields, "tool", meta.toolName)
	}
	if meta.hasID {
		baseFields = append(baseFields, "id", strings.TrimSpace(string(meta.idRaw)))
	}
	if meta.argsSummary != "" {
		baseFields = append(baseFields, "args", meta.argsSummary)
	}

	recvFields := append(append([]any(nil), baseFields...), "req_bytes", len(payload))
	if isNotification {
		b.activeLogger().Infow("mcp notification received", recvFields...)
	} else {
		b.activeLogger().Infow("mcp request received", recvFields...)
	}

	started := time.Now()
	respStatus, respContentType, respSessionID, respBody, err := b.forwardWithAuth(ctx, payload)
	costMS := time.Since(started).Milliseconds()

	if respSessionID != "" {
		b.updateSessionContext("", respSessionID)
	}

	doneFields := append(append([]any(nil), baseFields...), "cost_ms", costMS)
	if err != nil {
		b.activeLogger().Errorw("forward request failed", append(doneFields, log.Err(err))...)
		if meta.hasID {
			return b.writeErrorLocked(out, meta.idRaw, -32000, err.Error())
		}
		return nil
	}

	trimmedResp := bytes.TrimSpace(respBody)
	doneFields = append(doneFields, "status", respStatus, "resp_bytes", len(trimmedResp))
	if respContentType != "" {
		doneFields = append(doneFields, "content_type", respContentType)
	}

	if len(trimmedResp) == 0 {
		if isNotification {
			b.activeLogger().Infow("mcp notification completed", doneFields...)
			// Suppress empty line on stdout for JSON-RPC Notifications with empty remote response.
			return nil
		}
		if respStatus < 200 || respStatus >= 300 {
			msg := fmt.Sprintf("remote MCP returned HTTP %d with empty body", respStatus)
			b.activeLogger().Warnw(msg, doneFields...)
			if meta.hasID {
				return b.writeErrorLocked(out, meta.idRaw, -32000, msg)
			}
			return nil
		}
		b.activeLogger().Warnw("remote MCP returned empty body for non-notification request", doneFields...)
		return nil
	}

	if strings.Contains(strings.ToLower(respContentType), "text/event-stream") {
		events := extractSSEPayloads(trimmedResp)
		if len(events) == 0 {
			if isNotification {
				b.activeLogger().Infow("mcp notification completed", doneFields...)
				return nil
			}
			if respStatus >= 400 && meta.hasID {
				b.activeLogger().Warnw("remote MCP SSE error without payload", doneFields...)
				return b.writeErrorLocked(out, meta.idRaw, -32000, fmt.Sprintf("remote MCP returned HTTP %d", respStatus))
			}
			return nil
		}
		b.activeLogger().Infow("mcp request completed", append(doneFields, "sse_events", len(events))...)
		for _, ev := range events {
			if err := b.writeJSONLineLocked(out, ev); err != nil {
				return err
			}
		}
		return nil
	}

	if respStatus >= 400 && !isJSONRPCMessage(trimmedResp) {
		msg := fmt.Sprintf("remote MCP HTTP %d: %s", respStatus, truncateRunes(string(trimmedResp), maxLoggedErrorRunes))
		b.activeLogger().Warnw("remote MCP non-JSON-RPC error", append(doneFields, "body", truncateRunes(string(trimmedResp), maxLoggedErrorRunes))...)
		if meta.hasID {
			return b.writeErrorLocked(out, meta.idRaw, -32000, msg)
		}
		return nil
	}

	if errSummary := extractResponseError(trimmedResp); errSummary != "" {
		b.activeLogger().Warnw("mcp response contains error", append(doneFields, "mcp_error", errSummary)...)
	} else {
		b.activeLogger().Infow("mcp request completed", doneFields...)
	}
	return b.writeJSONLineLocked(out, trimmedResp)
}

func (b *Bridge) writeJSONLineLocked(out io.Writer, payload []byte) error {
	b.outMu.Lock()
	defer b.outMu.Unlock()
	return writeJSONLine(out, payload)
}

func (b *Bridge) writeErrorLocked(out io.Writer, idRaw json.RawMessage, code int, message string) error {
	b.outMu.Lock()
	defer b.outMu.Unlock()
	return writeJSONRPCError(out, idRaw, code, message)
}

func (b *Bridge) forwardWithAuth(ctx context.Context, payload []byte) (int, string, string, []byte, error) {
	accessToken, err := b.auth.ValidAccessToken(ctx)
	if err != nil {
		return 0, "", "", nil, err
	}

	status, contentType, sessionID, body, err := b.postMCP(ctx, accessToken, payload)
	if err != nil {
		return 0, "", "", nil, err
	}
	if status != http.StatusUnauthorized {
		return status, contentType, sessionID, body, nil
	}

	b.activeLogger().Warn("remote MCP returned HTTP 401; forcing locked token refresh and retrying once")
	refreshedToken, refreshErr := b.auth.ForceRefreshAccessToken(ctx, accessToken)
	if refreshErr != nil {
		return 0, "", "", nil, fmt.Errorf("refresh token after 401: %w", refreshErr)
	}
	return b.postMCP(ctx, refreshedToken, payload)
}

func (b *Bridge) postMCP(ctx context.Context, accessToken string, payload []byte) (int, string, string, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.mcpEndpoint, bytes.NewReader(payload))
	if err != nil {
		return 0, "", "", nil, fmt.Errorf("create MCP request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(headerLarkMCPUAT, accessToken)
	req.Header.Set(headerLarkMCPAllowedTools, b.allowedTools)

	resp, err := b.httpClient.Do(req)
	if err != nil {
		return 0, "", "", nil, fmt.Errorf("post to remote MCP: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, resp.Header.Get("Content-Type"), strings.TrimSpace(resp.Header.Get(headerMCPSessionID)), nil, fmt.Errorf("read remote MCP response: %w", err)
	}
	return resp.StatusCode, resp.Header.Get("Content-Type"), strings.TrimSpace(resp.Header.Get(headerMCPSessionID)), body, nil
}

func inspectJSONRPC(payload []byte) jsonRPCMeta {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		return jsonRPCMeta{}
	}
	meta := jsonRPCMeta{isObject: true}
	if idVal, ok := obj["id"]; ok {
		meta.hasID = true
		meta.idRaw = idVal
	}
	if methodRaw, ok := obj["method"]; ok {
		_ = json.Unmarshal(methodRaw, &meta.method)
	}
	if paramsRaw, ok := obj["params"]; ok && len(bytes.TrimSpace(paramsRaw)) > 0 {
		switch meta.method {
		case "initialize":
			var p struct {
				ClientInfo struct {
					Name    string `json:"name"`
					Version string `json:"version"`
				} `json:"clientInfo"`
			}
			if err := json.Unmarshal(paramsRaw, &p); err == nil {
				meta.clientName = strings.TrimSpace(p.ClientInfo.Name)
				meta.clientVersion = strings.TrimSpace(p.ClientInfo.Version)
			}
		case "tools/call":
			var p struct {
				Name      string          `json:"name"`
				Arguments json.RawMessage `json:"arguments"`
			}
			if err := json.Unmarshal(paramsRaw, &p); err == nil {
				meta.toolName = strings.TrimSpace(p.Name)
				if len(bytes.TrimSpace(p.Arguments)) > 0 {
					var compact bytes.Buffer
					if err := json.Compact(&compact, p.Arguments); err == nil {
						meta.argsSummary = truncateRunes(compact.String(), maxLoggedArgsRunes)
					}
				}
			}
		}
	}
	return meta
}

func extractResponseError(payload []byte) string {
	var resp struct {
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
		Result *struct {
			IsError bool `json:"isError"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(payload, &resp); err != nil {
		return ""
	}
	if resp.Error != nil {
		return truncateRunes(fmt.Sprintf("code=%d %s", resp.Error.Code, strings.TrimSpace(resp.Error.Message)), maxLoggedErrorRunes)
	}
	if resp.Result != nil && resp.Result.IsError {
		for _, item := range resp.Result.Content {
			if txt := strings.TrimSpace(item.Text); txt != "" {
				return truncateRunes(strings.ReplaceAll(txt, "\n", " "), maxLoggedErrorRunes)
			}
		}
		return "tool returned isError=true"
	}
	return ""
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	return string(runes[:maxRunes]) + "..."
}

func isJSONRPCMessage(payload []byte) bool {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(payload, &obj); err != nil || obj == nil {
		return false
	}
	_, hasJSONRPC := obj["jsonrpc"]
	return hasJSONRPC
}

func writeJSONLine(out io.Writer, payload []byte) error {
	var compact bytes.Buffer
	if err := json.Compact(&compact, payload); err == nil {
		compact.WriteByte('\n')
		_, err = out.Write(compact.Bytes())
		return err
	}
	line := append(bytes.TrimSpace(payload), '\n')
	_, err := out.Write(line)
	return err
}

func writeJSONRPCError(out io.Writer, idRaw json.RawMessage, code int, message string) error {
	resp := struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Error   struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}{
		JSONRPC: "2.0",
		ID:      idRaw,
	}
	resp.Error.Code = code
	resp.Error.Message = message

	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	_, err = out.Write(data)
	return err
}

func extractSSEPayloads(raw []byte) [][]byte {
	var payloads [][]byte
	var current []string
	flush := func() {
		if len(current) == 0 {
			return
		}
		joined := strings.TrimSpace(strings.Join(current, "\n"))
		current = nil
		if joined != "" {
			payloads = append(payloads, []byte(joined))
		}
	}

	scanner := bufio.NewScanner(bytes.NewReader(raw))
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			flush()
			continue
		}
		if strings.HasPrefix(line, "data:") {
			val := strings.TrimPrefix(line, "data:")
			val = strings.TrimPrefix(val, " ")
			current = append(current, val)
		}
	}
	flush()
	return payloads
}
