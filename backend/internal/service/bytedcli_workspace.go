package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const bytedWorkspace = "bytedcli:workspace"

var teamAccountName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._@-]{0,127}$`)

func teamLoginRow(ctx context.Context, q DB, locked bool) (Data, error) {
	sql := `SELECT data||jsonb_build_object('version',version) FROM system_settings WHERE name=$1`
	if locked {
		sql += ` FOR UPDATE`
	}
	state, err := one(ctx, q, sql, bytedWorkspace)
	if errors.Is(err, NotFound) {
		return Data{"status": "disconnected", "version": 0}, nil
	}
	return state, err
}

func storeTeamLogin(ctx context.Context, tx pgx.Tx, state Data) error {
	delete(state, "version")
	delete(state, "repositories")
	_, err := tx.Exec(ctx, `INSERT INTO system_settings(name,data) VALUES($1,$2)
		ON CONFLICT(name) DO UPDATE SET data=excluded.data,version=system_settings.version+1,updated_at=now()`, bytedWorkspace, JSON(state))
	return err
}

func validTeamLoginURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 4096 && u.Scheme == "https" && u.User == nil && u.Fragment == "" &&
		contains([]string{"cloud.bytedance.net", "sso.bytedance.com", "passport.bytedance.com", "applink.feishu.cn"}, u.Host)
}

func (s *Service) WorkspaceCLI(ctx context.Context, a Actor) (Data, error) {
	if !a.Has("admin") || a.ID == "" {
		return nil, Forbidden
	}
	st, err := teamLoginRow(ctx, s.DB, false)
	if err != nil {
		return nil, err
	}
	out := Data{"status": Str(st, "status"), "account": Str(st, "account"), "version": Num(st, "version"), "detail": Str(st, "detail")}
	if teamLoginPending(st) && Num(st, "expires") <= time.Now().Unix() {
		out["status"] = "expired"
	} else if Str(st, "status") == "waiting" && Str(st, "initiator") == a.ID {
		raw, err := s.Vault.Open(Str(st, "sealed_link"), []byte(Str(st, "profile")))
		if err != nil || !validTeamLoginURL(string(raw)) {
			return nil, Fail(502, "bytedcli_link", "授权链接无效，请取消后重新登录")
		}
		out["verification_url"] = string(raw)
		if !Bool(st, "needs_confirmation") {
			out["status"] = "waiting_manual"
		}
	} else if Bool(st, "needs_confirmation") && Str(st, "initiator") != a.ID && contains([]string{"review", "unverified"}, Str(st, "status")) {
		out["status"] = "awaiting_initiator"
		delete(out, "account")
	}
	return out, nil
}

func teamLoginPending(st Data) bool {
	status := Str(st, "status")
	return contains([]string{"starting", "waiting", "checking"}, status) ||
		Bool(st, "needs_confirmation") && contains([]string{"review", "unverified", "verifying"}, status)
}

func (s *Service) ManageWorkspaceCLI(ctx context.Context, tx pgx.Tx, a Actor, b Data) (Data, error) {
	if !a.Has("admin") || a.ID == "" {
		return nil, Forbidden
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, bytedWorkspace); err != nil {
		return nil, err
	}
	st, err := teamLoginRow(ctx, tx, true)
	if err != nil {
		return nil, err
	}
	if version, ok := settingInteger(b["expected_version"]); !ok || version != Num(st, "version") {
		return nil, Conflict
	}
	action, profile := Str(b, "action"), Str(st, "profile")
	switch action {
	case "authorize":
		if (!teamLoginPending(st) || Num(st, "expires") > time.Now().Unix()) && !contains([]string{"failed", "expired", "disconnected"}, Str(st, "status")) {
			return nil, Fail(409, "bytedcli_active", "请先断开当前工作区授权")
		}
		account := strings.TrimSpace(Str(b, "account"))
		if account != "" && (!teamAccountName.MatchString(account) || !Bool(b, "dedicated")) {
			return nil, Fail(422, "bytedcli_account", "账号信息无效，请刷新后直接登录")
		}
		if validID(profile) {
			if err := enqueue(ctx, tx, "bytedcli_forget", "bytedcli_forget:"+profile, Data{"profile": profile}, 0); err != nil {
				return nil, err
			}
		}
		profile = ID()
		st = Data{"profile": profile, "status": "starting", "initiator": a.ID, "account": account, "needs_confirmation": true, "expires": time.Now().Add(10 * time.Minute).Unix()}
		if err := enqueue(ctx, tx, "bytedcli_expire", "bytedcli_expire:"+profile, Data{"profile": profile}, 10*time.Minute); err != nil {
			return nil, err
		}
	case "check":
		if Bool(st, "needs_confirmation") && (Str(st, "initiator") != a.ID || Num(st, "expires") <= time.Now().Unix()) {
			return nil, Conflict
		}
		if contains([]string{"ready", "unverified"}, Str(st, "status")) {
			action = "verify"
			st["status"] = "verifying"
		} else if Str(st, "status") == "waiting" && Str(st, "initiator") == a.ID && Num(st, "expires") > time.Now().Unix() {
			st["status"] = "checking"
		} else {
			return nil, Conflict
		}
	case "confirm":
		account := Str(st, "account")
		if Str(st, "status") != "review" || !Bool(st, "needs_confirmation") || Str(st, "initiator") != a.ID || Num(st, "expires") <= time.Now().Unix() {
			return nil, Conflict
		}
		if !Bool(b, "dedicated") || !teamAccountName.MatchString(account) || Str(b, "account") != account {
			return nil, Fail(422, "bytedcli_account", "请核对当前登录账号并确认它获准供工作区共享")
		}
		delete(st, "needs_confirmation")
		st["status"] = "ready"
	case "disconnect":
		st = Data{"status": "disconnected"}
		if validID(profile) {
			if err := enqueue(ctx, tx, "bytedcli_forget", "bytedcli_forget:"+profile, Data{"profile": profile}, 0); err != nil {
				return nil, err
			}
		}
	default:
		return nil, Fail(422, "bytedcli_action", "不支持的工作区授权操作")
	}
	if err = storeTeamLogin(ctx, tx, st); err != nil {
		return nil, err
	}
	if action == "authorize" || action == "check" || action == "verify" {
		if err = enqueue(ctx, tx, "bytedcli_login", "bytedcli_login:"+ID(), Data{"profile": profile, "action": action}, 0); err != nil {
			return nil, err
		}
	}
	return Data{"status": "accepted"}, audit(ctx, tx, a, "bytedcli_"+action, "system_settings", bytedWorkspace, "")
}

func (s *Service) teamHome(profile string) string {
	return filepath.Join(s.Config.DataDir, "bytedcli-profiles", profile)
}

func (s *Service) teamAuthCommand(ctx context.Context, profile string, args ...string) (Data, error) {
	if !validID(profile) {
		return nil, Forbidden
	}
	home := s.teamHome(profile)
	fi, err := os.Lstat(home)
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&0077 != 0 {
		return nil, Fail(422, "bytedcli_profile", "团队登录目录不可用，请管理员重新授权")
	}
	work, err := os.MkdirTemp("", "bytedcli-work-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(work)
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bytedcli", append([]string{"--as", "user", "--site", "cn", "--json", "--no-auto-upgrade", "--http-timeout-ms", "15000", "auth"}, args...)...)
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "TMPDIR=" + work, "CI=1", "BYTEDCLI_TRACKING_DISABLED=1"}
	if node, err := exec.LookPath("node"); err == nil {
		cmd.Env = append(cmd.Env, "PATH="+filepath.Dir(node)+":/usr/bin:/bin")
	}
	if helper := os.Getenv("BYTECLOUD_AUTH_RPC_BINARY"); filepath.IsAbs(helper) {
		cmd.Env = append(cmd.Env, "BYTECLOUD_AUTH_RPC_BINARY="+helper)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, Fail(503, "bytedcli_unavailable", "无法启动工作区 bytedcli")
	}
	raw, readErr := io.ReadAll(io.LimitReader(out, (1<<20)+1))
	if len(raw) > 1<<20 || readErr != nil {
		cancel()
	}
	waitErr := cmd.Wait()
	var result struct {
		Status string
		Data   Data
	}
	if waitErr != nil || readErr != nil || len(raw) > 1<<20 || json.Unmarshal(raw, &result) != nil || result.Status != "success" || result.Data == nil {
		return nil, Fail(502, "bytedcli_failed", "团队账号调用未成功，请检查授权状态、业务权限和 Worker 网络")
	}
	return result.Data, nil
}

func (s *Service) teamLoginJob(ctx context.Context, kind string, payload Data) error {
	profile, action := Str(payload, "profile"), Str(payload, "action")
	if !validID(profile) {
		return Forbidden
	}
	return s.transaction(ctx, func(tx pgx.Tx) error {
		st, err := teamLoginRow(ctx, tx, true)
		if err != nil {
			return err
		}
		home := s.teamHome(profile)
		if kind == "bytedcli_forget" {
			if Str(st, "profile") == profile && !contains([]string{"failed", "expired"}, Str(st, "status")) {
				return nil
			}
			return os.RemoveAll(home)
		}
		if Str(st, "profile") != profile {
			return nil
		}
		fail := func(status, reason string) error {
			st["status"], st["detail"] = status, reason
			delete(st, "sealed_link")
			if err := enqueue(ctx, tx, "bytedcli_forget", "bytedcli_forget:"+profile, Data{"profile": profile}, 0); err != nil {
				return err
			}
			return storeTeamLogin(ctx, tx, st)
		}
		if teamLoginPending(st) && Num(st, "expires") <= time.Now().Unix() {
			return fail("expired", "授权链接已过期，请重新发起登录")
		}
		if kind == "bytedcli_expire" {
			return nil
		}
		if teamLoginPending(st) {
			var admin bool
			if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM principals WHERE id=$1 AND active AND (role='admin' OR 'admin'=ANY(roles)))`, Str(st, "initiator")).Scan(&admin); err != nil {
				return err
			}
			if !admin {
				return fail("failed", "发起授权的管理员权限已失效")
			}
		}
		nextPoll := func() error {
			seq := Num(payload, "seq") + 1
			return enqueue(ctx, tx, "bytedcli_login", fmt.Sprintf("bytedcli_poll:%s:%d", profile, seq),
				Data{"profile": profile, "action": "poll", "seq": seq}, 10*time.Second)
		}
		switch action {
		case "authorize":
			if Str(st, "status") != "starting" {
				return nil
			}
			if err := os.MkdirAll(home, 0700); err != nil {
				return fail("failed", "Worker 登录目录不可写")
			}
			result, err := s.teamAuthCommand(ctx, profile, "login", "--begin")
			link := Str(result, "verification_uri_complete")
			if err != nil || Str(result, "login_status") != "pending" || !validTeamLoginURL(link) {
				return fail("failed", "未取得有效的官方授权链接，请重新发起登录")
			}
			sealed, err := s.Vault.Seal([]byte(link), []byte(profile))
			if err != nil {
				return err
			}
			st["sealed_link"], st["status"] = sealed, "waiting"
			if Bool(st, "needs_confirmation") {
				if err := nextPoll(); err != nil {
					return err
				}
			}
			return storeTeamLogin(ctx, tx, st)
		case "check", "poll":
			status := Str(st, "status")
			if action == "poll" && status == "checking" {
				return nextPoll()
			}
			if action == "check" && status != "checking" || action == "poll" && status != "waiting" {
				return nil
			}
			result, err := s.teamAuthCommand(ctx, profile, "login", "--complete")
			if err == nil && contains([]string{"pending", "authorization_pending"}, Str(result, "login_status")) {
				if action == "poll" {
					return nextPoll()
				}
				st["status"] = "waiting"
				return storeTeamLogin(ctx, tx, st)
			}
			if err != nil || Str(result, "login_status") != "success" {
				return fail("failed", "授权未完成或已失效，请重新登录")
			}
		case "verify":
			if Str(st, "status") != "verifying" {
				return nil
			}
		default:
			return Forbidden
		}
		result, err := s.teamAuthCommand(ctx, profile, "userinfo")
		if err != nil {
			st["status"], st["detail"] = "unverified", "暂时无法验证团队身份，已暂停共享。请重试验证或断开后重新登录。"
			delete(st, "sealed_link")
			return storeTeamLogin(ctx, tx, st)
		}
		actual, expected := Str(result, "username"), Str(st, "account")
		if Str(result, "auth_source") != "bytecloud_auth" || !teamAccountName.MatchString(actual) ||
			(expected != "" || !Bool(st, "needs_confirmation")) && !strings.EqualFold(actual, expected) {
			return fail("failed", "登录身份未通过验证，未启用共享")
		}
		st["account"], st["status"] = actual, "ready"
		if Bool(st, "needs_confirmation") {
			st["status"] = "review"
		}
		delete(st, "sealed_link")
		delete(st, "detail")
		return storeTeamLogin(ctx, tx, st)
	})
}
