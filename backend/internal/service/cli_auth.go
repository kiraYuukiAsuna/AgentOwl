package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
)

// Per-CLI credentials for the chat CLI runtime. Device-code CLIs (cis-cli, meegle) keep
// their login inside a 0700 profile directory under DataDir/cli-profiles that only the
// Worker mounts; the API Key CLI (mediakit-cli) keeps its key Vault-sealed in the state
// row. State lives in system_settings as "cli-auth:<name>" and is mirrored by the
// Worker through cli_auth jobs, following the bytedcli team-login flow.

const (
	cliAuthPrefix       = "cli-auth:"
	cliAuthPendingFor   = 10 * time.Minute
	cliLoginGracePeriod = 15 * time.Minute
)

var (
	cliVerificationURL  = regexp.MustCompile(`https?://[^\s"'<>]+`)
	cliHostPattern      = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9.-]{0,199}$`)
	cliAPIKeyPattern    = regexp.MustCompile(`^[A-Za-z0-9._-]{8,256}$`)
	cliAuthProcessStore sync.Map // profile id -> cliAuthProcess (detached device-code logins)
)

type cliAuthProcess struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func cliAuthSetting(name string) string { return cliAuthPrefix + name }

func cliAuthRow(ctx context.Context, q DB, name string, locked bool) (Data, error) {
	sql := `SELECT data||jsonb_build_object('version',version) FROM system_settings WHERE name=$1`
	if locked {
		sql += ` FOR UPDATE`
	}
	st, err := one(ctx, q, sql, cliAuthSetting(name))
	if errors.Is(err, NotFound) {
		return Data{"status": "disconnected", "version": 0}, nil
	}
	return st, err
}

func storeCLIAuth(ctx context.Context, tx pgx.Tx, name string, st Data) error {
	delete(st, "version")
	_, err := tx.Exec(ctx, `INSERT INTO system_settings(name,data) VALUES($1,$2)
		ON CONFLICT(name) DO UPDATE SET data=EXCLUDED.data,version=system_settings.version+1,updated_at=now()`, cliAuthSetting(name), JSON(st))
	return err
}

func cliAuthPending(st Data) bool {
	return contains([]string{"starting", "waiting", "checking"}, Str(st, "status"))
}

func (s *Service) cliProfileHome(profile string) string {
	return filepath.Join(s.Config.DataDir, "cli-profiles", profile)
}

// cliCommand runs one CLI inside the Worker with the given HOME and environment.
func cliCommand(ctx context.Context, spec cliSpec, home, work string, args ...string) ([]byte, error) {
	bin, err := exec.LookPath(spec.Bin)
	if err != nil {
		return nil, Fail(503, "cli_not_installed", "该 CLI 未安装在 Worker 镜像中")
	}
	path := "/opt/clis/bin:/opt/bytedcli/bin:/usr/local/bin:/usr/bin:/bin"
	if node, err := exec.LookPath("node"); err == nil {
		path = filepath.Dir(node) + ":" + path
	}
	env := []string{"HOME=" + home, "TMPDIR=" + work, "CI=1", "LANG=C.UTF-8", "PATH=" + path}
	env = append(env, envPairs(spec.Env)...)
	if helper := os.Getenv("BYTECLOUD_AUTH_RPC_BINARY"); filepath.IsAbs(helper) {
		env = append(env, "BYTECLOUD_AUTH_RPC_BINARY="+helper)
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.Env = work, env
	return cmd.CombinedOutput()
}

// ManageCLIAuth backs POST /api/v1/settings/clis/{name}/auth (admin only).
func (s *Service) ManageCLIAuth(ctx context.Context, tx pgx.Tx, a Actor, name string, b Data) (Data, error) {
	if !a.Has("admin") {
		return nil, Forbidden
	}
	spec, ok := cliSpecByName(name)
	if !ok || (spec.Auth != "device_code" && spec.Auth != "api_key") {
		return nil, Fail(422, "cli_auth_action", "该 CLI 不需要单独登录")
	}
	st, err := cliAuthRow(ctx, tx, name, true)
	if err != nil {
		return nil, err
	}
	if version, ok := settingInteger(b["expected_version"]); !ok || version != Num(st, "version") {
		return nil, Conflict
	}
	action, profile := Str(b, "action"), Str(st, "profile")
	switch action {
	case "authorize":
		if spec.Auth != "device_code" {
			return nil, Fail(422, "cli_auth_action", "该 CLI 使用 API Key，请使用 save_key")
		}
		if (cliAuthPending(st) && Num(st, "expires") > time.Now().Unix()) || Str(st, "status") == "ready" {
			return nil, Fail(409, "cli_auth_active", "请先断开当前登录")
		}
		host := strings.TrimSpace(Str(b, "host"))
		if spec.Name == "meegle" {
			if !cliHostPattern.MatchString(host) {
				return nil, Fail(422, "cli_host", "请填写 Meegle 主机名，例如 project.feishu.cn")
			}
		} else {
			host = ""
		}
		if validID(profile) {
			if err := enqueue(ctx, tx, "cli_auth", "cli-forget:"+profile, Data{"cli": name, "action": "forget", "profile": profile}, 0); err != nil {
				return nil, err
			}
		}
		profile = ID()
		st = Data{"profile": profile, "status": "starting", "initiator": a.ID, "host": host, "expires": time.Now().Add(cliAuthPendingFor).Unix()}
		if err := enqueue(ctx, tx, "cli_auth", "cli-expire:"+profile, Data{"cli": name, "action": "expire", "profile": profile}, cliAuthPendingFor); err != nil {
			return nil, err
		}
	case "check":
		if Str(st, "status") != "waiting" || Str(st, "initiator") != a.ID || Num(st, "expires") <= time.Now().Unix() {
			return nil, Conflict
		}
		st["status"] = "checking"
	case "disconnect":
		if validID(profile) {
			if err := enqueue(ctx, tx, "cli_auth", "cli-forget:"+profile, Data{"cli": name, "action": "forget", "profile": profile}, 0); err != nil {
				return nil, err
			}
		}
		st = Data{"status": "disconnected"}
	case "save_key":
		if spec.Auth != "api_key" {
			return nil, Fail(422, "cli_auth_action", "该 CLI 使用设备码登录，请使用 authorize")
		}
		key := strings.TrimSpace(Str(b, "api_key"))
		if !cliAPIKeyPattern.MatchString(key) {
			return nil, Fail(422, "cli_api_key", "API Key 格式无效")
		}
		sealed, err := s.Vault.Seal([]byte(key), []byte("cli-api-key:"+name))
		if err != nil {
			return nil, err
		}
		st = Data{"status": "ready", "sealed_key": sealed, "account": "api_key", "updated_by": a.ID}
	default:
		return nil, Fail(422, "cli_auth_action", "不支持的登录操作")
	}
	if err := storeCLIAuth(ctx, tx, name, st); err != nil {
		return nil, err
	}
	if action == "authorize" || action == "check" {
		if err := enqueue(ctx, tx, "cli_auth", "cli-auth:"+ID(), Data{"cli": name, "action": action, "profile": profile}, 0); err != nil {
			return nil, err
		}
	}
	return Data{"status": "accepted"}, audit(ctx, tx, a, "cli_auth_"+action, "clis", name, "")
}

// cliAuthJob runs in the Worker: start or continue a device-code login, or forget a profile.
func (s *Service) cliAuthJob(ctx context.Context, payload Data) error {
	name, action, profile := Str(payload, "cli"), Str(payload, "action"), Str(payload, "profile")
	spec, ok := cliSpecByName(name)
	if !ok || !validID(profile) {
		return Forbidden
	}
	return s.transaction(ctx, func(tx pgx.Tx) error {
		st, err := cliAuthRow(ctx, tx, name, true)
		if err != nil {
			return err
		}
		home := s.cliProfileHome(profile)
		if action == "forget" {
			if p, loaded := cliAuthProcessStore.LoadAndDelete(profile); loaded {
				_ = p.(cliAuthProcess).cmd.Process.Kill()
			}
			if Str(st, "profile") == profile && !contains([]string{"failed", "expired"}, Str(st, "status")) {
				return nil
			}
			return os.RemoveAll(home)
		}
		if Str(st, "profile") != profile {
			return nil
		}
		fail := func(reason string) error {
			st["status"], st["detail"] = "failed", reason
			delete(st, "sealed_link")
			delete(st, "sealed_resume")
			if err := enqueue(ctx, tx, "cli_auth", "cli-forget:"+profile, Data{"cli": name, "action": "forget", "profile": profile}, 0); err != nil {
				return err
			}
			return storeCLIAuth(ctx, tx, name, st)
		}
		if cliAuthPending(st) && Num(st, "expires") <= time.Now().Unix() {
			st["status"], st["detail"] = "expired", "授权已过期，请重新发起登录"
			delete(st, "sealed_link")
			delete(st, "sealed_resume")
			return storeCLIAuth(ctx, tx, name, st)
		}
		if action == "expire" {
			return nil
		}
		if cliAuthPending(st) {
			var admin bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM principals WHERE id=$1 AND active AND (role='admin' OR 'admin'=ANY(roles)))`, Str(st, "initiator")).Scan(&admin); err != nil {
				return err
			}
			if !admin {
				return fail("发起登录的管理员权限已失效")
			}
		}
		work, err := os.MkdirTemp("", "agentowl-cli-auth-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(work)
		switch action {
		case "authorize":
			if Str(st, "status") != "starting" {
				return nil
			}
			if err := os.MkdirAll(home, 0700); err != nil {
				return fail("Worker 登录目录不可写")
			}
			return s.cliAuthStart(ctx, tx, spec, st, home, work, name, profile, fail)
		case "check":
			if Str(st, "status") != "checking" {
				return nil
			}
			return s.cliAuthCheck(ctx, tx, spec, st, home, work, name, profile, fail)
		default:
			return Forbidden
		}
	})
}

func (s *Service) cliAuthStart(ctx context.Context, tx pgx.Tx, spec cliSpec, st Data, home, work, name, profile string, fail func(string) error) error {
	var link string
	var resume []string
	switch spec.Name {
	case "cis-cli":
		ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		raw, err := cliCommand(ctx, spec, home, work, "auth", "data-service", "login", "--no-wait")
		var result struct {
			OK    bool
			Data  map[string]any
			Error struct{ Message string }
		}
		if err != nil || json.Unmarshal(bytes.TrimSpace(raw), &result) != nil || !result.OK {
			msg := "未取得授权链接，请重新发起登录"
			if result.Error.Message != "" {
				msg = boundedText(result.Error.Message, 120)
			}
			return fail(msg)
		}
		link = Str(result.Data, "verification_uri_complete")
		if args, ok := result.Data["resume_argv"].([]any); ok {
			for _, a := range args {
				if text, ok := a.(string); ok {
					resume = append(resume, text)
				}
			}
		}
		if link == "" || len(resume) == 0 {
			return fail("认证服务未返回授权链接，请稍后重试")
		}
		sealedResume, err := s.Vault.Seal(JSON(resume), []byte("cli-resume:"+profile))
		if err != nil {
			return err
		}
		st["sealed_resume"] = sealedResume
	case "meegle":
		// The login prints a verification URL and then polls until the admin authorizes;
		// keep it running in the background and surface the URL once it appears.
		logPath := filepath.Join(home, "device-login.log")
		logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
		if err != nil {
			return fail("Worker 登录目录不可写")
		}
		bin, err := exec.LookPath(spec.Bin)
		if err != nil {
			logFile.Close()
			return fail("该 CLI 未安装在 Worker 镜像中")
		}
		path := "/opt/clis/bin:/opt/bytedcli/bin:/usr/local/bin:/usr/bin:/bin"
		if node, err := exec.LookPath("node"); err == nil {
			path = filepath.Dir(node) + ":" + path
		}
		cmd := exec.Command(bin, append([]string{"auth", "login", "--device-code"}, "--host", Str(st, "host"))...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = work, logFile, logFile
		cmd.Env = append([]string{"HOME=" + home, "TMPDIR=" + work, "CI=1", "LANG=C.UTF-8", "PATH=" + path}, envPairs(spec.Env)...)
		if err := cmd.Start(); err != nil {
			logFile.Close()
			return fail("无法启动登录进程")
		}
		done := make(chan struct{})
		cliAuthProcessStore.Store(profile, cliAuthProcess{cmd: cmd, done: done})
		go func() { _ = cmd.Wait(); logFile.Close(); close(done) }()
		deadline := time.Now().Add(cliLoginGracePeriod)
	wait:
		for time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-done:
				break wait
			case <-time.After(time.Second):
			}
			if raw, err := os.ReadFile(logPath); err == nil {
				if m := cliVerificationURL.FindString(string(raw)); m != "" {
					link = m
					break wait
				}
			}
		}
		if link == "" {
			_ = cmd.Process.Kill()
			cliAuthProcessStore.Delete(profile)
			raw, _ := os.ReadFile(logPath)
			detail := boundedText(strings.TrimSpace(string(raw)), 160)
			if detail == "" {
				detail = "未取得授权链接，请重新发起登录"
			}
			return fail(detail)
		}
	default:
		return Forbidden
	}
	if !cliValidVerificationURL(link) {
		return fail("授权链接无效，请重新发起登录")
	}
	sealed, err := s.Vault.Seal([]byte(link), []byte("cli-link:"+profile))
	if err != nil {
		return err
	}
	st["sealed_link"], st["status"] = sealed, "waiting"
	delete(st, "detail")
	return storeCLIAuth(ctx, tx, name, st)
}

func cliValidVerificationURL(raw string) bool {
	for _, prefix := range []string{"https://", "http://"} {
		if strings.HasPrefix(raw, prefix) {
			return !strings.ContainsAny(raw, " \t\n\r\"'<>") && len(raw) <= 4096
		}
	}
	return false
}

func (s *Service) cliAuthCheck(ctx context.Context, tx pgx.Tx, spec cliSpec, st Data, home, work, name, profile string, fail func(string) error) error {
	switch spec.Name {
	case "cis-cli":
		resumeJSON, err := s.Vault.Open(Str(st, "sealed_resume"), []byte("cli-resume:"+profile))
		if err != nil {
			return fail("登录会话已失效，请重新发起登录")
		}
		var resume []string
		if json.Unmarshal(resumeJSON, &resume) != nil || len(resume) == 0 {
			return fail("登录会话已失效，请重新发起登录")
		}
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		// The resumed device-code poll blocks until the admin authorizes or the flow times out.
		_, _ = cliCommand(ctx, spec, home, work, resume...)
		if authenticated, _ := s.cliAuthVerify(spec, home, work); !authenticated {
			st["status"] = "waiting"
			return storeCLIAuth(ctx, tx, name, st)
		}
	case "meegle":
		authenticated, account := s.cliAuthVerify(spec, home, work)
		if !authenticated {
			if p, loaded := cliAuthProcessStore.Load(profile); loaded {
				select {
				case <-p.(cliAuthProcess).done:
					return fail("登录进程已结束但未完成授权，请重新发起登录")
				default:
				}
			}
			st["status"] = "waiting"
			return storeCLIAuth(ctx, tx, name, st)
		}
		st["account"] = account
	default:
		return Forbidden
	}
	if account := Str(st, "account"); account == "" {
		if _, account := s.cliAuthVerify(spec, home, work); account != "" {
			st["account"] = account
		}
	}
	st["status"] = "ready"
	delete(st, "sealed_link")
	delete(st, "sealed_resume")
	delete(st, "detail")
	return storeCLIAuth(ctx, tx, name, st)
}

// cliAuthVerify reports whether the CLI's own status command confirms a login, plus an
// account label when available.
func (s *Service) cliAuthVerify(spec cliSpec, home, work string) (bool, string) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	switch spec.Name {
	case "cis-cli":
		raw, err := cliCommand(ctx, spec, home, work, "auth", "status", "--format", "json")
		if err != nil {
			return false, ""
		}
		var result struct {
			Data struct {
				Dataservice struct {
					LoggedIn bool   `json:"logged_in"`
					User     string `json:"user"`
					Username string `json:"username"`
				} `json:"dataservice"`
			}
		}
		if json.Unmarshal(raw, &result) != nil || !result.Data.Dataservice.LoggedIn {
			return false, ""
		}
		return true, result.Data.Dataservice.Username
	case "meegle":
		raw, err := cliCommand(ctx, spec, home, work, "auth", "status", "--format", "json")
		if err != nil {
			return false, ""
		}
		var result struct {
			Authenticated bool   `json:"authenticated"`
			Host          string `json:"host"`
		}
		if json.Unmarshal(raw, &result) != nil || !result.Authenticated {
			return false, ""
		}
		return true, result.Host
	}
	return false, ""
}

// cliAuthView is what the API exposes for one CLI's credential state.
func (s *Service) cliAuthView(ctx context.Context, name string, actor Actor) (Data, error) {
	spec, ok := cliSpecByName(name)
	if !ok || (spec.Auth != "device_code" && spec.Auth != "api_key") {
		return Data{}, nil
	}
	st, err := cliAuthRow(ctx, s.DB, name, false)
	if err != nil {
		return nil, err
	}
	out := Data{"status": Str(st, "status"), "version": Num(st, "version"), "detail": Str(st, "detail"), "account": Str(st, "account"), "host": Str(st, "host")}
	if Str(st, "status") == "waiting" && Str(st, "initiator") == actor.ID && Num(st, "expires") > time.Now().Unix() {
		if link, err := s.Vault.Open(Str(st, "sealed_link"), []byte("cli-link:"+Str(st, "profile"))); err == nil {
			out["verification_url"] = string(link)
		}
	}
	if cliAuthPending(st) && Num(st, "expires") <= time.Now().Unix() {
		out["status"] = "expired"
	}
	return out, nil
}

// cliAuthForRun returns the HOME (device_code) or extra environment (api_key) the chat
// needs to execute the CLI, or a service error explaining what is missing.
func (s *Service) cliAuthForRun(ctx context.Context, spec cliSpec) (home string, extra map[string]string, err error) {
	st, err := cliAuthRow(ctx, s.DB, spec.Name, false)
	if err != nil {
		return "", nil, err
	}
	if Str(st, "status") != "ready" {
		return "", nil, Fail(409, "cli_auth_required", "请管理员先在「设置 → bytedcli」为该 CLI 完成登录")
	}
	if spec.Auth == "api_key" {
		plain, err := s.Vault.Open(Str(st, "sealed_key"), []byte("cli-api-key:"+spec.Name))
		if err != nil || strings.TrimSpace(string(plain)) == "" {
			return "", nil, Fail(409, "cli_auth_required", "该 CLI 的 API Key 不可用，请管理员重新保存")
		}
		return "", map[string]string{"MEDIAKIT_API_KEY": strings.TrimSpace(string(plain))}, nil
	}
	profile := Str(st, "profile")
	if !validID(profile) {
		return "", nil, Fail(409, "cli_auth_required", "登录目录无效，请管理员重新登录")
	}
	home = s.cliProfileHome(profile)
	if fi, err := os.Lstat(home); err != nil || !fi.IsDir() || fi.Mode().Perm()&0077 != 0 {
		return "", nil, Fail(409, "cli_auth_required", "登录目录不可用，请管理员重新登录")
	}
	return home, nil, nil
}
