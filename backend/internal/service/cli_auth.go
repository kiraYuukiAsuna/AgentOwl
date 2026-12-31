package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// cliAuthJob runs in the Worker: start or continue a device-code login, or forget a
// profile. External commands never run inside a transaction: state is read and written
// in short transactions around them, so an admin can still disconnect while a login
// is waiting for its verification link.
func (s *Service) cliAuthJob(ctx context.Context, payload Data) error {
	name, action, profile := Str(payload, "cli"), Str(payload, "action"), Str(payload, "profile")
	spec, ok := cliSpecByName(name)
	if !ok || !validID(profile) {
		return Forbidden
	}
	home := s.cliProfileHome(profile)
	if action == "forget" {
		cliAuthStopProcess(profile)
		return s.transaction(ctx, func(tx pgx.Tx) error {
			st, err := cliAuthRow(ctx, tx, name, true)
			if err != nil {
				return err
			}
			if Str(st, "profile") == profile && !contains([]string{"failed", "expired"}, Str(st, "status")) {
				return nil
			}
			return os.RemoveAll(home)
		})
	}
	// Claim the action under the row lock, then release the lock before doing real work.
	var claimed Data
	err := s.transaction(ctx, func(tx pgx.Tx) error {
		st, err := cliAuthRow(ctx, tx, name, true)
		if err != nil || Str(st, "profile") != profile {
			return err
		}
		if action == "expire" {
			if cliAuthPending(st) && Num(st, "expires") <= time.Now().Unix() {
				cliAuthStopProcess(profile)
				st["status"], st["detail"] = "expired", "授权已过期，请重新发起登录"
				delete(st, "sealed_link")
				delete(st, "sealed_resume")
				if err := enqueue(ctx, tx, "cli_auth", "cli-forget:"+profile, Data{"cli": name, "action": "forget", "profile": profile}, 0); err != nil {
					return err
				}
				claimed = st
				return storeCLIAuth(ctx, tx, name, st)
			}
			return nil
		}
		if cliAuthPending(st) && Num(st, "expires") <= time.Now().Unix() {
			cliAuthStopProcess(profile)
			st["status"], st["detail"] = "expired", "授权已过期，请重新发起登录"
			delete(st, "sealed_link")
			delete(st, "sealed_resume")
			if err := enqueue(ctx, tx, "cli_auth", "cli-forget:"+profile, Data{"cli": name, "action": "forget", "profile": profile}, 0); err != nil {
				return err
			}
			return storeCLIAuth(ctx, tx, name, st)
		}
		var admin bool
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM principals WHERE id=$1 AND active AND (role='admin' OR 'admin'=ANY(roles)))`, Str(st, "initiator")).Scan(&admin); err != nil {
			return err
		}
		if !admin {
			return s.cliAuthFail(ctx, tx, name, st, profile, "发起登录的管理员权限已失效")
		}
		expected := map[string]string{"authorize": "starting", "check": "checking", "poll": "starting"}[action]
		if expected == "" || Str(st, "status") != expected {
			return nil
		}
		claimed = st
		return nil
	})
	if err != nil || claimed == nil {
		return err
	}
	st := claimed
	work, err := os.MkdirTemp("", "agentowl-cli-auth-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(work)
	if err := os.MkdirAll(home, 0700); err != nil {
		return s.cliAuthFinish(ctx, name, st, profile, nil, errors.New("Worker 登录目录不可写"))
	}
	update, runErr := s.cliAuthStep(ctx, spec, st, home, work, profile, action)
	return s.cliAuthFinish(ctx, name, st, profile, update, runErr)
}

// cliAuthStep performs the external part of an action and returns the state update to
// persist. A non-nil error marks the login as failed with that message.
func (s *Service) cliAuthStep(ctx context.Context, spec cliSpec, st Data, home, work, profile, action string) (func(Data) error, error) {
	if action == "check" {
		return s.cliAuthCheck(ctx, spec, st, home, work, profile)
	}
	if spec.Name != "meegle" && action == "poll" {
		return nil, Forbidden
	}
	return s.cliAuthStart(ctx, spec, st, home, work, profile, action)
}

// cliAuthFinish re-checks that the login is still the current pending one before
// applying an update; a disconnect that happened meanwhile wins.
func (s *Service) cliAuthFinish(ctx context.Context, name string, st Data, profile string, update func(Data) error, runErr error) error {
	return s.transaction(ctx, func(tx pgx.Tx) error {
		current, err := cliAuthRow(ctx, tx, name, true)
		if err != nil {
			return err
		}
		if Str(current, "profile") != profile || !cliAuthPending(current) {
			cliAuthStopProcess(profile)
			return nil
		}
		if runErr != nil {
			return s.cliAuthFail(ctx, tx, name, current, profile, runErr.Error())
		}
		if update == nil {
			return nil
		}
		next := Data{}
		for k, v := range current {
			next[k] = v
		}
		if err := update(next); err != nil {
			return s.cliAuthFail(ctx, tx, name, current, profile, err.Error())
		}
		if Num(next, "poll_in") > 0 {
			if err := enqueue(ctx, tx, "cli_auth", fmt.Sprintf("cli-poll:%s:%d", profile, Num(next, "poll_in")), Data{"cli": name, "action": "poll", "profile": profile}, time.Duration(Num(next, "poll_in"))*time.Second); err != nil {
				return err
			}
			delete(next, "poll_in")
		}
		return storeCLIAuth(ctx, tx, name, next)
	})
}

// cliAuthFail records a failed login, drops its secrets and schedules profile cleanup.
func (s *Service) cliAuthFail(ctx context.Context, tx pgx.Tx, name string, st Data, profile, reason string) error {
	cliAuthStopProcess(profile)
	st["status"], st["detail"] = "failed", boundedText(reason, 200)
	delete(st, "sealed_link")
	delete(st, "sealed_resume")
	if err := enqueue(ctx, tx, "cli_auth", "cli-forget:"+profile, Data{"cli": name, "action": "forget", "profile": profile}, 0); err != nil {
		return err
	}
	return storeCLIAuth(ctx, tx, name, st)
}

func cliAuthStopProcess(profile string) {
	if p, loaded := cliAuthProcessStore.LoadAndDelete(profile); loaded {
		_ = p.(cliAuthProcess).cmd.Process.Kill()
	}
}

func (s *Service) cliAuthStart(ctx context.Context, spec cliSpec, st Data, home, work, profile, action string) (func(Data) error, error) {
	profile_ := profile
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
			return nil, errors.New(msg)
		}
		link := Str(result.Data, "verification_uri_complete")
		var resume []string
		if args, ok := result.Data["resume_argv"].([]any); ok {
			for _, a := range args {
				if text, ok := a.(string); ok {
					resume = append(resume, text)
				}
			}
		}
		if link == "" || len(resume) == 0 {
			return nil, errors.New("认证服务未返回授权链接，请稍后重试")
		}
		sealedResume, err := s.Vault.Seal(JSON(resume), []byte("cli-resume:"+profile_))
		if err != nil {
			return nil, err
		}
		if !cliValidVerificationURL(link) {
			return nil, errors.New("授权链接无效，请重新发起登录")
		}
		sealed, err := s.Vault.Seal([]byte(link), []byte("cli-link:"+profile_))
		if err != nil {
			return nil, err
		}
		return func(next Data) error {
			next["sealed_resume"], next["sealed_link"], next["status"] = sealedResume, sealed, "waiting"
			delete(next, "detail")
			return nil
		}, nil
	case "meegle":
		// The login prints a verification URL and then polls until the admin authorizes.
		// The process is started once; authorize/poll jobs only look for the URL.
		if action == "authorize" {
			logPath := filepath.Join(home, "device-login.log")
			logFile, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
			if err != nil {
				return nil, errors.New("Worker 登录目录不可写")
			}
			bin, err := exec.LookPath(spec.Bin)
			if err != nil {
				logFile.Close()
				return nil, errors.New("该 CLI 未安装在 Worker 镜像中")
			}
			path := "/opt/clis/bin:/opt/bytedcli/bin:/usr/local/bin:/usr/bin:/bin"
			if node, err := exec.LookPath("node"); err == nil {
				path = filepath.Dir(node) + ":" + path
			}
			cmd := exec.Command(bin, "auth", "login", "--device-code", "--host", Str(st, "host"))
			cmd.Dir, cmd.Stdout, cmd.Stderr = work, logFile, logFile
			cmd.Env = append([]string{"HOME=" + home, "TMPDIR=" + work, "CI=1", "LANG=C.UTF-8", "PATH=" + path}, envPairs(spec.Env)...)
			if err := cmd.Start(); err != nil {
				logFile.Close()
				return nil, errors.New("无法启动登录进程")
			}
			done := make(chan struct{})
			cliAuthProcessStore.Store(profile, cliAuthProcess{cmd: cmd, done: done})
			go func() { _ = cmd.Wait(); logFile.Close(); close(done) }()
		}
		p, running := cliAuthProcessStore.Load(profile)
		if !running {
			return nil, errors.New("登录进程已结束，请重新发起登录")
		}
		done := p.(cliAuthProcess).done
		deadline := time.Now().Add(20 * time.Second)
		for time.Now().Before(deadline) {
			if raw, err := os.ReadFile(filepath.Join(home, "device-login.log")); err == nil {
				if link := cliVerificationURL.FindString(string(raw)); link != "" {
					if !cliValidVerificationURL(link) {
						return nil, errors.New("授权链接无效，请重新发起登录")
					}
					sealed, err := s.Vault.Seal([]byte(link), []byte("cli-link:"+profile))
					if err != nil {
						return nil, err
					}
					return func(next Data) error {
						next["sealed_link"], next["status"] = sealed, "waiting"
						delete(next, "detail")
						return nil
					}, nil
				}
			}
			select {
			case <-done:
				raw, _ := os.ReadFile(filepath.Join(home, "device-login.log"))
				detail := boundedText(strings.TrimSpace(string(raw)), 160)
				if detail == "" {
					detail = "未取得授权链接，请重新发起登录"
				}
				return nil, errors.New(detail)
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
		}
		// Still waiting for the CLI to print its link: keep starting and look again shortly.
		return func(next Data) error { next["poll_in"] = int64(5); return nil }, nil
	}
	return nil, Forbidden
}

// Device-code verification pages are always served over TLS.
func cliValidVerificationURL(raw string) bool {
	return strings.HasPrefix(raw, "https://") && !strings.ContainsAny(raw, " \t\n\r\"'<>") && len(raw) <= 4096
}

func (s *Service) cliAuthCheck(ctx context.Context, spec cliSpec, st Data, home, work, profile string) (func(Data) error, error) {
	authenticated, account := false, ""
	switch spec.Name {
	case "cis-cli":
		resumeJSON, err := s.Vault.Open(Str(st, "sealed_resume"), []byte("cli-resume:"+profile))
		var resume []string
		if err != nil || json.Unmarshal(resumeJSON, &resume) != nil || len(resume) == 0 {
			return nil, errors.New("登录会话已失效，请重新发起登录")
		}
		ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		// The resumed device-code poll blocks until the admin authorizes or the flow times out.
		_, _ = cliCommand(ctx, spec, home, work, resume...)
		authenticated, _ = s.cliAuthVerify(ctx, spec, home, work)
		account = Str(st, "account")
	case "meegle":
		authenticated, account = s.cliAuthVerify(ctx, spec, home, work)
		if !authenticated {
			if p, loaded := cliAuthProcessStore.Load(profile); loaded {
				select {
				case <-p.(cliAuthProcess).done:
					return nil, errors.New("登录进程已结束但未完成授权，请重新发起登录")
				default:
				}
			}
		}
	default:
		return nil, Forbidden
	}
	if !authenticated {
		return func(next Data) error { next["status"] = "waiting"; return nil }, nil
	}
	if account == "" {
		_, account = s.cliAuthVerify(ctx, spec, home, work)
	}
	return func(next Data) error {
		next["status"], next["account"] = "ready", account
		delete(next, "sealed_link")
		delete(next, "sealed_resume")
		delete(next, "detail")
		return nil
	}, nil
}

// cliAuthVerify reports whether the CLI's own status command confirms a login, plus an
// account label when available.
func (s *Service) cliAuthVerify(ctx context.Context, spec cliSpec, home, work string) (bool, string) {
	ctx, cancel := context.WithTimeout(ctx, 40*time.Second)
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
