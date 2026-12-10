package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
)

const mcpServerName = "lark-remote-mcp-proxy"

type clientConfigFormat int

const (
	clientFormatJSON clientConfigFormat = iota
	clientFormatTOML
)

// clientSpec declaratively defines a supported MCP client for detection, installation, and removal.
type clientSpec struct {
	Name       string
	Binary     string
	ConfigRel  []string
	DetectDirs [][]string
	Format     clientConfigFormat
	ServerType string
}

// clientSpecs is the registry of supported MCP clients.
// Adding a new client only requires adding an entry here; sorting by Name happens automatically.
var clientSpecs = []clientSpec{
	{
		Name:       "agy",
		Binary:     "agy",
		ConfigRel:  []string{".gemini", "config", "mcp_config.json"},
		DetectDirs: [][]string{{".gemini"}},
		Format:     clientFormatJSON,
	},
	{
		Name:       "claude",
		Binary:     "claude",
		ConfigRel:  []string{".claude.json"},
		DetectDirs: [][]string{{".claude"}},
		Format:     clientFormatJSON,
		ServerType: "stdio",
	},
	{
		Name:       "codex",
		Binary:     "codex",
		ConfigRel:  []string{".codex", "config.toml"},
		DetectDirs: [][]string{{".codex"}},
		Format:     clientFormatTOML,
	},
}

func init() {
	sort.Slice(clientSpecs, func(i, j int) bool {
		return clientSpecs[i].Name < clientSpecs[j].Name
	})
}

func (s clientSpec) configPath(homeDir string) string {
	parts := append([]string{homeDir}, s.ConfigRel...)
	return filepath.Join(parts...)
}

func (s clientSpec) isDetected(homeDir string, hasBin func(string) bool) bool {
	if s.Binary != "" && hasBin(s.Binary) {
		return true
	}
	if pathExists(s.configPath(homeDir)) {
		return true
	}
	for _, rel := range s.DetectDirs {
		if pathExists(filepath.Join(append([]string{homeDir}, rel...)...)) {
			return true
		}
	}
	return false
}

func (s clientSpec) isInstalled(homeDir string) bool {
	cfgPath := s.configPath(homeDir)
	switch s.Format {
	case clientFormatJSON:
		return hasJSONMCPServer(cfgPath, mcpServerName)
	case clientFormatTOML:
		return hasCodexTOMLServer(cfgPath, mcpServerName)
	default:
		return false
	}
}

func (s clientSpec) upsert(cfgPath, executable string, args []string) error {
	switch s.Format {
	case clientFormatJSON:
		return upsertJSONMCPConfig(cfgPath, mcpServerName, s.ServerType, executable, args)
	case clientFormatTOML:
		return upsertCodexTOMLConfig(cfgPath, mcpServerName, executable, args)
	default:
		return fmt.Errorf("unsupported config format for client %q", s.Name)
	}
}

func (s clientSpec) remove(cfgPath string) error {
	switch s.Format {
	case clientFormatJSON:
		return removeJSONMCPConfig(cfgPath, mcpServerName)
	case clientFormatTOML:
		return removeCodexTOMLConfig(cfgPath, mcpServerName)
	default:
		return fmt.Errorf("unsupported config format for client %q", s.Name)
	}
}

func findClientSpec(name string) (clientSpec, bool) {
	for _, spec := range clientSpecs {
		if spec.Name == name {
			return spec, true
		}
	}
	return clientSpec{}, false
}

func supportedClientNames() []string {
	names := make([]string, len(clientSpecs))
	for i, spec := range clientSpecs {
		names[i] = spec.Name
	}
	return names
}

// ClientCandidate describes a supported local MCP client, whether it is detected locally,
// and whether lark-remote-mcp-proxy is already configured in it.
type ClientCandidate struct {
	Client    string
	Path      string
	Detected  bool
	Installed bool
}

// InstalledClient records one client configuration where lark-remote-mcp-proxy was added.
type InstalledClient struct {
	Client string `json:"client"`
	Path   string `json:"path"`
}

// SyncOptions controls declarative syncing of lark-remote-mcp-proxy across detected MCP clients.
type SyncOptions struct {
	HomeDir    string
	Executable string
	Candidates []ClientCandidate
	Selected   []string
}

// SyncResult reports which clients were installed/updated and which were removed.
type SyncResult struct {
	Installed []InstalledClient
	Removed   []InstalledClient
}

func clientConfigPath(homeDir, client string) (string, error) {
	spec, ok := findClientSpec(client)
	if !ok {
		return "", fmt.Errorf("unsupported client %q", client)
	}
	return spec.configPath(homeDir), nil
}

func agyConfigPath(homeDir string) string {
	p, _ := clientConfigPath(homeDir, "agy")
	return p
}

func claudeConfigPath(homeDir string) string {
	p, _ := clientConfigPath(homeDir, "claude")
	return p
}

func codexConfigPath(homeDir string) string {
	p, _ := clientConfigPath(homeDir, "codex")
	return p
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// DetectClients probes local binaries and config directories for all registered clients (sorted by name).
func DetectClients(homeDir string, lookPath func(string) (string, error)) []ClientCandidate {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	hasBin := func(name string) bool {
		p, err := lookPath(name)
		return err == nil && strings.TrimSpace(p) != ""
	}

	candidates := make([]ClientCandidate, 0, len(clientSpecs))
	for _, spec := range clientSpecs {
		candidates = append(candidates, ClientCandidate{
			Client:    spec.Name,
			Path:      spec.configPath(homeDir),
			Detected:  spec.isDetected(homeDir, hasBin),
			Installed: spec.isInstalled(homeDir),
		})
	}
	return candidates
}

// DetectedClients returns only the supported clients that were detected on this machine.
func DetectedClients(homeDir string, lookPath func(string) (string, error)) []ClientCandidate {
	all := DetectClients(homeDir, lookPath)
	out := make([]ClientCandidate, 0, len(all))
	for _, c := range all {
		if c.Detected {
			out = append(out, c)
		}
	}
	return out
}

// SyncClients declaratively applies the user's checked client selection directly against real client configs:
// checked clients are installed/updated with empty args, while previously installed unchecked clients are removed.
// Local auth.json under ~/.config/lark-remote-mcp-proxy/ is never modified or deleted.
func SyncClients(opts SyncOptions) (SyncResult, error) {
	if strings.TrimSpace(opts.HomeDir) == "" {
		return SyncResult{}, errors.New("home directory is required")
	}
	if strings.TrimSpace(opts.Executable) == "" {
		return SyncResult{}, errors.New("executable path is required")
	}

	selectedSet := make(map[string]struct{}, len(opts.Selected))
	for _, raw := range opts.Selected {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		if _, err := clientConfigPath(opts.HomeDir, name); err != nil {
			return SyncResult{}, err
		}
		selectedSet[name] = struct{}{}
	}

	candidateInstalled := make(map[string]bool, len(opts.Candidates))
	for _, c := range opts.Candidates {
		candidateInstalled[c.Client] = c.Installed
	}

	var result SyncResult
	for _, spec := range clientSpecs {
		cfgPath := spec.configPath(opts.HomeDir)

		if _, wantInstalled := selectedSet[spec.Name]; wantInstalled {
			if err := spec.upsert(cfgPath, opts.Executable, []string{}); err != nil {
				return SyncResult{}, fmt.Errorf("update %s config (%s): %w", spec.Name, cfgPath, err)
			}
			result.Installed = append(result.Installed, InstalledClient{Client: spec.Name, Path: cfgPath})
			continue
		}

		if candidateInstalled[spec.Name] || spec.isInstalled(opts.HomeDir) {
			if err := spec.remove(cfgPath); err != nil {
				return SyncResult{}, fmt.Errorf("remove %s config (%s): %w", spec.Name, cfgPath, err)
			}
			result.Removed = append(result.Removed, InstalledClient{Client: spec.Name, Path: cfgPath})
		}
	}

	return result, nil
}

func hasJSONMCPServer(path, serverName string) bool {
	raw, err := os.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return false
	}
	rawServers, ok := root["mcpServers"]
	if !ok || len(bytes.TrimSpace(rawServers)) == 0 {
		return false
	}
	var servers map[string]json.RawMessage
	if err := json.Unmarshal(rawServers, &servers); err != nil {
		return false
	}
	_, exists := servers[serverName]
	return exists
}

func hasCodexTOMLServer(path, serverName string) bool {
	raw, err := os.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(raw)) == 0 {
		return false
	}
	normalized := strings.ReplaceAll(string(raw), "\r\n", "\n")
	for _, line := range strings.Split(normalized, "\n") {
		segs, ok := parseTOMLTableHeader(line)
		if ok && len(segs) == 2 && segs[0] == "mcp_servers" && segs[1] == serverName {
			return true
		}
	}
	return false
}

func upsertJSONMCPConfig(path, serverName, serverType, command string, args []string) error {
	perm := os.FileMode(0o644)
	root := make(map[string]json.RawMessage)

	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm()
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf("read existing config: %w", readErr)
		}
		if len(bytes.TrimSpace(raw)) > 0 {
			if err := json.Unmarshal(raw, &root); err != nil {
				return fmt.Errorf("parse JSON root object: %w", err)
			}
			if root == nil {
				root = make(map[string]json.RawMessage)
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat config: %w", err)
	}

	servers := make(map[string]json.RawMessage)
	if rawServers, ok := root["mcpServers"]; ok && len(bytes.TrimSpace(rawServers)) > 0 && string(bytes.TrimSpace(rawServers)) != "null" {
		if err := json.Unmarshal(rawServers, &servers); err != nil {
			return fmt.Errorf("parse mcpServers object: %w", err)
		}
		if servers == nil {
			servers = make(map[string]json.RawMessage)
		}
	}

	entry := make(map[string]json.RawMessage)
	if rawExisting, ok := servers[serverName]; ok && len(bytes.TrimSpace(rawExisting)) > 0 && string(bytes.TrimSpace(rawExisting)) != "null" {
		var existingObj map[string]json.RawMessage
		if err := json.Unmarshal(rawExisting, &existingObj); err == nil && existingObj != nil {
			entry = existingObj
		}
	}

	// Never persist env or secrets in client config.
	delete(entry, "env")

	cmdRaw, err := json.Marshal(command)
	if err != nil {
		return err
	}
	entry["command"] = cmdRaw

	if args == nil {
		args = []string{}
	}
	argsRaw, err := json.Marshal(args)
	if err != nil {
		return err
	}
	entry["args"] = argsRaw

	if serverType != "" {
		typeRaw, err := json.Marshal(serverType)
		if err != nil {
			return err
		}
		entry["type"] = typeRaw
	}

	entryRaw, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	servers[serverName] = entryRaw

	serversRaw, err := json.Marshal(servers)
	if err != nil {
		return err
	}
	root["mcpServers"] = serversRaw

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create parent dir: %w", err)
	}
	return atomicWriteFile(path, out, perm)
}

func removeJSONMCPConfig(path, serverName string) error {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat config: %w", err)
	}
	perm := info.Mode().Perm()

	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read existing config: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}

	var root map[string]json.RawMessage
	if err := json.Unmarshal(raw, &root); err != nil {
		return fmt.Errorf("parse JSON root object: %w", err)
	}
	rawServers, ok := root["mcpServers"]
	if !ok || len(bytes.TrimSpace(rawServers)) == 0 || string(bytes.TrimSpace(rawServers)) == "null" {
		return nil
	}

	var servers map[string]json.RawMessage
	if err := json.Unmarshal(rawServers, &servers); err != nil {
		return fmt.Errorf("parse mcpServers object: %w", err)
	}
	if _, exists := servers[serverName]; !exists {
		return nil
	}

	delete(servers, serverName)
	serversRaw, err := json.Marshal(servers)
	if err != nil {
		return err
	}
	root["mcpServers"] = serversRaw

	out, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	return atomicWriteFile(path, out, perm)
}

func upsertCodexTOMLConfig(path, serverName, command string, args []string) error {
	perm := os.FileMode(0o644)
	var existing string

	if info, err := os.Stat(path); err == nil {
		perm = info.Mode().Perm()
		raw, readErr := os.ReadFile(path)
		if readErr != nil {
			return fmt.Errorf("read existing config: %w", readErr)
		}
		existing = string(raw)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("stat config: %w", err)
	}

	updated := updateCodexTOMLContent(existing, serverName, command, args)

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create parent dir: %w", err)
	}
	return atomicWriteFile(path, []byte(updated), perm)
}

func removeCodexTOMLConfig(path, serverName string) error {
	info, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat config: %w", err)
	}
	perm := info.Mode().Perm()

	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read existing config: %w", err)
	}
	updated, changed := removeCodexTOMLContent(string(raw), serverName)
	if !changed {
		return nil
	}
	return atomicWriteFile(path, []byte(updated), perm)
}

func removeCodexTOMLContent(content, serverName string) (string, bool) {
	if strings.TrimSpace(content) == "" {
		return content, false
	}
	eol := "\n"
	if strings.Contains(content, "\r\n") {
		eol = "\r\n"
	}
	normalized := strings.ReplaceAll(content, "\r\n", "\n")
	rawLines := strings.Split(strings.TrimSuffix(normalized, "\n"), "\n")

	sectionStart := -1
	sectionEnd := len(rawLines)
	for i, line := range rawLines {
		if sectionStart != -1 {
			if isAnyTOMLTableHeader(line) {
				sectionEnd = i
				break
			}
			continue
		}
		segs, isHeader := parseTOMLTableHeader(line)
		if isHeader && len(segs) == 2 && segs[0] == "mcp_servers" && segs[1] == serverName {
			sectionStart = i
		}
	}
	if sectionStart == -1 {
		return content, false
	}

	before := append([]string(nil), rawLines[:sectionStart]...)
	after := append([]string(nil), rawLines[sectionEnd:]...)

	// Trim excess blank lines around the removed section to keep formatting clean.
	for len(before) > 0 && strings.TrimSpace(before[len(before)-1]) == "" && len(after) == 0 {
		before = before[:len(before)-1]
	}
	for len(before) == 0 && len(after) > 0 && strings.TrimSpace(after[0]) == "" {
		after = after[1:]
	}
	for len(before) > 1 &&
		strings.TrimSpace(before[len(before)-1]) == "" &&
		strings.TrimSpace(before[len(before)-2]) == "" {
		before = before[:len(before)-1]
	}

	out := make([]string, 0, len(before)+len(after))
	out = append(out, before...)
	out = append(out, after...)
	if len(out) == 0 {
		return "", true
	}
	return strings.Join(out, eol) + eol, true
}

func updateCodexTOMLContent(content, serverName, command string, args []string) string {
	eol := "\n"
	if strings.Contains(content, "\r\n") {
		eol = "\r\n"
	}
	normalized := strings.ReplaceAll(content, "\r\n", "\n")

	headerLine := fmt.Sprintf("[mcp_servers.%s]", serverName)
	cmdLine := fmt.Sprintf("command = %s", formatTOMLString(command))
	argsLine := fmt.Sprintf("args = %s", formatTOMLStringArray(args))

	if strings.TrimSpace(normalized) == "" {
		return strings.Join([]string{headerLine, cmdLine, argsLine}, eol) + eol
	}

	rawLines := strings.Split(strings.TrimSuffix(normalized, "\n"), "\n")

	sectionStart := -1
	sectionEnd := len(rawLines)
	for i, line := range rawLines {
		if sectionStart != -1 {
			if isAnyTOMLTableHeader(line) {
				sectionEnd = i
				break
			}
			continue
		}
		segs, isHeader := parseTOMLTableHeader(line)
		if isHeader && len(segs) == 2 && segs[0] == "mcp_servers" && segs[1] == serverName {
			sectionStart = i
		}
	}

	if sectionStart == -1 {
		out := append([]string{}, rawLines...)
		if len(out) > 0 && strings.TrimSpace(out[len(out)-1]) != "" {
			out = append(out, "")
		}
		out = append(out, headerLine, cmdLine, argsLine)
		return strings.Join(out, eol) + eol
	}

	// Update existing section in place while preserving comments, blank lines, and other keys.
	var body []string
	foundCmd := false
	foundArgs := false

	for i := sectionStart + 1; i < sectionEnd; i++ {
		line := rawLines[i]
		key, valPart, ok := parseTOMLKeyValue(line)
		if !ok {
			body = append(body, line)
			continue
		}
		endIdx := consumeTOMLValueEnd(rawLines, i, sectionEnd, valPart)
		switch key {
		case "command":
			if !foundCmd {
				body = append(body, cmdLine)
				foundCmd = true
			}
			i = endIdx
		case "args":
			if !foundArgs {
				body = append(body, argsLine)
				foundArgs = true
			}
			i = endIdx
		case "env":
			// Never persist env in client config.
			i = endIdx
		default:
			body = append(body, rawLines[i:endIdx+1]...)
			i = endIdx
		}
	}

	// Insert missing command/args before trailing blank lines of the section.
	insertAt := len(body)
	for insertAt > 0 && strings.TrimSpace(body[insertAt-1]) == "" {
		insertAt--
	}
	var toInsert []string
	if !foundCmd {
		toInsert = append(toInsert, cmdLine)
	}
	if !foundArgs {
		toInsert = append(toInsert, argsLine)
	}
	if len(toInsert) > 0 {
		newBody := make([]string, 0, len(body)+len(toInsert))
		newBody = append(newBody, body[:insertAt]...)
		newBody = append(newBody, toInsert...)
		newBody = append(newBody, body[insertAt:]...)
		body = newBody
	}

	// Preserve any inline comment on the matched table header while normalizing the header key.
	matchedHeader := headerLine
	if comment := extractHeaderTrailingComment(rawLines[sectionStart]); comment != "" {
		matchedHeader = headerLine + " " + comment
	}

	out := make([]string, 0, len(rawLines)+2)
	out = append(out, rawLines[:sectionStart]...)
	out = append(out, matchedHeader)
	out = append(out, body...)
	out = append(out, rawLines[sectionEnd:]...)
	return strings.Join(out, eol) + eol
}

func isAnyTOMLTableHeader(line string) bool {
	trimmed := strings.TrimSpace(line)
	if strings.HasPrefix(trimmed, "[[") {
		idx := strings.Index(trimmed[2:], "]]")
		if idx == -1 {
			return false
		}
		trailing := strings.TrimSpace(trimmed[2+idx+2:])
		return trailing == "" || strings.HasPrefix(trailing, "#")
	}
	_, ok := parseTOMLTableHeader(line)
	return ok
}

func parseTOMLTableHeader(line string) ([]string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "[") || strings.HasPrefix(trimmed, "[[") {
		return nil, false
	}

	inDouble := false
	inSingle := false
	escaped := false
	closeIdx := -1
	for i := 1; i < len(trimmed); i++ {
		ch := trimmed[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ']':
			closeIdx = i
		}
		if closeIdx != -1 {
			break
		}
	}
	if closeIdx == -1 {
		return nil, false
	}
	trailing := strings.TrimSpace(trimmed[closeIdx+1:])
	if trailing != "" && !strings.HasPrefix(trailing, "#") {
		return nil, false
	}

	inner := strings.TrimSpace(trimmed[1:closeIdx])
	if inner == "" {
		return nil, false
	}
	segs, ok := splitTOMLKeyPath(inner)
	if !ok {
		return nil, false
	}
	return segs, true
}

func extractHeaderTrailingComment(line string) string {
	trimmed := strings.TrimSpace(line)
	inDouble := false
	inSingle := false
	escaped := false
	for i := 1; i < len(trimmed); i++ {
		ch := trimmed[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case ']':
			return strings.TrimSpace(trimmed[i+1:])
		}
	}
	return ""
}

func splitTOMLKeyPath(path string) ([]string, bool) {
	var segs []string
	var cur strings.Builder
	inDouble := false
	inSingle := false
	escaped := false

	flush := func() bool {
		raw := strings.TrimSpace(cur.String())
		cur.Reset()
		if raw == "" {
			return false
		}
		seg, ok := unquoteTOMLKey(raw)
		if !ok {
			return false
		}
		segs = append(segs, seg)
		return true
	}

	for i := 0; i < len(path); i++ {
		ch := path[i]
		if inDouble {
			cur.WriteByte(ch)
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			cur.WriteByte(ch)
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
			cur.WriteByte(ch)
		case '\'':
			inSingle = true
			cur.WriteByte(ch)
		case '.':
			if !flush() {
				return nil, false
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if inDouble || inSingle {
		return nil, false
	}
	if !flush() {
		return nil, false
	}
	return segs, true
}

func unquoteTOMLKey(raw string) (string, bool) {
	if len(raw) >= 2 && raw[0] == '"' && raw[len(raw)-1] == '"' {
		var s string
		if err := json.Unmarshal([]byte(raw), &s); err != nil {
			return "", false
		}
		return s, true
	}
	if len(raw) >= 2 && raw[0] == '\'' && raw[len(raw)-1] == '\'' {
		return raw[1 : len(raw)-1], true
	}
	return raw, true
}

func parseTOMLKeyValue(line string) (string, string, bool) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "[") {
		return "", "", false
	}

	inDouble := false
	inSingle := false
	escaped := false
	eqIdx := -1
	for i := 0; i < len(trimmed); i++ {
		ch := trimmed[i]
		if inDouble {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
				continue
			}
			if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			inDouble = true
		case '\'':
			inSingle = true
		case '=':
			eqIdx = i
		}
		if eqIdx != -1 {
			break
		}
	}
	if eqIdx <= 0 {
		return "", "", false
	}
	rawKey := strings.TrimSpace(trimmed[:eqIdx])
	key, ok := unquoteTOMLKey(rawKey)
	if !ok || key == "" {
		return "", "", false
	}
	return key, strings.TrimSpace(trimmed[eqIdx+1:]), true
}

func consumeTOMLValueEnd(lines []string, startIdx, sectionEnd int, firstValuePart string) int {
	bracketDepth := 0
	braceDepth := 0

	scanFragment := func(frag string) {
		inDouble := false
		inSingle := false
		escaped := false
		for i := 0; i < len(frag); i++ {
			ch := frag[i]
			if inDouble {
				if escaped {
					escaped = false
					continue
				}
				if ch == '\\' {
					escaped = true
					continue
				}
				if ch == '"' {
					inDouble = false
				}
				continue
			}
			if inSingle {
				if ch == '\'' {
					inSingle = false
				}
				continue
			}
			switch ch {
			case '#':
				return
			case '"':
				inDouble = true
			case '\'':
				inSingle = true
			case '[':
				bracketDepth++
			case ']':
				if bracketDepth > 0 {
					bracketDepth--
				}
			case '{':
				braceDepth++
			case '}':
				if braceDepth > 0 {
					braceDepth--
				}
			}
		}
	}

	scanFragment(firstValuePart)
	idx := startIdx
	for (bracketDepth > 0 || braceDepth > 0) && idx+1 < sectionEnd {
		idx++
		scanFragment(lines[idx])
	}
	return idx
}

func formatTOMLString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\b':
			b.WriteString(`\b`)
		case '\t':
			b.WriteString(`\t`)
		case '\n':
			b.WriteString(`\n`)
		case '\f':
			b.WriteString(`\f`)
		case '\r':
			b.WriteString(`\r`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\u%04x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('"')
	return b.String()
}

func formatTOMLStringArray(items []string) string {
	if len(items) == 0 {
		return "[]"
	}
	parts := make([]string, len(items))
	for i, item := range items {
		parts[i] = formatTOMLString(item)
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
