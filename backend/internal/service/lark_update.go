package service

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *Service) GetLarkCLI(ctx context.Context, a Actor) (Data, error) {
	if !a.Has("admin") {
		return nil, Forbidden
	}
	row, err := one(ctx, s.DB, `SELECT
		COALESCE((SELECT data-'digest' FROM system_settings WHERE name='lark-cli'),'{}'::jsonb)
		|| COALESCE((SELECT CASE WHEN status IN ('pending','running') THEN jsonb_build_object('pending',replace(kind,'lark_cli_',''))
				WHEN status='failed' THEN jsonb_build_object('error',last_error) ELSE '{}'::jsonb END
			FROM jobs WHERE kind IN ('lark_cli_check','lark_cli_update') ORDER BY created_at DESC LIMIT 1),'{}'::jsonb)`)
	if err != nil {
		return nil, err
	}
	row["can_update"] = row["current_version"] != nil && newerCLI(Str(row, "current_version"), Str(row, "latest_version"))
	return row, nil
}

func (s *Service) ManageLarkCLI(ctx context.Context, tx pgx.Tx, a Actor, b Data) (Data, error) {
	if !a.Has("admin") {
		return nil, Forbidden
	}
	action, target := Str(b, "action"), Str(b, "target_version")
	if !contains([]string{"check", "update"}, action) {
		return nil, Fail(422, "validation", "请选择检查更新或更新")
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('lark-cli',0))"); err != nil {
		return nil, err
	}
	var busy bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT FROM jobs WHERE kind IN ('lark_cli_check','lark_cli_update') AND status IN ('pending','running'))").Scan(&busy); err != nil {
		return nil, err
	}
	if busy {
		return nil, Fail(409, "cli_busy", "已有版本任务正在执行")
	}
	payload := Data{}
	if action == "update" {
		state, err := one(ctx, tx, "SELECT COALESCE((SELECT data FROM system_settings WHERE name='lark-cli'),'{}'::jsonb)")
		if err != nil {
			return nil, err
		}
		if state["current_version"] == nil || target != Str(state, "latest_version") || !newerCLI(Str(state, "current_version"), target) {
			return nil, Fail(409, "cli_version", "可更新版本已变化，请重新检查更新")
		}
		payload["target_version"] = target
	}
	kind := "lark_cli_" + action
	if err := enqueue(ctx, tx, kind, kind+":"+ID(), payload, 0); err != nil {
		return nil, err
	}
	if err := audit(ctx, tx, a, kind, "system_settings", "lark-cli", Str(payload, "target_version")); err != nil {
		return nil, err
	}
	return Data{"status": "accepted"}, nil
}

func saveCLIState(ctx context.Context, q DB, data Data) error {
	_, err := q.Exec(ctx, `INSERT INTO system_settings (name,data) VALUES ('lark-cli',$1)
		ON CONFLICT (name) DO UPDATE SET data=system_settings.data||EXCLUDED.data,updated_at=now()`, JSON(data))
	return err
}

func (s *Service) recordCLI(ctx context.Context) error {
	current, err := installedCLI(ctx, s.cliPath())
	if err != nil {
		return saveCLIState(ctx, s.DB, Data{"current_version": nil, "error": safeError(err)})
	}
	return saveCLIState(ctx, s.DB, Data{"current_version": current, "error": ""})
}

func (s *Service) checkCLI(ctx context.Context, client *http.Client) error {
	if err := s.recordCLI(ctx); err != nil {
		return err
	}
	r, err := latestLarkRelease(ctx, client)
	if err != nil {
		return err
	}
	return s.transaction(ctx, func(tx pgx.Tx) error {
		return saveCLIState(ctx, tx, Data{"latest_version": r.version, "digest": r.digest, "source": r.source, "checked_at": time.Now().UTC()})
	})
}

func (s *Service) updateCLI(ctx context.Context, client *http.Client, target string) error {
	state, err := one(ctx, s.DB, "SELECT data FROM system_settings WHERE name='lark-cli'")
	if err != nil {
		return err
	}
	path := s.cliPath()
	current, err := installedCLI(ctx, path)
	if err != nil {
		return err
	}
	if target != Str(state, "latest_version") || !stableVersion(target) {
		return Conflict
	}
	if current == target {
		return s.recordCLI(ctx)
	}
	if !newerCLI(current, target) {
		return Fail(409, "cli_version", "当前版本更高，已取消更新")
	}
	r := larkRelease{version: target, digest: Str(state, "digest")}
	candidate, err := r.stage(ctx, client, filepath.Dir(path))
	if err != nil {
		return err
	}
	defer os.Remove(candidate)
	if err := verifyCandidate(ctx, candidate, target); err != nil {
		return err
	}
	if !s.cliUse.TryLock() {
		return Fail(409, "cli_busy", "正在授权或同步群消息，请完成后重试更新")
	}
	defer s.cliUse.Unlock()
	return s.transaction(ctx, func(tx pgx.Tx) error {
		v, err := installedCLI(ctx, path)
		if err != nil || v != current {
			return Conflict
		}
		if err := saveCLIState(ctx, tx, Data{"current_version": target, "error": ""}); err != nil {
			return err
		}
		// The candidate and live binary share a filesystem. Keep the live path intact until all checks pass.
		if err := os.Rename(candidate, path); err != nil {
			return Fail(422, "lark_storage", "替换 lark-cli 失败，原版本已保留")
		}
		return nil
	})
}
