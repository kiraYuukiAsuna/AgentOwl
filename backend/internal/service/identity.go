package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *Service) Bootstrap(ctx context.Context) error {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Serialize first-start initialization across API replicas.
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", bootstrapLock); err != nil {
		return err
	}
	var n int
	if e := tx.QueryRow(ctx, "SELECT count(*) FROM principals WHERE active AND (role='admin' OR 'admin'=ANY(roles))").Scan(&n); e != nil {
		return e
	}
	if n > 0 {
		return nil
	}
	if s.Config.BootstrapEmail == "" {
		return errors.New("BOOTSTRAP_EMAIL is required for the first administrator")
	}
	_, e := tx.Exec(ctx, "INSERT INTO principals(id,name,email,role,roles) VALUES($1,$2,$3,'admin',ARRAY['admin']) ON CONFLICT(email) DO NOTHING", ID(), s.Config.BootstrapName, strings.ToLower(s.Config.BootstrapEmail))
	if e != nil {
		return e
	}
	if e = s.bootstrapRuntimeMachine(ctx, tx); e != nil {
		return e
	}
	return tx.Commit(ctx)
}

func actorFrom(m Data) Actor {
	return Actor{ID: Str(m, "id"), Name: Str(m, "name"), Email: Str(m, "email"), Role: Str(m, "role"), Roles: Strings(m, "roles"), ChannelIDs: Strings(m, "channel_ids"), RepositoryIDs: Strings(m, "repository_ids")}
}

func (s *Service) Authenticate(ctx context.Context, cookie string) (Actor, time.Duration, error) {
	if len(cookie) < 30 {
		return Actor{}, 0, Fail(401, "unauthorized", "请先登录")
	}
	idHash := Hash([]byte(cookie))
	m, e := one(ctx, s.DB, `SELECT to_jsonb(p)||jsonb_build_object(
		'csrf_token',s.csrf,
		'session_expires_at',s.expires_at,
		'session_created_at',s.created_at,
		'session_connector_id',s.connector_id,
		'session_has_oauth',(s.oauth_secrets<>''),
		'session_refresh_expires_at',s.refresh_expires_at,
		'auth_settings',COALESCE((SELECT data FROM system_settings WHERE name='auth'),'{}'::jsonb)
	) FROM sessions s JOIN principals p ON p.id=s.principal_id
	 WHERE s.id_hash=$1 AND p.active
	 AND (s.expires_at>now() OR (s.refresh_expires_at IS NOT NULL AND s.refresh_expires_at>now()))
	 AND (s.identity_binding_id='' OR EXISTS(SELECT 1 FROM configs b WHERE b.id::text=s.identity_binding_id AND b.kind='identity-bindings' AND b.data->>'principal_id'=p.id::text AND COALESCE(b.data->>'enabled','true')<>'false'
	 AND EXISTS(SELECT 1 FROM configs c WHERE c.kind='connectors' AND c.data->>'provider'=b.data->>'provider' AND c.data->>'app_id'=b.data->>'app_id' AND c.data->>'user_login_enabled'='true' AND COALESCE(c.data->>'enabled','true')<>'false' AND COALESCE(c.data->>'status','') NOT IN ('disabled','revoked'))))`, idHash)
	if e != nil {
		return Actor{}, 0, Fail(401, "unauthorized", "登录已失效，请重新登录")
	}
	now := time.Now()
	expiresAt, _ := time.Parse(time.RFC3339Nano, Str(m, "session_expires_at"))
	createdAt, _ := time.Parse(time.RFC3339Nano, Str(m, "session_created_at"))
	refreshExpiresAt, _ := time.Parse(time.RFC3339Nano, Str(m, "session_refresh_expires_at"))
	ttls := authTokenTTLsFromData(Object(m, "auth_settings"))
	if !createdAt.IsZero() && !now.Before(createdAt.Add(ttls.Refresh)) {
		return Actor{}, 0, Fail(401, "unauthorized", "登录已失效，请重新登录")
	}
	hasOAuth := Bool(m, "session_has_oauth")
	connectorID := Str(m, "session_connector_id")
	if !expiresAt.IsZero() && now.Before(expiresAt) {
		a := actorFrom(m)
		a.CSRF = Str(m, "csrf_token")
		if !hasOAuth {
			ttl := ttls.Access
			if expiresAt.Sub(now) < ttl/2 {
				base := createdAt
				if base.IsZero() {
					base = now
				}
				maxEnd := base.Add(ttls.Refresh)
				next := now.Add(ttl)
				if next.After(maxEnd) {
					next = maxEnd
				}
				minStep := time.Minute
				if ttl/10 < minStep {
					minStep = ttl / 10
				}
				if next.After(expiresAt.Add(minStep)) {
					if _, updErr := s.DB.Exec(ctx, "UPDATE sessions SET expires_at=$2 WHERE id_hash=$1 AND expires_at<$2", idHash, next); updErr == nil {
						return a, next.Sub(now), nil
					}
				}
			}
		}
		return a, 0, nil
	}
	if hasOAuth && connectorID != "" && !refreshExpiresAt.IsZero() && now.Before(refreshExpiresAt) {
		return s.refreshLarkSession(ctx, idHash)
	}
	return Actor{}, 0, Fail(401, "unauthorized", "登录已失效，请重新登录")
}

func authenticate(ctx context.Context, q DB, cookie string) (Actor, error) {
	if len(cookie) < 30 {
		return Actor{}, Fail(401, "unauthorized", "请先登录")
	}
	m, e := one(ctx, q, `SELECT to_jsonb(p)||jsonb_build_object('csrf_token',s.csrf) FROM sessions s JOIN principals p ON p.id=s.principal_id WHERE s.id_hash=$1 AND s.expires_at>now() AND p.active
	 AND (s.identity_binding_id='' OR EXISTS(SELECT 1 FROM configs b WHERE b.id::text=s.identity_binding_id AND b.kind='identity-bindings' AND b.data->>'principal_id'=p.id::text AND COALESCE(b.data->>'enabled','true')<>'false'
	 AND EXISTS(SELECT 1 FROM configs c WHERE c.kind='connectors' AND c.data->>'provider'=b.data->>'provider' AND c.data->>'app_id'=b.data->>'app_id' AND c.data->>'user_login_enabled'='true' AND COALESCE(c.data->>'enabled','true')<>'false' AND COALESCE(c.data->>'status','') NOT IN ('disabled','revoked'))))`, Hash([]byte(cookie)))
	if e != nil {
		return Actor{}, Fail(401, "unauthorized", "登录已失效，请重新登录")
	}
	a := actorFrom(m)
	a.CSRF = Str(m, "csrf_token")
	return a, nil
}

func (s *Service) Me(ctx context.Context, a Actor) (Data, error) {
	m, e := one(ctx, s.DB, "SELECT to_jsonb(p) FROM principals p WHERE id=$1", a.ID)
	if e == nil {
		m["csrf_token"] = a.CSRF
	}
	return m, e
}

func (s *Service) SaveProfile(ctx context.Context, tx pgx.Tx, a Actor, b Data) (Data, error) {
	m, e := locked(ctx, tx, "principals", a.ID)
	if e != nil {
		return nil, e
	}
	if e = checkVersion(m, b); e != nil {
		return nil, e
	}
	name := strings.TrimSpace(Str(b, "name"))
	if name == "" || len([]rune(name)) > 200 {
		return nil, Fail(422, "validation", "请输入 1–200 字的昵称")
	}
	if _, e = tx.Exec(ctx, "UPDATE principals SET name=$2,version=version+1,updated_at=now() WHERE id=$1", a.ID, name); e != nil {
		return nil, e
	}
	if e = audit(ctx, tx, a, "save_profile", "principals", a.ID, ""); e != nil {
		return nil, e
	}
	m, e = one(ctx, tx, "SELECT to_jsonb(p) FROM principals p WHERE id=$1", a.ID)
	if e == nil {
		m["csrf_token"] = a.CSRF
	}
	return m, e
}

func (s *Service) newSession(ctx context.Context, id string) (Data, string, error) {
	ttls, e := s.readAuthTokenTTLs(ctx, s.DB)
	if e != nil {
		return nil, "", e
	}
	token, csrf := Token(), Token()
	_, e = s.DB.Exec(ctx, "INSERT INTO sessions(id_hash,principal_id,csrf,expires_at) VALUES($1,$2,$3,$4)", Hash([]byte(token)), id, csrf, time.Now().Add(ttls.Access))
	if e != nil {
		return nil, "", e
	}
	m, e := one(ctx, s.DB, "SELECT to_jsonb(p) FROM principals p WHERE id=$1", id)
	if e != nil {
		return nil, "", e
	}
	m["csrf_token"] = csrf
	return m, token, nil
}

func (s *Service) Logout(ctx context.Context, token string) error {
	_, e := s.DB.Exec(ctx, "DELETE FROM sessions WHERE id_hash=$1", Hash([]byte(token)))
	return e
}
