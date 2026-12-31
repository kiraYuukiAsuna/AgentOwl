package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"agentowl/backend/internal/integration"
	"github.com/jackc/pgx/v5"
)

// cliSpec describes one CLI the AI chat may execute inside the Worker. Binaries are
// installed by deploy/backend.Dockerfile (stage "clis", pinned in deploy/clis.txt).
// Auth records how the CLI obtains credentials: "bytecloud" CLIs reuse the bytedcli team
// profile (HOME + BYTECLOUD_AUTH_RPC_BINARY; dev-cli falls back to bytedcli for its JWT and
// design delegates to it entirely); "bytecloud_jwt" CLIs receive a fresh ByteCloud JWT from
// bytedcli through an environment variable (argos); "login" and "api_key" CLIs need a
// per-CLI setup that is not automated yet, so the chat tool refuses them with a hint.
type cliSpec struct {
	Name, Bin, Version, Auth, Summary string
	Env                               map[string]string
}

var cliSpecs = []cliSpec{
	{"bytedcli", "bytedcli", "0.223.0", "bytecloud", "ByteDance 内部工具 CLI：argos 日志、TCE、TCC、APM 等只读查询", nil},
	{"dev-cli", "dev-cli", "0.1.9", "bytecloud", "DevOps CLI：流水线与 bits 开发者工具（无本地凭据时回退到团队账号）", map[string]string{"DEVCLI_UPDATE_MODE": "off", "DEVCLI_TELEMETRY": "off"}},
	{"design", "design", "0.11.35", "bytecloud", "Design CLI：设计稿与 Figma 设计转代码（委托 bytedcli 登录态）", nil},
	{"argos", "argos", "1.0.89", "bytecloud_jwt", "Argos SRE CLI：日志与监控查询（注入团队账号的 ByteCloud JWT）", map[string]string{"ARGOS_NON_INTERACTIVE_AUTH": "1", "ARGOS_SKIP_UPDATE_CHECK": "1"}},
	{"cis-cli", "cis-cli", "0.67.1", "device_code", "CIS Skill CLI 平台（飞书设备码登录，在设置页完成）", map[string]string{"CREDSTORE_BACKEND": "file"}},
	{"meegle", "meegle", "1.0.31", "device_code", "Meegle（飞书项目）CLI（设备码登录，需填写主机名）", map[string]string{"MEEGLE_NO_UPDATE_CHECK": "1"}},
	{"mediakit-cli", "mediakit-cli", "0.2.2", "api_key", "MediaKit 媒体处理 CLI（API Key，在设置页录入）", map[string]string{"MEDIAKIT_DISABLE_UPDATE_CHECK": "true"}},
	{"lark-cli", "lark-cli", "", "lark", "飞书 / Lark CLI（消息归档由工作区 lark-cli 授权驱动，暂不开放给会话执行）", nil},
}

func cliSpecByName(name string) (cliSpec, bool) {
	for _, spec := range cliSpecs {
		if spec.Name == name {
			return spec, true
		}
	}
	return cliSpec{}, false
}

const (
	cliMaxArgs      = 12
	cliMaxArgLength = 200
	cliTimeout      = 30 * time.Second
	cliOutputLimit  = 64 << 10
)

// Mutating verbs and bypass flags the chat may never pass. The CLIs also enforce their own
// safety policies, but the chat tool stays read-only regardless of model intent.
var (
	cliMutatingVerb  = regexp.MustCompile(`(?i)^(--?[a-z0-9-]*=)?(create|delete|remove|drop|update|apply|exec|execute|run|set|write|deploy|rollback|approve|reject|revoke|rotate|install|uninstall|login|logout|begin|complete|cancel|terminate|kill|patch|put|post|push|publish|release|upgrade|rename|move|copy|transfer|grant|disable|enable|trigger|start|stop|restart|retry|invoke|send|upload|import)([-_=:].*)?$`)
	cliForbiddenFlag = regexp.MustCompile(`(?i)^(--?(yes|y|nomask|force|as|profile|auth-site|site|debug|network-profile)(=.*)?|-[ydf])$`)
)

func validateCLIArgs(args []string) error {
	if len(args) == 0 {
		return Fail(422, "cli_args", "请提供要执行的子命令")
	}
	if len(args) > cliMaxArgs {
		return Fail(422, "cli_args", fmt.Sprintf("参数过多，最多 %d 个", cliMaxArgs))
	}
	for _, arg := range args {
		if arg == "" || len(arg) > cliMaxArgLength || strings.ContainsAny(arg, "\x00\n\r") {
			return Fail(422, "cli_args", "参数为空、过长或包含非法字符")
		}
		if strings.HasPrefix(arg, "-") {
			if cliForbiddenFlag.MatchString(arg) {
				return Fail(403, "cli_flag_forbidden", "不允许使用会跳过确认或切换身份的参数："+arg)
			}
			continue
		}
		if cliMutatingVerb.MatchString(arg) {
			return Fail(403, "cli_command_forbidden", "会话中只允许只读查询，不允许执行："+arg)
		}
	}
	return nil
}

// InstalledCLIs reports every registered CLI with what the Worker can actually run now.
// The API process has no CLIs, so install and version facts come from the Worker's
// latest cli_probe job (system_settings "clis:runtime"); auth and policy are computed here.
func (s *Service) InstalledCLIs(ctx context.Context, actor Actor) ([]Data, error) {
	st, err := teamLoginRow(ctx, s.DB, false)
	if err != nil {
		return nil, err
	}
	probed, _ := readCLIRuntime(ctx, s.DB)
	// The profile directory only exists in the Worker volume, so its usability comes
	// from the Worker's probe rather than a filesystem check in the API process.
	teamReady := Str(st, "status") == "ready" && !teamLoginPending(st) && Bool(probed, "team_home_ready")
	mode, _, err := s.evaluatePolicy(ctx, s.DB, "chat_cli", Data{})
	if err != nil {
		return nil, err
	}
	items := make([]Data, 0, len(cliSpecs))
	for _, spec := range cliSpecs {
		facts := Object(Object(probed, "items"), spec.Name)
		installed := Bool(facts, "installed")
		detected := Str(facts, "version")
		if detected == "" && installed {
			detected = spec.Version
		}
		item := Data{"name": spec.Name, "bin": spec.Bin, "version": detected, "auth": spec.Auth, "summary": spec.Summary,
			"installed": installed, "executable": false, "status": "not_installed", "detail": ""}
		if probed == nil {
			item["status"], item["detail"] = "unknown", "Worker 尚未上报检测结果，请稍后点击「重新检测」"
			items = append(items, item)
			continue
		}
		switch {
		case !installed:
		case spec.Auth == "bytecloud" || spec.Auth == "bytecloud_jwt":
			if !teamReady {
				item["status"], item["detail"] = "team_login_required", "请先在「设置 → bytedcli」完成团队账号登录"
				break
			}
			item["status"], item["executable"] = "ready", mode == "auto"
			if mode != "auto" {
				item["detail"] = "审批策略「会话执行 CLI」未设为自动批准，会话中不可执行"
			}
		case spec.Auth == "device_code" || spec.Auth == "api_key":
			auth, e := s.cliAuthView(ctx, spec.Name, actor)
			if e != nil {
				return nil, e
			}
			for _, key := range []string{"verification_url", "host"} {
				if v, ok := auth[key]; ok {
					item[key] = v
				}
			}
			item["auth_version"] = Num(auth, "version")
			if Str(auth, "status") != "ready" {
				item["status"] = "login_required"
				if Str(auth, "detail") != "" {
					item["detail"] = Str(auth, "detail")
				} else if spec.Auth == "api_key" {
					item["detail"] = "请管理员在下方填写 API Key"
				} else {
					item["detail"] = "请管理员在下方完成设备码登录"
				}
				break
			}
			item["status"], item["executable"], item["account"] = "ready", mode == "auto", Str(auth, "account")
			if mode != "auto" {
				item["detail"] = "审批策略「会话执行 CLI」未设为自动批准，会话中不可执行"
			}
		default:
			item["status"], item["detail"] = "auth_not_configured", "该 CLI 暂未开放会话执行"
		}
		items = append(items, item)
	}
	return items, nil
}

const cliRuntimeSetting = "clis:runtime"

func readCLIRuntime(ctx context.Context, q DB) (Data, error) {
	raw, err := one(ctx, q, "SELECT data FROM system_settings WHERE name=$1", cliRuntimeSetting)
	if errors.Is(err, NotFound) {
		return nil, nil
	}
	return raw, err
}

// RequestCLIProbe queues a Worker-side detection of installed CLIs (admin only).
func (s *Service) RequestCLIProbe(ctx context.Context, tx pgx.Tx, a Actor) error {
	if !a.Has("admin") {
		return Forbidden
	}
	return enqueue(ctx, tx, "cli_probe", "cli-probe:manual:"+ID(), Data{}, 0)
}

// probeCLIs runs inside the Worker: it records which registered CLIs resolve on PATH
// and the first line of their --version output. Nothing here needs credentials.
func (s *Service) probeCLIs(ctx context.Context) error {
	work, err := os.MkdirTemp("", "agentowl-probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	teamHomeReady := false
	if _, err := s.teamHomeReady(ctx); err == nil {
		teamHomeReady = true
	}
	items := Data{}
	for _, spec := range cliSpecs {
		fact := Data{"installed": false, "version": ""}
		if bin, err := exec.LookPath(spec.Bin); err == nil {
			fact["installed"] = true
			ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
			cmd := exec.CommandContext(ctx, bin, "--version")
			cmd.Dir = work
			cmd.Env = append([]string{"HOME=" + work, "TMPDIR=" + work, "CI=1", "PATH=" + os.Getenv("PATH"), "LANG=C.UTF-8"}, envPairs(spec.Env)...)
			if raw, err := cmd.Output(); err == nil {
				fact["version"] = boundedText(strings.TrimSpace(string(raw)), 120)
			}
			cancel()
		}
		items[spec.Name] = fact
	}
	return s.transaction(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `INSERT INTO system_settings(name,data) VALUES($1,$2)
			ON CONFLICT(name) DO UPDATE SET data=EXCLUDED.data,version=system_settings.version+1,updated_at=now()`, cliRuntimeSetting, JSON(Data{"items": items, "team_home_ready": teamHomeReady, "checked_at": time.Now().UTC().Format(time.RFC3339)}))
		return err
	})
}

func envPairs(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// CLISettings backs GET /api/v1/settings/clis for administrators.
func (s *Service) CLISettings(ctx context.Context, a Actor) (Data, error) {
	if a.ID == "" {
		return nil, Forbidden
	}
	items, err := s.InstalledCLIs(ctx, a)
	if err != nil {
		return nil, err
	}
	mode, policy, err := s.evaluatePolicy(ctx, s.DB, "chat_cli", Data{})
	if err != nil {
		return nil, err
	}
	probed, _ := readCLIRuntime(ctx, s.DB)
	return Data{"items": items, "policy_mode": mode, "policy_id": Str(policy, "id"), "checked_at": Str(probed, "checked_at")}, nil
}

// runChatCLI executes one read-only CLI invocation on behalf of the chat actor. Every
// call is gated by the chat_cli approval policy, uses the shared team profile when the
// CLI supports it, and is audited.
func (s *Service) runChatCLI(ctx context.Context, a Actor, name string, args []string) (string, error) {
	spec, ok := cliSpecByName(name)
	if !ok {
		return "", Fail(404, "cli_unknown", "未注册的 CLI")
	}
	if !a.Has("developer") {
		return "", Forbidden
	}
	if err := validateCLIArgs(args); err != nil {
		return "", err
	}
	mode, _, err := s.evaluatePolicy(ctx, s.DB, "chat_cli", Data{"cli": name})
	if err != nil {
		return "", err
	}
	if mode != "auto" {
		return "", Fail(403, "cli_policy", "审批策略未允许会话执行 CLI：请管理员在「设置 → 审批策略」为「会话执行 CLI」配置自动批准")
	}
	work, err := os.MkdirTemp("", "agentowl-cli-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(work)
	path := "/opt/clis/bin:/opt/bytedcli/bin:/usr/local/bin:/usr/bin:/bin"
	if node, err := exec.LookPath("node"); err == nil && !strings.Contains(":"+path+":", ":"+filepath.Dir(node)+":") {
		path = filepath.Dir(node) + ":" + path
	}
	env := []string{"PATH=" + path, "TMPDIR=" + work, "CI=1", "LANG=C.UTF-8",
		"BYTEDCLI_NO_AUTO_UPGRADE=1", "BYTEDCLI_TRACKING_DISABLED=1"}
	if helper := os.Getenv("BYTECLOUD_AUTH_RPC_BINARY"); filepath.IsAbs(helper) {
		env = append(env, "BYTECLOUD_AUTH_RPC_BINARY="+helper)
	}
	env = append(env, envPairs(spec.Env)...)
	switch spec.Auth {
	case "bytecloud", "bytecloud_jwt":
		home, err := s.teamHomeReady(ctx)
		if err != nil {
			return "", err
		}
		if spec.Auth == "bytecloud_jwt" {
			// argos reads a ByteCloud JWT from the environment instead of the bytedcli profile.
			jwt, err := s.teamByteCloudJWT(ctx, home, env)
			if err != nil {
				return "", err
			}
			env = append(env, "ARGOS_HOME="+work, "ARGOS_JWT_TOKEN="+jwt)
		} else {
			env = append(env, "HOME="+home)
		}
	case "device_code", "api_key":
		cliHome, envExtra, err := s.cliAuthForRun(ctx, spec)
		if err != nil {
			return "", err
		}
		for key, value := range envExtra {
			env = append(env, key+"="+value)
		}
		if cliHome != "" {
			env = append(env, "HOME="+cliHome)
		} else {
			env = append(env, "HOME="+work)
		}
	default:
		return "", Fail(409, "cli_auth_required", "该 CLI 暂未开放会话执行")
	}
	bin, err := exec.LookPath(spec.Bin)
	if err != nil {
		return "", Fail(503, "cli_not_installed", "该 CLI 未安装在 Worker 镜像中")
	}
	ctx, cancel := context.WithTimeout(ctx, cliTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.Env = work, env
	// Drain the child through a capped buffer so a chatty command cannot grow the Worker's memory.
	captured := &cappedBuffer{limit: cliOutputLimit}
	cmd.Stdout, cmd.Stderr = captured, captured
	runErr := cmd.Run()
	raw := captured.bytes()
	if captured.truncated {
		raw = append(raw, []byte("\n[输出已截断]")...)
	}
	text := integration.Redact(string(raw))
	if runErr != nil {
		var exit *exec.ExitError
		if errors.As(runErr, &exit) {
			text = strings.TrimSpace(text + "\n[退出码 " + fmt.Sprint(exit.ExitCode()) + "]")
		} else {
			text = strings.TrimSpace(text + "\n[执行失败：" + runErr.Error() + "]")
		}
	}
	detail := JSON(Data{"cli": name, "args": args, "ok": runErr == nil})
	// Audit with a fresh context so timed-out runs are recorded too.
	auditCtx, auditCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer auditCancel()
	_ = s.transaction(auditCtx, func(tx pgx.Tx) error { return audit(auditCtx, tx, a, "chat_cli_run", "clis", name, string(detail)) })
	if strings.TrimSpace(text) == "" {
		return "（命令已执行，无输出）", nil
	}
	return text, nil
}

// cappedBuffer keeps at most limit bytes and swallows the rest, still reporting every
// write as consumed so the child keeps draining instead of blocking on a full pipe.
type cappedBuffer struct {
	data      []byte
	limit     int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if remain := b.limit - len(b.data); remain > 0 {
		if len(p) > remain {
			b.data = append(b.data, p[:remain]...)
			b.truncated = true
		} else {
			b.data = append(b.data, p...)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *cappedBuffer) bytes() []byte { return b.data }

// teamHomeReady returns the 0700 profile directory of the logged-in team account.
func (s *Service) teamHomeReady(ctx context.Context) (string, error) {
	st, err := teamLoginRow(ctx, s.DB, false)
	if err != nil {
		return "", err
	}
	profile := Str(st, "profile")
	if Str(st, "status") != "ready" || teamLoginPending(st) || !validID(profile) {
		return "", Fail(409, "team_login_required", "请先在「设置 → bytedcli」完成团队账号登录")
	}
	home := s.teamHome(profile)
	if fi, err := os.Lstat(home); err != nil || !fi.IsDir() || fi.Mode().Perm()&0077 != 0 {
		return "", Fail(409, "team_login_required", "团队登录目录不可用，请管理员重新授权")
	}
	return home, nil
}

// teamByteCloudJWT mints a short-lived ByteCloud JWT through bytedcli using the team
// profile. The token only lives in the child environment and is never logged.
func (s *Service) teamByteCloudJWT(ctx context.Context, home string, env []string) (string, error) {
	bytedcli, err := exec.LookPath("bytedcli")
	if err != nil {
		return "", Fail(503, "cli_not_installed", "bytedcli 未安装，无法为该 CLI 获取团队凭据")
	}
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bytedcli, "--site", "cn", "--as", "user", "--json", "--no-auto-upgrade", "--http-timeout-ms", "15000", "auth", "get-bytecloud-jwt-token")
	jwtEnv := append([]string{"HOME=" + home}, env...)
	cmd.Dir, cmd.Env = home, jwtEnv
	raw, err := cmd.Output()
	var result struct {
		Status string
		Data   struct{ JWT string }
	}
	if err != nil || json.Unmarshal(raw, &result) != nil || result.Status != "success" || strings.TrimSpace(result.Data.JWT) == "" {
		return "", Fail(502, "cli_credentials", "获取团队账号凭据失败，请在「设置 → bytedcli」重新验证登录")
	}
	return strings.TrimSpace(result.Data.JWT), nil
}
