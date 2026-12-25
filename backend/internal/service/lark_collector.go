package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

const readScopes = "im:message.group_msg:get_as_user im:message:readonly"

const replyScopes = "im:message.send_as_user im:message"

func larkScopes(purpose string) string {
	if purpose == "reply" {
		return replyScopes
	}
	return readScopes
}

func larkConnector(co Data) bool {
	return contains([]string{"feishu", "lark"}, Str(co, "provider")) && Str(co, "app_id") != "" && !contains([]string{"disabled", "revoked"}, Str(co, "status")) && (co["enabled"] == nil || Bool(co, "enabled"))
}

func (s *Service) LarkCollector(ctx context.Context, a Actor, id string) (Data, error) {
	if !a.Has("admin") {
		return nil, Forbidden
	}
	if !validID(id) {
		return nil, NotFound
	}
	row, err := s.larkAuthState(ctx, a, id, "archive")
	if err != nil {
		return nil, err
	}
	row["reply_auth"], err = s.larkAuthState(ctx, a, id, "reply")
	if err != nil {
		return nil, err
	}
	groups, err := many(ctx, s.DB, `SELECT jsonb_build_object(
 'id',c.id,'name',c.name,'version',c.version,'enabled',c.data->'enabled','bot_removed',c.data->'bot_removed',
 'lark_sync_identity',`+larkSyncSQL+`,'lark_reply_identity',c.data->>'lark_reply_identity','lark_cli_enabled',COALESCE(c.data->'lark_cli_enabled',c.data->'enabled'),'external_id',c.data->>'external_id',
 'last_synced_at',c.data->>'last_synced_at','poll_interval_minutes',c.data->'poll_interval_minutes',
 'poll_last_error',c.data->>'poll_last_error','syncing',c.id::text IN (
   SELECT payload->>'channel_id' FROM jobs WHERE kind='lark_sync' AND status IN ('pending','running')))
 FROM configs c WHERE c.kind='channels' AND c.data->>'connector_id'=$1
 AND COALESCE(c.data->>'private','false')='false' AND COALESCE(NULLIF(c.data->>'kind',''),'chat')='chat'
 AND c.data->>'external_id' ~ $2 ORDER BY c.name,c.id`, id, chatIDPattern.String())
	for _, group := range groups {
		group["lark_reply_identity"] = larkReplyIdentity(group)
	}
	row["groups"] = groups
	return row, err
}

func (s *Service) larkAuthState(ctx context.Context, a Actor, id, purpose string) (Data, error) {
	row, err := one(ctx, s.DB, `SELECT jsonb_build_object('status',CASE WHEN status IN ('starting','waiting') AND expires_at<=now() THEN 'expired' ELSE status END,
 'user_name',user_name,'expires_at',expires_at,'detail',detail,'id',id,
 'link',CASE WHEN actor_id=$2 AND status='waiting' AND expires_at>now() THEN login_link END)
 FROM lark_collector_auth WHERE connector_id=$1 AND purpose=$3 AND (purpose='archive' OR actor_id=$2)`, id, a.ID, purpose)
	if errors.Is(err, NotFound) {
		row = Data{"status": "disconnected"}
	} else if err != nil {
		return nil, err
	}
	if token := Str(row, "link"); token != "" {
		link, e := s.Vault.Open(token, []byte(Str(row, "id")))
		if e != nil {
			return nil, e
		}
		row["verification_url"] = string(link)
	}
	delete(row, "link")
	if purpose == "reply" && Str(row, "status") == "ready" {
		row["authorization_id"] = Hash([]byte(Str(row, "id")))
	}
	delete(row, "id")
	return row, nil
}

func clearCollector(ctx context.Context, tx pgx.Tx, id string) error {
	return clearLarkAuth(ctx, tx, id, "", "")
}

func clearLarkAuth(ctx context.Context, tx pgx.Tx, id, purpose, actor string) error {
	rows, err := many(ctx, tx, `DELETE FROM lark_collector_auth WHERE connector_id=$1 AND ($2='' OR (purpose=$2 AND (purpose='archive' OR actor_id::text=$3))) RETURNING jsonb_build_object('id',id)`, id, purpose, actor)
	if err != nil {
		return err
	}
	for _, row := range rows {
		profile := Str(row, "id")
		if err := enqueue(ctx, tx, "lark_forget", "lark-forget:"+profile, Data{"profile": profile}, 0); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) ChangeLarkCollector(ctx context.Context, tx pgx.Tx, a Actor, id string, b Data) (Data, error) {
	if !a.Has("admin") {
		return nil, Forbidden
	}
	raw, err := locked(ctx, tx, "configs", id)
	if err != nil {
		return nil, err
	}
	if Str(raw, "kind") != "connectors" {
		return nil, NotFound
	}
	if err = checkVersion(raw, b); err != nil {
		return nil, err
	}
	co, sec, err := s.config(ctx, tx, id, "connectors")
	if err != nil {
		return nil, err
	}
	action := Str(b, "action")
	purpose := "archive"
	if action == "authorize_reply" || action == "disconnect_reply" {
		purpose = "reply"
	}
	switch strings.TrimSuffix(action, "_reply") {
	case "disconnect":
		if err = clearLarkAuth(ctx, tx, id, purpose, a.ID); err != nil {
			return nil, err
		}
	case "authorize":
		if !larkConnector(co) || Str(sec, "app_secret") == "" {
			return nil, Fail(422, "validation", "请先启用飞书或 Lark 应用并配置应用 ID 和密钥")
		}
		var busy bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM lark_collector_auth WHERE connector_id=$1 AND purpose=$2 AND (purpose='archive' OR actor_id=$3) AND (status='ready' OR (status IN ('starting','waiting') AND expires_at>now())))`, id, purpose, a.ID).Scan(&busy); err != nil {
			return nil, err
		}
		if busy {
			return nil, Fail(409, "active_authorization", "已有授权或正在等待确认，请刷新状态")
		}
		if err = clearLarkAuth(ctx, tx, id, purpose, a.ID); err != nil {
			return nil, err
		}
		profile := ID()
		if _, err = tx.Exec(ctx, `INSERT INTO lark_collector_auth(connector_id,id,actor_id,app_id,purpose,status,expires_at) VALUES($1,$2,$3,$4,$5,'starting',now()+interval '2 minutes')`, id, profile, a.ID, Str(co, "app_id"), purpose); err != nil {
			return nil, err
		}
		if err = enqueue(ctx, tx, "lark_authorize", "lark-authorize:"+profile, Data{"connector_id": id, "profile": profile}, 0); err != nil {
			return nil, err
		}
	default:
		return nil, Fail(422, "validation", "请选择授权或断开")
	}
	if err = audit(ctx, tx, a, "lark_collector_"+action, "connectors", id, ""); err != nil {
		return nil, err
	}
	return Data{"status": "accepted", "id": id}, nil
}

func (s *Service) larkHome(profile string) string {
	return filepath.Join(s.Config.DataDir, "lark-profiles", profile)
}

func (s *Service) larkCommand(ctx context.Context, profile, stdin string, output any, args ...string) error {
	if !validID(profile) {
		return Forbidden
	}
	home := s.larkHome(profile)
	if _, err := os.Stat(home); errors.Is(err, os.ErrNotExist) {
		return Fail(422, "lark_auth", "凭据已失效，请在「设置 → lark-cli」重新授权（lark-cli auth login）")
	}
	cmd := exec.CommandContext(ctx, "lark-cli", args...)
	cmd.Dir = home
	cmd.Env = []string{"HOME=" + home, "TZ=UTC", "LARKSUITE_CLI_CONFIG_DIR=" + filepath.Join(home, ".lark-cli"), "LARKSUITE_CLI_NO_UPDATE_NOTIFIER=1", "LARKSUITE_CLI_NO_SKILLS_NOTIFIER=1"}
	cmd.Stdin = strings.NewReader(stdin)
	data, err := cmd.Output()
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			var result struct {
				Error struct{ Type, Subtype string }
			}
			if json.Unmarshal(exit.Stderr, &result) != nil {
				_ = json.Unmarshal(data, &result)
			}
			needsLogin := strings.Contains(string(exit.Stderr), "need_user_authorization") || strings.Contains(string(data), "need_user_authorization")
			if !needsLogin && (result.Error.Subtype == "missing_scope" || result.Error.Type == "permission") {
				return Fail(422, "lark_permission", "飞书操作未获授权，请检查用户权限和群成员身份")
			}
			if exit.ExitCode() == 3 || result.Error.Type == "authentication" || needsLogin {
				return Fail(422, "lark_auth", "用户授权已失效，请在「设置 → lark-cli」重新授权（lark-cli auth login）")
			}
		}
		return Fail(422, "lark_cli", "飞书操作失败，请检查网络、群成员身份与应用权限")
	}
	var result struct {
		OK    *bool
		Error json.RawMessage
	}
	if json.Unmarshal(data, &result) == nil && result.OK != nil && !*result.OK {
		if strings.Contains(string(result.Error), "need_user_authorization") {
			return Fail(422, "lark_auth", "用户授权已失效，请在「设置 → lark-cli」重新授权（lark-cli auth login）")
		}
		return Fail(422, "lark_cli", "飞书操作失败，请检查网络、群成员身份与应用权限")
	}
	if output != nil && json.Unmarshal(data, output) != nil {
		return Fail(422, "lark_output", "飞书 CLI 返回格式异常")
	}
	return nil
}

func (s *Service) larkUser(ctx context.Context, profile, app string, verify bool, required string) (string, error) {
	args := []string{"auth", "status", "--json"}
	if verify {
		args = append(args, "--verify")
	}
	var result Data
	if err := s.larkCommand(ctx, profile, "", &result, args...); err != nil {
		return "", err
	}
	u := Object(Object(result, "identities"), "user")
	if Str(result, "appId") != app || !Bool(u, "available") || !contains([]string{"ready", "needs_refresh"}, Str(u, "status")) || (verify && !Bool(u, "verified")) || u["verified"] == false {
		return "", Fail(422, "lark_auth", "飞书用户身份无效，请重新授权（lark-cli auth login）")
	}
	scopes := strings.Fields(Str(u, "scope"))
	for _, scope := range strings.Fields(required) {
		if !contains(scopes, scope) {
			return "", Fail(422, "lark_auth", "请在飞书开放平台开通用户权限 "+scope+" 并重新授权（lark-cli auth login）")
		}
	}
	return fallback(Str(u, "userName"), Str(u, "openId")), nil
}

func (s *Service) authorizeLark(ctx context.Context, p Data) error {
	profile, coID := Str(p, "profile"), Str(p, "connector_id")
	if !validID(profile) {
		return Forbidden
	}
	var app, purpose string
	err := s.DB.QueryRow(ctx, `SELECT app_id,purpose FROM lark_collector_auth WHERE id=$1 AND connector_id=$2 AND status='starting' AND expires_at>now()`, profile, coID).Scan(&app, &purpose)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	co, sec, err := s.config(ctx, s.DB, coID, "connectors")
	if err != nil {
		return err
	}
	if !larkConnector(co) || Str(co, "app_id") != app || Str(sec, "app_secret") == "" {
		return Conflict
	}
	if _, err = exec.LookPath("lark-cli"); err != nil {
		return Fail(422, "lark_unavailable", "Worker 未安装 lark-cli，请检查部署配置")
	}
	home := s.larkHome(profile)
	if err = os.MkdirAll(home, 0700); err != nil {
		return Fail(422, "lark_storage", "Worker 无法写入飞书授权目录")
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(home)
		}
	}()
	start, stop := context.WithTimeout(ctx, 45*time.Second)
	defer stop()
	if err = s.larkCommand(start, profile, Str(sec, "app_secret")+"\n", nil, "config", "init", "--app-id", app, "--app-secret-stdin", "--brand", Str(co, "provider")); err != nil {
		return Fail(422, "lark_setup", "飞书应用初始化失败，请检查应用凭据与采集目录权限")
	}
	var flow Data
	if err = s.larkCommand(start, profile, "", &flow, "auth", "login", "--scope", larkScopes(purpose), "--no-wait", "--json"); err != nil {
		return Fail(422, "lark_setup", "无法生成授权链接，请检查应用凭据、设备授权设置和网络")
	}
	link, code := Str(flow, "verification_url"), Str(flow, "device_code")
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "https" || u.User != nil || !contains([]string{"accounts.feishu.cn", "accounts.larksuite.com", "open.feishu.cn", "open.larksuite.com", "passport.feishu.cn", "passport.larksuite.com"}, u.Host) || code == "" || Num(flow, "expires_in") <= 0 {
		return Fail(422, "lark_flow", "飞书未返回有效的授权链接")
	}
	sealed, err := s.Vault.Seal([]byte(link), []byte(profile))
	if err != nil {
		return err
	}
	deadline := time.Now().Add(time.Duration(min(Num(flow, "expires_in"), 600)) * time.Second)
	tag, err := s.DB.Exec(ctx, `UPDATE lark_collector_auth SET login_link=$2,status='waiting',expires_at=$3 WHERE id=$1 AND status='starting' AND expires_at>now()`, profile, sealed, deadline)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	poll, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	var login Data
	if err = s.larkCommand(poll, profile, "", &login, "auth", "login", "--device-code", code, "--json"); err != nil {
		return Fail(422, "lark_auth", "授权未完成，请检查授权有效期和应用的用户权限 "+larkScopes(purpose))
	}
	name, err := s.larkUser(ctx, profile, app, true, larkScopes(purpose))
	if err != nil {
		return err
	}
	detail := ""
	if login["refresh_token_issued"] == false {
		detail = "本次授权无法自动续期。请让应用管理员开启刷新用户令牌并发布版本。"
	}
	tag, err = s.DB.Exec(ctx, `UPDATE lark_collector_auth SET status='ready',login_link='',expires_at=NULL,user_name=$2,detail=$3 WHERE id=$1 AND status='waiting' AND expires_at>now()`, profile, name, detail)
	keep = err == nil && tag.RowsAffected() == 1
	return err
}
