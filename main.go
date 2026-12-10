package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"charm.land/bubbles/v2/key"
	"charm.land/huh/v2"
	"charm.land/lipgloss/v2"
	"github.com/spf13/cobra"
	"github.com/zdz1715/appversion"
)

var errUserCanceled = errors.New("user canceled")

type cliApp struct {
	homeDir                 func() (string, error)
	executable              func() (string, error)
	lookPath                func(string) (string, error)
	isInteractive           func() bool
	promptCredentials       func(Credentials) (Credentials, error)
	confirmReuseCredentials func(appID string) (bool, error)
	selectClientsForSetup   func(homeDir string, candidates []ClientCandidate) ([]string, error)
	newAuthManager          func(configDir string) *AuthManager
	newBridge               func(auth *AuthManager) *Bridge
}

func defaultCLIApp() *cliApp {
	return &cliApp{
		homeDir:                 os.UserHomeDir,
		executable:              os.Executable,
		lookPath:                exec.LookPath,
		isInteractive:           isInteractiveTerminal,
		promptCredentials:       promptCredentialsWithHuh,
		confirmReuseCredentials: confirmReuseCredentialsWithHuh,
		selectClientsForSetup:   selectClientsForSetupWithHuh,
		newAuthManager:          NewAuthManager,
		newBridge:               NewBridge,
	}
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app := defaultCLIApp()
	cmd := newRootCmd(app)
	cmd.SetIn(os.Stdin)
	cmd.SetOut(os.Stdout)
	cmd.SetErr(os.Stderr)

	if err := cmd.ExecuteContext(ctx); err != nil {
		ui := newCLIUI(app.isInteractive())
		if errors.Is(err, errUserCanceled) || errors.Is(err, huh.ErrUserAborted) || errors.Is(err, context.Canceled) {
			ui.printCanceled(os.Stderr)
			os.Exit(0)
		}
		ui.printError(os.Stderr, err)
		os.Exit(1)
	}
}

func newRootCmd(app *cliApp) *cobra.Command {
	rootCmd := &cobra.Command{
		Use:           "lark-remote-mcp-proxy",
		Short:         "飞书远程 MCP 本地 stdio 代理",
		Long:          "飞书 / Lark 官方远程 MCP（https://mcp.feishu.cn/mcp）的本地 stdio 代理。\n无子命令运行时启动标准 stdio 代理模式；日常配置依次使用 login、setup。",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			auth, homeDir, err := app.buildAuthManager(cmd)
			if err != nil {
				return err
			}
			bridge := app.newBridge(auth)
			bridge.stderr = cmd.ErrOrStderr()

			logWriter := cmd.ErrOrStderr()
			if fw, fwErr := openProxyLogFile(ConfigDirForHome(homeDir)); fwErr == nil {
				defer func() {
					_ = fw.Close()
				}()
				logWriter = io.MultiWriter(cmd.ErrOrStderr(), fw)
			}
			bridge.logger = newProxyLogger(logWriter)

			if app.isInteractive() {
				ui := newCLIUI(true)
				ui.printStdioInteractiveHint(cmd.ErrOrStderr())
			}
			err = bridge.Run(cmd.Context(), cmd.InOrStdin(), cmd.OutOrStdout())
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		},
	}
	rootCmd.CompletionOptions.DisableDefaultCmd = true

	rootCmd.AddCommand(newLoginCmd(app))
	rootCmd.AddCommand(newSetupCmd(app))
	rootCmd.AddCommand(newVersionCmd())

	return rootCmd
}

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:           "version",
		Short:         "查看当前版本号",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		Run: func(cmd *cobra.Command, _ []string) {
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), appversion.Get().String())
		},
	}
}

func newLoginCmd(app *cliApp) *cobra.Command {
	var (
		appID       string
		appSecret   string
		redirectURI string
	)

	cmd := &cobra.Command{
		Use:           "login",
		Short:         "通过飞书 OIDC 授权登录并保存凭证与 Token",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			redirectChanged := cmd.Flags().Changed("redirect-uri")
			if redirectChanged {
				if _, err := ParseRedirectURI(redirectURI); err != nil {
					return err
				}
			}

			auth, _, err := app.buildAuthManager(cmd)
			if err != nil {
				return err
			}

			creds, resolvedRedirectURI, err := app.resolveLoginInput(auth, appID, appSecret, redirectURI, redirectChanged)
			if err != nil {
				return err
			}

			tok, err := auth.Login(cmd.Context(), creds, resolvedRedirectURI)
			if err != nil {
				return err
			}

			ui := newCLIUI(app.isInteractive())
			ui.printLoginSuccess(
				cmd.OutOrStdout(),
				tok.ExpiresAt.Local().Format("2006-01-02 15:04:05 MST"),
			)
			return nil
		},
	}

	cmd.Flags().StringVar(&appID, "app-id", "", "飞书应用 App ID")
	cmd.Flags().StringVar(&appSecret, "app-secret", "", "飞书应用 App Secret")
	cmd.Flags().StringVar(&redirectURI, "redirect-uri", defaultRedirectURI, "本地 OAuth 回调地址（支持 localhost / 127.0.0.1）")

	return cmd
}

func newSetupCmd(app *cliApp) *cobra.Command {
	cmd := &cobra.Command{
		Use:           "setup",
		Short:         "配置本机 MCP 客户端接入（勾选安装/更新，取消勾选即移除）",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			auth, homeDir, err := app.buildAuthManager(cmd)
			if err != nil {
				return err
			}
			if err := auth.EnsureLoggedIn(); err != nil {
				return err
			}

			ui := newCLIUI(app.isInteractive())
			detected := DetectedClients(homeDir, app.lookPath)
			if len(detected) == 0 {
				ui.printNoDetectedClients(cmd.OutOrStdout())
				return nil
			}

			var selectedClients []string
			if app.isInteractive() {
				selector := app.selectClientsForSetup
				if selector == nil {
					selector = selectClientsForSetupWithHuh
				}
				selectedClients, err = selector(homeDir, detected)
				if err != nil {
					return normalizeAbortErr(err)
				}
			} else {
				for _, c := range detected {
					selectedClients = append(selectedClients, c.Client)
				}
			}

			execPath, err := app.executable()
			if err != nil {
				return fmt.Errorf("获取当前可执行文件路径失败: %w", err)
			}
			command := resolveClientCommand(execPath, app.lookPath)

			res, err := SyncClients(SyncOptions{
				HomeDir:    homeDir,
				Executable: command,
				Candidates: detected,
				Selected:   selectedClients,
			})
			if err != nil {
				return err
			}

			ui.printSetupResult(cmd.OutOrStdout(), homeDir, res)
			return nil
		},
	}
	return cmd
}

func (app *cliApp) buildAuthManager(cmd *cobra.Command) (*AuthManager, string, error) {
	homeDir, err := app.homeDir()
	if err != nil {
		return nil, "", fmt.Errorf("获取用户主目录失败: %w", err)
	}
	auth := app.newAuthManager(ConfigDirForHome(homeDir))
	auth.logWriter = cmd.ErrOrStderr()
	return auth, homeDir, nil
}

func (app *cliApp) resolveLoginInput(auth *AuthManager, flagAppID, flagAppSecret, flagRedirectURI string, redirectChanged bool) (Credentials, string, error) {
	flagAppID = strings.TrimSpace(flagAppID)
	flagAppSecret = strings.TrimSpace(flagAppSecret)
	resolvedRedirect := strings.TrimSpace(flagRedirectURI)
	if resolvedRedirect == "" {
		resolvedRedirect = defaultRedirectURI
	}

	var existing AuthState
	if loaded, err := auth.LoadAuthState(); err == nil {
		existing = loaded
	} else if !errors.Is(err, os.ErrNotExist) {
		return Credentials{}, "", fmt.Errorf("读取已有凭证失败 (%s): %w", auth.AuthPath(), err)
	}

	// Reuse previously saved redirect_uri when user did not explicitly override --redirect-uri.
	if !redirectChanged && existing.RedirectURI != "" {
		resolvedRedirect = existing.RedirectURI
	}

	creds := Credentials{
		AppID:     flagAppID,
		AppSecret: flagAppSecret,
	}

	// When interactive login has existing saved credentials and no explicit flags, ask whether to reuse (default) or reset.
	if flagAppID == "" && flagAppSecret == "" && existing.AppID != "" && existing.AppSecret != "" && app.isInteractive() {
		confirmFn := app.confirmReuseCredentials
		if confirmFn == nil {
			confirmFn = confirmReuseCredentialsWithHuh
		}
		reuse, err := confirmFn(existing.AppID)
		if err != nil {
			return Credentials{}, "", normalizeAbortErr(err)
		}
		if reuse {
			return Credentials{AppID: existing.AppID, AppSecret: existing.AppSecret}, resolvedRedirect, nil
		}
		existing = AuthState{}
		if !redirectChanged {
			resolvedRedirect = defaultRedirectURI
		}
	}

	if creds.AppID == "" {
		creds.AppID = existing.AppID
	}
	// Do not silently pair an old app_secret with a different explicit --app-id.
	if creds.AppSecret == "" && (flagAppID == "" || existing.AppID == "" || flagAppID == existing.AppID) {
		creds.AppSecret = existing.AppSecret
	}

	if creds.AppID == "" || creds.AppSecret == "" {
		if !app.isInteractive() {
			return Credentials{}, "", errors.New("缺少 --app-id 或 --app-secret，当前为非交互式终端，请通过命令行参数传入")
		}
		prompted, err := app.promptCredentials(creds)
		if err != nil {
			return Credentials{}, "", normalizeAbortErr(err)
		}
		creds.AppID = strings.TrimSpace(prompted.AppID)
		creds.AppSecret = strings.TrimSpace(prompted.AppSecret)
		if creds.AppID == "" || creds.AppSecret == "" {
			return Credentials{}, "", errors.New("App ID 和 App Secret 均不能为空")
		}
	}

	return creds, resolvedRedirect, nil
}

func normalizeAbortErr(err error) error {
	if errors.Is(err, huh.ErrUserAborted) {
		return errUserCanceled
	}
	return err
}

func resolveClientCommand(execPath string, lookPath func(string) (string, error)) string {
	if lookPath != nil {
		if resolved, err := lookPath(mcpServerName); err == nil && strings.TrimSpace(resolved) != "" {
			return mcpServerName
		}
	}
	return execPath
}

func isInteractiveTerminal() bool {
	inInfo, err := os.Stdin.Stat()
	if err != nil || (inInfo.Mode()&os.ModeCharDevice) == 0 {
		return false
	}
	outInfo, err := os.Stdout.Stat()
	if err != nil || (outInfo.Mode()&os.ModeCharDevice) == 0 {
		return false
	}
	return true
}

func shortenHome(homeDir, targetPath string) string {
	if homeDir == "" {
		return targetPath
	}
	cleanHome := filepath.Clean(homeDir)
	cleanTarget := filepath.Clean(targetPath)
	if cleanTarget == cleanHome {
		return "~"
	}
	prefix := cleanHome + string(filepath.Separator)
	if strings.HasPrefix(cleanTarget, prefix) {
		return "~" + string(filepath.Separator) + strings.TrimPrefix(cleanTarget, prefix)
	}
	return targetPath
}

func larkFormTheme() huh.Theme {
	return huh.ThemeFunc(func(isDark bool) *huh.Styles {
		t := huh.ThemeCharm(isDark)
		accent := lipgloss.Color("#3370FF")
		success := lipgloss.Color("#02BA84")
		danger := lipgloss.Color("#EF4444")
		muted := lipgloss.Color("#6B7280")

		t.Focused.Base = t.Focused.Base.BorderForeground(accent)
		t.Focused.Title = t.Focused.Title.Foreground(accent).Bold(true)
		t.Focused.Description = t.Focused.Description.Foreground(muted)
		t.Focused.MultiSelectSelector = lipgloss.NewStyle().Foreground(accent).Bold(true).SetString("› ")
		t.Focused.SelectSelector = lipgloss.NewStyle().Foreground(accent).Bold(true).SetString("› ")
		t.Focused.SelectedOption = t.Focused.SelectedOption.Foreground(success).Bold(true)
		t.Focused.SelectedPrefix = lipgloss.NewStyle().Foreground(success).Bold(true).SetString("✓ ")
		t.Focused.UnselectedPrefix = lipgloss.NewStyle().Foreground(muted).SetString("○ ")
		t.Focused.TextInput.Prompt = lipgloss.NewStyle().Foreground(accent).Bold(true)
		t.Focused.TextInput.Cursor = lipgloss.NewStyle().Foreground(accent)
		t.Focused.ErrorIndicator = lipgloss.NewStyle().Foreground(danger).SetString(" ✗")
		t.Focused.ErrorMessage = lipgloss.NewStyle().Foreground(danger)
		t.Group.Title = t.Focused.Title
		t.Group.Description = t.Focused.Description
		return t
	})
}

func larkKeyMap() *huh.KeyMap {
	km := huh.NewDefaultKeyMap()
	km.Quit = key.NewBinding(key.WithKeys("ctrl+c", "esc"), key.WithHelp("esc/ctrl+c", "取消"))
	return km
}

func confirmReuseCredentialsWithHuh(appID string) (bool, error) {
	reuse := true
	field := huh.NewSelect[bool]().
		Title("检测到已有飞书应用凭证").
		Description(fmt.Sprintf("当前 App ID: %s（↑/↓ 选择 · 回车 确认 · Esc 退出）", appID)).
		Height(6).
		Options(
			huh.NewOption("复用已有凭证重新授权（默认）", true),
			huh.NewOption("重置并重新输入 App ID / App Secret", false),
		).
		Value(&reuse)

	form := huh.NewForm(huh.NewGroup(field)).
		WithTheme(larkFormTheme()).
		WithKeyMap(larkKeyMap())
	if err := form.Run(); err != nil {
		return false, err
	}
	return reuse, nil
}

func promptCredentialsWithHuh(creds Credentials) (Credentials, error) {
	var fields []huh.Field

	if strings.TrimSpace(creds.AppID) == "" {
		fields = append(fields,
			huh.NewInput().
				Title("飞书 App ID").
				Description("在飞书开放平台「凭证与基础信息」页面查看").
				Placeholder("cli_xxxxxxxxxxxxxxxx").
				Value(&creds.AppID).
				Validate(func(s string) error {
					if strings.TrimSpace(s) == "" {
						return errors.New("App ID 不能为空")
					}
					return nil
				}),
		)
	}

	if strings.TrimSpace(creds.AppSecret) == "" {
		fields = append(fields,
			huh.NewInput().
				Title("飞书 App Secret").
				Description("输入内容将自动隐藏，仅保存在本机 0600 凭证文件中").
				EchoMode(huh.EchoModePassword).
				Value(&creds.AppSecret).
				Validate(func(s string) error {
					if strings.TrimSpace(s) == "" {
						return errors.New("App Secret 不能为空")
					}
					return nil
				}),
		)
	}

	if len(fields) == 0 {
		return creds, nil
	}

	group := huh.NewGroup(fields...).
		Title("配置飞书应用凭证").
		Description("首次登录需填写飞书自建应用凭证，按 Esc 或 Ctrl+C 可取消")

	form := huh.NewForm(group).
		WithTheme(larkFormTheme()).
		WithKeyMap(larkKeyMap())
	if err := form.Run(); err != nil {
		return Credentials{}, err
	}

	creds.AppID = strings.TrimSpace(creds.AppID)
	creds.AppSecret = strings.TrimSpace(creds.AppSecret)
	return creds, nil
}

func selectClientsForSetupWithHuh(homeDir string, candidates []ClientCandidate) ([]string, error) {
	options := make([]huh.Option[string], 0, len(candidates))
	selected := make([]string, 0, len(candidates))

	for _, c := range candidates {
		status := "未安装"
		if c.Installed {
			status = "已安装"
			selected = append(selected, c.Client)
		}
		label := fmt.Sprintf("%-6s  %-34s  [%s]", c.Client, shortenHome(homeDir, c.Path), status)
		options = append(options, huh.NewOption(label, c.Client).Selected(c.Installed))
	}

	field := huh.NewMultiSelect[string]().
		Title("配置 lark-remote-mcp-proxy 客户端接入").
		Description("↑/↓ 移动 · 空格 勾选(安装) / 取消(移除) · 回车 应用 · Esc 退出").
		Filterable(false).
		Height(len(options) + 4).
		Options(options...).
		Value(&selected)

	if err := huh.NewForm(huh.NewGroup(field)).
		WithTheme(larkFormTheme()).
		WithKeyMap(larkKeyMap()).
		Run(); err != nil {
		return nil, err
	}
	return selected, nil
}

// cliUI formats human-readable subcommand output with Lip Gloss when running in an interactive terminal,
// and falls back to clean plain text when non-interactive. It is never used by stdio proxy mode.
type cliUI struct {
	styled bool

	card    lipgloss.Style
	title   lipgloss.Style
	success lipgloss.Style
	info    lipgloss.Style
	warn    lipgloss.Style
	errSt   lipgloss.Style
	label   lipgloss.Style
	accent  lipgloss.Style
	muted   lipgloss.Style
}

func newCLIUI(styled bool) *cliUI {
	return &cliUI{
		styled: styled,
		card: lipgloss.NewStyle().
			Border(lipgloss.RoundedBorder()).
			BorderForeground(lipgloss.Color("#3370FF")).
			Padding(0, 2),
		title:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#3370FF")),
		success: lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#02BA84")),
		info:    lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#3370FF")),
		warn:    lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#F59E0B")),
		errSt:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#EF4444")),
		label:   lipgloss.NewStyle().Foreground(lipgloss.Color("#6B7280")),
		accent:  lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("#3370FF")),
		muted:   lipgloss.NewStyle().Foreground(lipgloss.Color("#6B7280")),
	}
}

func (u *cliUI) render(st lipgloss.Style, text string) string {
	if !u.styled {
		return text
	}
	return st.Render(text)
}

func (u *cliUI) printCard(w io.Writer, lines []string) {
	body := strings.Join(lines, "\n")
	if u.styled {
		_, _ = fmt.Fprintln(w, u.card.Render(body))
		return
	}
	_, _ = fmt.Fprintln(w, body)
}

func (u *cliUI) printLoginSuccess(w io.Writer, expiresAt string) {
	lines := []string{
		u.render(u.success, "✓ 飞书登录授权成功"),
		fmt.Sprintf("%s  %s", u.render(u.label, "有效期至"), expiresAt),
		"",
		fmt.Sprintf("%s %s", u.render(u.muted, "下一步：执行"), u.render(u.accent, "lark-remote-mcp-proxy setup")),
	}
	u.printCard(w, lines)
}

func (u *cliUI) printSetupResult(w io.Writer, homeDir string, res SyncResult) {
	if len(res.Installed) == 0 && len(res.Removed) == 0 {
		_, _ = fmt.Fprintf(w, "%s 未做任何变更。\n", u.render(u.info, "ℹ"))
		return
	}

	var lines []string
	if len(res.Installed) > 0 {
		lines = append(lines, u.render(u.success, fmt.Sprintf("✓ 已安装 / 更新 %s", mcpServerName)))
		for _, c := range res.Installed {
			lines = append(lines, fmt.Sprintf("  %s %-6s  %s", u.render(u.success, "•"), u.render(u.title, c.Client), shortenHome(homeDir, c.Path)))
		}
	}

	if len(res.Removed) > 0 {
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, u.render(u.warn, fmt.Sprintf("✓ 已取消安装 %s", mcpServerName)))
		for _, c := range res.Removed {
			lines = append(lines, fmt.Sprintf("  %s %-6s  %s", u.render(u.warn, "•"), u.render(u.title, c.Client), shortenHome(homeDir, c.Path)))
		}
	}

	lines = append(lines, "", u.render(u.muted, "重启对应客户端即可生效。"))
	u.printCard(w, lines)
}

func (u *cliUI) printNoDetectedClients(w io.Writer) {
	_, _ = fmt.Fprintf(w, "%s 未检测到本机已安装的客户端（支持：%s）。\n",
		u.render(u.info, "ℹ"),
		strings.Join(supportedClientNames(), " / "),
	)
}

func (u *cliUI) printStdioInteractiveHint(w io.Writer) {
	_, _ = fmt.Fprintf(w, "%s 已启动 stdio 代理模式，正在等待 JSON-RPC 输入（按 %s 退出；日常由 MCP 客户端自动拉起）\n",
		u.render(u.info, "ℹ"),
		u.render(u.accent, "Ctrl+C"),
	)
}

func (u *cliUI) printCanceled(w io.Writer) {
	_, _ = fmt.Fprintf(w, "%s 已取消操作。\n", u.render(u.warn, "ℹ"))
}

func (u *cliUI) printError(w io.Writer, err error) {
	_, _ = fmt.Fprintf(w, "%s %v\n", u.render(u.errSt, "✗"), err)
}
