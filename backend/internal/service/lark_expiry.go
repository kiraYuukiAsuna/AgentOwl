package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Only a previously usable session can expire. Parallel failures share one notice.
func expireLark(ctx context.Context, tx pgx.Tx, profile, reason string) error {
	tag, err := tx.Exec(ctx, `UPDATE lark_collector_auth SET status='failed',detail=$2 WHERE id=$1 AND status='ready'`, profile, reason)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return enqueue(ctx, tx, "lark_auth_notice", "lark-auth-notice:"+profile, Data{"profile": profile}, 0)
}

func (s *Service) checkLarkSessions(ctx context.Context) error {
	rows, err := many(ctx, s.DB, `SELECT jsonb_build_object('id',id,'app',app_id,'purpose',purpose) FROM lark_collector_auth WHERE status='ready'`)
	if err != nil {
		return err
	}
	for _, row := range rows {
		profile := Str(row, "id")
		release, e := s.runtimeEvaluationLock(ctx, "lark-profile:"+profile)
		if e != nil {
			var se *Error
			if errors.As(e, &se) && se.Code == "source_pending" {
				continue
			}
			return e
		}
		s.cliUse.RLock()
		check, cancel := context.WithTimeout(ctx, 15*time.Second)
		_, e = s.larkUser(check, profile, Str(row, "app"), false, larkScopes(Str(row, "purpose")))
		cancel()
		s.cliUse.RUnlock()
		release()
		var se *Error
		if errors.As(e, &se) && se.Code == "lark_auth" {
			if err := s.transaction(ctx, func(tx pgx.Tx) error { return expireLark(ctx, tx, profile, safeError(e)) }); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) notifyLarkExpired(ctx context.Context, profile string) error {
	return s.transaction(ctx, func(tx pgx.Tx) error {
		var connector, purpose, name string
		err := tx.QueryRow(ctx, `SELECT a.connector_id,a.purpose,c.name FROM lark_collector_auth a JOIN configs c ON c.id=a.connector_id WHERE a.id=$1 AND a.status='failed' FOR SHARE OF a`, profile).Scan(&connector, &purpose, &name)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var channel string
		err = tx.QueryRow(ctx, `SELECT c.id FROM configs r JOIN configs c ON c.id::text=r.data->>'channel_id' AND c.kind='channels'
  JOIN configs co ON co.id::text=c.data->>'connector_id' AND co.kind='connectors'
  WHERE r.kind='owner-routes' AND r.data->>'enabled'='true' AND r.data->>'module' IN ('lark-cli','*')
  AND c.data->>'enabled'='true' AND c.data->>'visibility'='internal' AND COALESCE(c.data->>'private','false')='false'
  AND co.data->>'provider' IN ('lark','feishu') AND COALESCE(co.data->>'enabled','true')='true'
  AND COALESCE(co.data->>'status','') NOT IN ('disabled','revoked') ORDER BY (r.data->>'module'='lark-cli') DESC,r.id LIMIT 1`).Scan(&channel)
		if errors.Is(err, pgx.ErrNoRows) {
			return Fail(422, "notification_unrouted", "请为 lark-cli 或默认值班路由配置启用的内部飞书群")
		}
		if err != nil {
			return err
		}
		ch, _, err := s.config(ctx, tx, channel, "channels")
		if err != nil {
			return err
		}
		co, _, err := s.config(ctx, tx, Str(ch, "connector_id"), "connectors")
		if err != nil {
			return err
		}
		if !larkGroup(ch) || !larkConnector(co) {
			return Fail(422, "notification_unrouted", "请检查内部通知群和应用配置")
		}
		body := "lark-cli 用户登录已失效\n" + name + " 的群消息同步已暂停，请管理员重新授权采集账号。"
		if purpose == "reply" {
			body = "lark-cli 用户登录已失效\n" + name + " 的个人回复授权已失效，请对应管理员重新授权。"
		}
		request := Data{"body": body, "card_nonce": Token(), "lark_url": strings.TrimRight(s.Config.PublicURL, "/") + "/settings/lark-cli?connector=" + connector}
		target := Data{"channel_id": channel, "channel_version": Num(ch, "version"), "connector_id": Str(co, "id"), "connector_version": Num(co, "version"), "external_id": Str(ch, "external_id")}
		id := ID()
		tag, err := tx.Exec(ctx, `INSERT INTO external_operations(id,kind,subject_id,dedupe_key,target,request) VALUES($1,'notify',$2,$3,$4,$5) ON CONFLICT(dedupe_key) DO NOTHING`, id, connector, "lark-auth-expired:"+Hash([]byte(profile)), JSON(target), JSON(request))
		if err != nil || tag.RowsAffected() == 0 {
			return err
		}
		return enqueue(ctx, tx, "dispatch_external", "dispatch:"+id, Data{"operation_id": id}, 0)
	})
}
