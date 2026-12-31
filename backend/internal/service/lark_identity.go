package service

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"

	"agentowl/backend/internal/integration"
	"github.com/jackc/pgx/v5"
	"golang.org/x/oauth2"
)

type LarkLoginResult struct {
	Token        string
	CookieMaxAge time.Duration
	Binding      bool
	NextPath     string
}

type sessionOAuthSecrets struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

func sessionLockKey(idHash string) int64 {
	sum := sha256.Sum256([]byte("session-refresh:" + idHash))
	return int64(binary.BigEndian.Uint64(sum[:8]))
}

func safeNextPath(raw string) string {
	v := strings.TrimSpace(raw)
	if v == "" || len(v) > 512 || !strings.HasPrefix(v, "/") || strings.HasPrefix(v, "//") || strings.Contains(v, "\\") {
		return ""
	}
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return ""
		}
	}
	if v == "/login" || strings.HasPrefix(v, "/login?") || strings.HasPrefix(v, "/login/") || v == "/auth" || strings.HasPrefix(v, "/auth/") || strings.HasPrefix(v, "/auth?") {
		return ""
	}
	return v
}

func validAutoProvisionEmail(raw string) string {
	v := strings.ToLower(strings.TrimSpace(raw))
	if v == "" || len(v) > 200 || strings.Count(v, "@") != 1 {
		return ""
	}
	for _, r := range v {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return ""
		}
	}
	local, domain, ok := strings.Cut(v, "@")
	if !ok || local == "" || domain == "" || !strings.Contains(domain, ".") {
		return ""
	}
	return v
}

func syntheticLarkEmail(provider, openID string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(openID) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	local := b.String()
	if local == "" {
		local = Hash([]byte(openID))[:16]
	}
	if len(local) > 120 {
		local = local[:120]
	}
	domain := "feishu.local"
	if provider == "lark" {
		domain = "lark.local"
	}
	return local + "@" + domain
}

func larkTokenTTLs(tok integration.LarkOAuthToken, cfg authTokenTTLs) (time.Duration, time.Duration) {
	accessTTL := 2 * time.Hour
	if tok.ExpiresIn > 0 {
		accessTTL = time.Duration(tok.ExpiresIn) * time.Second
	}
	if accessTTL > cfg.Access {
		accessTTL = cfg.Access
	}
	if accessTTL < 5*time.Minute {
		accessTTL = 5 * time.Minute
	}
	refreshTTL := cfg.Refresh
	if tok.RefreshExpiresIn > 0 {
		upstreamRefresh := time.Duration(tok.RefreshExpiresIn) * time.Second
		if upstreamRefresh < refreshTTL {
			refreshTTL = upstreamRefresh
		}
	}
	if refreshTTL < accessTTL {
		refreshTTL = accessTTL
	}
	return accessTTL, refreshTTL
}

func (s *Service) LarkLoginApps(ctx context.Context) ([]Data, error) {
	return many(ctx, s.DB, `SELECT jsonb_build_object('id',id,'name',name,'provider',data->>'provider') FROM configs
	 WHERE kind='connectors' AND data->>'provider' IN ('feishu','lark') AND data->>'user_login_enabled'='true'
	 AND COALESCE(data->>'enabled','true')<>'false' AND COALESCE(data->>'status','') NOT IN ('disabled','revoked') AND secrets<>'' ORDER BY name,id`)
}

func (s *Service) MyIdentities(ctx context.Context, a Actor) (Data, error) {
	bindings, err := many(ctx, s.DB, `SELECT data-'tenant_id'||jsonb_build_object('id',id,'version',version) FROM configs WHERE kind='identity-bindings' AND data->>'principal_id'=$1 ORDER BY name,id`, a.ID)
	if err != nil {
		return nil, err
	}
	apps, err := s.LarkLoginApps(ctx)
	return Data{"items": bindings, "apps": apps, "redirect_uri": s.Config.PublicURL + "/auth/lark/callback"}, err
}

// The same app-scoped mapping is used for login, message context and card actions.
func resolvePlatformIdentity(ctx context.Context, q DB, provider, appID, subject string) (Actor, string, error) {
	if appID == "" || subject == "" || !contains([]string{"feishu", "lark"}, provider) {
		return Actor{}, "", NotFound
	}
	rows, err := many(ctx, q, `SELECT to_jsonb(p)||jsonb_build_object('binding_id',c.id) FROM configs c JOIN principals p ON p.id::text=c.data->>'principal_id'
	 WHERE c.kind='identity-bindings' AND c.data->>'provider'=$1 AND c.data->>'app_id'=$2 AND c.data->>'subject_id'=$3
	 AND COALESCE(c.data->>'enabled','true')<>'false' AND p.active`, provider, appID, subject)
	if err != nil {
		return Actor{}, "", err
	}
	if len(rows) != 1 {
		return Actor{}, "", NotFound
	}
	return actorFrom(rows[0]), Str(rows[0], "binding_id"), nil
}

func validateIdentityBinding(ctx context.Context, q DB, id string, b Data) error {
	var active, duplicate bool
	if err := q.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM principals WHERE id::text=$1 AND active)", Str(b, "principal_id")).Scan(&active); err != nil {
		return err
	}
	if !active {
		return Fail(422, "invalid_member", "请选择已启用的成员")
	}
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configs WHERE kind='identity-bindings' AND id::text<>$1
	 AND data->>'provider'=$2 AND data->>'app_id'=$3 AND (data->>'subject_id'=$4 OR data->>'principal_id'=$5))`, id, Str(b, "provider"), Str(b, "app_id"), Str(b, "subject_id"), Str(b, "principal_id")).Scan(&duplicate); err != nil {
		return err
	}
	if duplicate {
		return Fail(409, "identity_already_bound", "此飞书账号或团队成员已绑定，请先解除原绑定")
	}
	return nil
}

func (s *Service) LarkLoginStart(ctx context.Context, connectorID string, a Actor, session, nextPath string) (string, string, error) {
	if !validID(connectorID) {
		return "", "", NotFound
	}
	_, c, err := s.supportLark(ctx, s.DB, connectorID)
	if err != nil {
		return "", "", err
	}
	if connectorDisabled(c) || !Bool(c, "user_login_enabled") {
		return "", "", Fail(409, "lark_login_disabled", "此应用尚未启用飞书登录")
	}
	if a.ID != "" {
		current, _, e := s.Authenticate(ctx, session)
		if e != nil || current.ID != a.ID {
			return "", "", Forbidden
		}
		nextPath = ""
	} else {
		nextPath = safeNextPath(nextPath)
	}
	state, verifier := Token(), oauth2.GenerateVerifier()
	sessionHash := ""
	if a.ID != "" {
		sessionHash = Hash([]byte(session))
	}
	_, err = s.DB.Exec(ctx, `INSERT INTO lark_login_transactions(state_hash,verifier,connector_id,connector_version,principal_id,session_hash,next_path,expires_at) VALUES($1,$2,$3,$4,$5,$6,$7,now()+interval '10 minutes')`, Hash([]byte(state)), verifier, connectorID, Num(c, "version"), a.ID, sessionHash, nextPath)
	if err != nil {
		return "", "", err
	}
	authorize := "https://accounts.feishu.cn/open-apis/authen/v1/authorize"
	if Str(c, "provider") == "lark" {
		authorize = "https://accounts.larksuite.com/open-apis/authen/v1/authorize"
	}
	var scopes []string
	if a.ID == "" && Bool(c, "oauth_offline_access") {
		scopes = []string{"offline_access"}
	}
	config := oauth2.Config{ClientID: Str(c, "app_id"), RedirectURL: s.Config.PublicURL + "/auth/lark/callback", Endpoint: oauth2.Endpoint{AuthURL: authorize}, Scopes: scopes}
	return config.AuthCodeURL(state, oauth2.S256ChallengeOption(verifier)), state, nil
}

func (s *Service) LarkLoginFinish(ctx context.Context, state, code, session string) (LarkLoginResult, error) {
	invalid := Fail(401, "invalid_login", "飞书授权已失效，请重新操作")
	if len(state) < 30 {
		return LarkLoginResult{}, invalid
	}
	// Consume once even if exchanging the code or saving the binding fails.
	m, err := one(ctx, s.DB, `DELETE FROM lark_login_transactions WHERE state_hash=$1 AND expires_at>now() RETURNING to_jsonb(lark_login_transactions)`, Hash([]byte(state)))
	if err != nil {
		if errors.Is(err, NotFound) {
			err = invalid
		}
		return LarkLoginResult{}, err
	}
	binding := Str(m, "principal_id") != ""
	res := LarkLoginResult{Binding: binding, NextPath: safeNextPath(Str(m, "next_path"))}
	if binding {
		a, _, e := s.Authenticate(ctx, session)
		if e != nil || a.ID != Str(m, "principal_id") || Hash([]byte(session)) != Str(m, "session_hash") {
			return res, invalid
		}
	}
	cli, c, err := s.supportLark(ctx, s.DB, Str(m, "connector_id"))
	if err != nil {
		return res, err
	}
	if connectorDisabled(c) || !Bool(c, "user_login_enabled") || Num(c, "version") != Num(m, "connector_version") {
		return res, invalid
	}
	identity, err := cli.LoginIdentity(ctx, code, s.Config.PublicURL+"/auth/lark/callback", Str(m, "verifier"))
	if err != nil {
		return res, Fail(401, "lark_login_failed", "授权失败")
	}
	err = s.transaction(ctx, func(tx pgx.Tx) error {
		if e := lockExecutionSettings(ctx, tx); e != nil {
			return e
		}
		current, e := locked(ctx, tx, "configs", Str(c, "id"))
		if e != nil {
			return e
		}
		if Num(current, "version") != Num(m, "connector_version") {
			return invalid
		}
		provider, appID := Str(c, "provider"), Str(c, "app_id")
		a, bindingID, resolveErr := resolvePlatformIdentity(ctx, tx, provider, appID, identity.OpenID)
		if resolveErr != nil && !errors.Is(resolveErr, NotFound) {
			return resolveErr
		}
		if binding {
			currentActor, e := authenticate(ctx, tx, session)
			if e != nil || currentActor.ID != Str(m, "principal_id") {
				return invalid
			}
			if resolveErr == nil && a.ID != Str(m, "principal_id") {
				return Fail(409, "identity_already_bound", "此飞书账号已绑定其他成员")
			}
			p, e := one(ctx, tx, "SELECT to_jsonb(p) FROM principals p WHERE id::text=$1 AND active", Str(m, "principal_id"))
			if e != nil {
				return e
			}
			a = actorFrom(p)
			b := Data{"principal_id": a.ID, "provider": provider, "app_id": appID, "subject_id": identity.OpenID, "display_name": identity.Name, "verified_at": time.Now().UTC().Format(time.RFC3339), "enabled": true}
			if e = validateIdentityBinding(ctx, tx, bindingID, b); e != nil {
				return e
			}
			name := strings.Join([]string{provider, appID, identity.OpenID}, ":")
			if bindingID == "" {
				bindingID = ID()
				_, e = tx.Exec(ctx, "INSERT INTO configs(id,kind,name,data) VALUES($1,'identity-bindings',$2,$3)", bindingID, name, JSON(b))
			} else {
				_, e = tx.Exec(ctx, "UPDATE configs SET data=$2,version=version+1,updated_at=now() WHERE id=$1", bindingID, JSON(b))
			}
			if e != nil {
				return e
			}
			if _, e = tx.Exec(ctx, "INSERT INTO config_versions(config_id,version,data,actor_id) SELECT id,version,data,$2 FROM configs WHERE id=$1", bindingID, a.ID); e != nil {
				return e
			}
			return audit(ctx, tx, a, "bind_identity", "identity-bindings", bindingID, "")
		}
		if resolveErr != nil {
			var existingBinding bool
			if e = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configs WHERE kind='identity-bindings' AND data->>'provider'=$1 AND data->>'app_id'=$2 AND data->>'subject_id'=$3)`, provider, appID, identity.OpenID).Scan(&existingBinding); e != nil {
				return e
			}
			if existingBinding {
				return Fail(403, "identity_disabled", "你的账号或飞书登录权限已停用，请联系管理员")
			}
			if expectedTenant := strings.TrimSpace(Str(c, "tenant_id")); expectedTenant != "" && identity.TenantKey != "" && identity.TenantKey != expectedTenant {
				return Fail(403, "tenant_mismatch", "当前飞书账号不属于允许登录的企业租户")
			}
			displayName := strings.TrimSpace(identity.Name)
			if displayName == "" {
				displayName = identity.OpenID
			}
			if runes := []rune(displayName); len(runes) > 200 {
				displayName = string(runes[:200])
			}
			email := validAutoProvisionEmail(fallback(identity.EnterpriseEmail, identity.Email))
			// Members provisioned ahead of their first Lark login (the BOOTSTRAP_EMAIL
			// administrator, or accounts created in settings) have no binding yet. Let them
			// claim the account by email so their existing role is kept instead of being
			// shadowed by a fresh viewer; this is also the only path to the first admin.
			principalID := ""
			if email != "" {
				if e = tx.QueryRow(ctx, `SELECT id::text FROM principals WHERE active AND lower(email)=$1
				 AND NOT EXISTS(SELECT 1 FROM configs b WHERE b.kind='identity-bindings' AND b.data->>'principal_id'=principals.id::text) ORDER BY created_at LIMIT 1`, email).Scan(&principalID); e != nil && !errors.Is(e, pgx.ErrNoRows) {
					return e
				}
			}
			bindingID = ID()
			action, target, targetID := "claim_identity", "identity-bindings", bindingID
			if principalID != "" {
				p, e := one(ctx, tx, "SELECT to_jsonb(p) FROM principals p WHERE id::text=$1", principalID)
				if e != nil {
					return e
				}
				a = actorFrom(p)
			} else {
				var taken bool
				if email != "" {
					if e = tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM principals WHERE email=$1)", email).Scan(&taken); e != nil {
						return e
					}
				}
				if email == "" || taken {
					email = syntheticLarkEmail(provider, identity.OpenID)
				}
				principalID = ID()
				if _, e = tx.Exec(ctx, "INSERT INTO principals(id,name,email,roles,active) VALUES($1,$2,$3,ARRAY['viewer'],true)", principalID, displayName, email); e != nil {
					return e
				}
				a = Actor{ID: principalID, Name: displayName, Email: email, Roles: []string{"viewer"}}
				action, target = "auto_provision", "principals"
				targetID = principalID
			}
			b := Data{"principal_id": principalID, "provider": provider, "app_id": appID, "subject_id": identity.OpenID, "display_name": displayName, "verified_at": time.Now().UTC().Format(time.RFC3339), "enabled": true}
			name := strings.Join([]string{provider, appID, identity.OpenID}, ":")
			if _, e = tx.Exec(ctx, "INSERT INTO configs(id,kind,name,data) VALUES($1,'identity-bindings',$2,$3)", bindingID, name, JSON(b)); e != nil {
				return e
			}
			if _, e = tx.Exec(ctx, "INSERT INTO config_versions(config_id,version,data,actor_id) SELECT id,version,data,$2 FROM configs WHERE id=$1", bindingID, principalID); e != nil {
				return e
			}
			if e = audit(ctx, tx, a, action, target, targetID, ""); e != nil {
				return e
			}
		}
		ttls, ttlErr := s.readAuthTokenTTLs(ctx, tx)
		if ttlErr != nil {
			return ttlErr
		}
		token := Token()
		idHash := Hash([]byte(token))
		csrf := Token()
		now := time.Now()
		connectorID := Str(c, "id")
		if identity.Token.RefreshToken != "" {
			accessTTL, refreshTTL := larkTokenTTLs(identity.Token, ttls)
			sealed, sealErr := s.Vault.Seal(JSON(sessionOAuthSecrets{
				AccessToken:  identity.Token.AccessToken,
				RefreshToken: identity.Token.RefreshToken,
			}), []byte("sessions:"+idHash))
			if sealErr != nil {
				return sealErr
			}
			if _, e = tx.Exec(ctx, "INSERT INTO sessions(id_hash,principal_id,csrf,expires_at,identity_binding_id,connector_id,oauth_secrets,refresh_expires_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8)", idHash, a.ID, csrf, now.Add(accessTTL), bindingID, connectorID, sealed, now.Add(refreshTTL)); e != nil {
				return e
			}
			res.CookieMaxAge = refreshTTL
		} else {
			ttl := ttls.Access
			if _, e = tx.Exec(ctx, "INSERT INTO sessions(id_hash,principal_id,csrf,expires_at,identity_binding_id,connector_id) VALUES($1,$2,$3,$4,$5,$6)", idHash, a.ID, csrf, now.Add(ttl), bindingID, connectorID); e != nil {
				return e
			}
			res.CookieMaxAge = ttl
		}
		res.Token = token
		return audit(ctx, tx, a, "login", "identity-bindings", bindingID, "")
	})
	if err != nil {
		res.Token = ""
		res.CookieMaxAge = 0
	}
	return res, err
}

func (s *Service) refreshLarkSession(ctx context.Context, idHash string) (Actor, time.Duration, error) {
	tx, err := s.DB.Begin(ctx)
	if err != nil {
		return Actor{}, 0, err
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", sessionLockKey(idHash)); err != nil {
		return Actor{}, 0, err
	}
	m, err := one(ctx, tx, `SELECT to_jsonb(p)||jsonb_build_object(
		'csrf_token',s.csrf,
		'session_created_at',s.created_at,
		'session_expires_at',s.expires_at,
		'session_refresh_expires_at',s.refresh_expires_at,
		'session_connector_id',s.connector_id,
		'session_oauth_secrets',s.oauth_secrets,
		'auth_settings',COALESCE((SELECT data FROM system_settings WHERE name='auth'),'{}'::jsonb)
	) FROM sessions s JOIN principals p ON p.id=s.principal_id
	 WHERE s.id_hash=$1 AND p.active
	`+sessionBindingValid+`
	 FOR UPDATE OF s`, idHash)
	if err != nil {
		return Actor{}, 0, Fail(401, "unauthorized", "登录已失效，请重新登录")
	}
	a := actorFrom(m)
	a.CSRF = Str(m, "csrf_token")
	now := time.Now()
	createdAt, _ := time.Parse(time.RFC3339Nano, Str(m, "session_created_at"))
	expiresAt, _ := time.Parse(time.RFC3339Nano, Str(m, "session_expires_at"))
	refreshExpiresAt, _ := time.Parse(time.RFC3339Nano, Str(m, "session_refresh_expires_at"))
	ttls := authTokenTTLsFromData(Object(m, "auth_settings"))
	if !createdAt.IsZero() && !now.Before(createdAt.Add(ttls.Refresh)) {
		_, _ = tx.Exec(ctx, "DELETE FROM sessions WHERE id_hash=$1", idHash)
		_ = tx.Commit(ctx)
		return Actor{}, 0, Fail(401, "unauthorized", "登录已失效，请重新登录")
	}
	if !expiresAt.IsZero() && now.Before(expiresAt) {
		cookieTTL := expiresAt.Sub(now)
		if !refreshExpiresAt.IsZero() && refreshExpiresAt.After(expiresAt) {
			cookieTTL = refreshExpiresAt.Sub(now)
		}
		if err = tx.Commit(ctx); err != nil {
			return Actor{}, 0, err
		}
		return a, cookieTTL, nil
	}
	connectorID := Str(m, "session_connector_id")
	sealed := Str(m, "session_oauth_secrets")
	if connectorID == "" || sealed == "" || refreshExpiresAt.IsZero() || !now.Before(refreshExpiresAt) {
		_, _ = tx.Exec(ctx, "DELETE FROM sessions WHERE id_hash=$1", idHash)
		_ = tx.Commit(ctx)
		return Actor{}, 0, Fail(401, "unauthorized", "登录已失效，请重新登录")
	}
	plain, err := s.Vault.Open(sealed, []byte("sessions:"+idHash))
	if err != nil {
		_, _ = tx.Exec(ctx, "DELETE FROM sessions WHERE id_hash=$1", idHash)
		_ = tx.Commit(ctx)
		return Actor{}, 0, Fail(401, "unauthorized", "登录已失效，请重新登录")
	}
	var creds sessionOAuthSecrets
	if json.Unmarshal(plain, &creds) != nil || creds.RefreshToken == "" {
		_, _ = tx.Exec(ctx, "DELETE FROM sessions WHERE id_hash=$1", idHash)
		_ = tx.Commit(ctx)
		return Actor{}, 0, Fail(401, "unauthorized", "登录已失效，请重新登录")
	}
	cli, c, err := s.supportLark(ctx, tx, connectorID)
	if err != nil || connectorDisabled(c) || !Bool(c, "user_login_enabled") {
		_, _ = tx.Exec(ctx, "DELETE FROM sessions WHERE id_hash=$1", idHash)
		_ = tx.Commit(ctx)
		return Actor{}, 0, Fail(401, "unauthorized", "登录已失效，请重新登录")
	}
	refreshCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	tok, err := cli.RefreshUserToken(refreshCtx, creds.RefreshToken)
	if err != nil {
		if errors.Is(err, integration.ErrOAuthTokenInvalid) {
			_, _ = tx.Exec(ctx, "DELETE FROM sessions WHERE id_hash=$1", idHash)
			_ = tx.Commit(ctx)
			return Actor{}, 0, Fail(401, "unauthorized", "飞书登录授权已失效，请重新登录")
		}
		return Actor{}, 0, Fail(503, "identity_unavailable", "飞书身份服务暂时不可用，请稍后重试")
	}
	accessTTL, refreshTTL := larkTokenTTLs(tok, ttls)
	nextRefreshToken := fallback(tok.RefreshToken, creds.RefreshToken)
	nextExpiresAt := now.Add(accessTTL)
	nextRefreshExpiresAt := refreshExpiresAt
	if tok.RefreshExpiresIn > 0 {
		nextRefreshExpiresAt = now.Add(refreshTTL)
	}
	if !createdAt.IsZero() {
		maxEnd := createdAt.Add(ttls.Refresh)
		if nextRefreshExpiresAt.After(maxEnd) {
			nextRefreshExpiresAt = maxEnd
		}
		if nextExpiresAt.After(maxEnd) {
			nextExpiresAt = maxEnd
		}
	}
	if nextRefreshExpiresAt.Before(nextExpiresAt) {
		nextRefreshExpiresAt = nextExpiresAt
	}
	nextSealed, err := s.Vault.Seal(JSON(sessionOAuthSecrets{
		AccessToken:  tok.AccessToken,
		RefreshToken: nextRefreshToken,
	}), []byte("sessions:"+idHash))
	if err != nil {
		return Actor{}, 0, err
	}
	if _, err = tx.Exec(ctx, "UPDATE sessions SET expires_at=$2, refresh_expires_at=$3, oauth_secrets=$4 WHERE id_hash=$1", idHash, nextExpiresAt, nextRefreshExpiresAt, nextSealed); err != nil {
		return Actor{}, 0, err
	}
	if err = tx.Commit(ctx); err != nil {
		return Actor{}, 0, err
	}
	return a, nextRefreshExpiresAt.Sub(now), nil
}

func (s *Service) UnbindIdentity(ctx context.Context, tx pgx.Tx, a Actor, id string, b Data) (Data, error) {
	if err := lockExecutionSettings(ctx, tx); err != nil {
		return nil, err
	}
	m, err := locked(ctx, tx, "configs", id)
	if err != nil {
		return nil, err
	}
	if Str(m, "kind") != "identity-bindings" || Str(Object(m, "data"), "principal_id") != a.ID {
		return nil, NotFound
	}
	if err = checkVersion(m, b); err != nil {
		return nil, err
	}
	var alternative bool
	if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM configs b WHERE b.kind='identity-bindings' AND b.id::text<>$2 AND b.data->>'principal_id'=$1 AND COALESCE(b.data->>'enabled','true')<>'false' AND EXISTS(SELECT 1 FROM configs c WHERE c.kind='connectors' AND c.data->>'provider'=b.data->>'provider' AND c.data->>'app_id'=b.data->>'app_id' AND c.data->>'user_login_enabled'='true' AND COALESCE(c.data->>'enabled','true')<>'false' AND COALESCE(c.data->>'status','') NOT IN ('disabled','revoked')))`, a.ID, id).Scan(&alternative); err != nil {
		return nil, err
	}
	if !alternative {
		return nil, Fail(409, "last_login_method", "这是你唯一的登录方式，请先绑定其他飞书应用后再解绑")
	}
	if _, err = tx.Exec(ctx, "DELETE FROM sessions WHERE identity_binding_id=$1", id); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, "DELETE FROM config_versions WHERE config_id=$1", id); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, "DELETE FROM configs WHERE id=$1", id); err != nil {
		return nil, err
	}
	if err = audit(ctx, tx, a, "unbind_identity", "identity-bindings", id, ""); err != nil {
		return nil, err
	}
	return Data{"status": "unbound"}, nil
}
