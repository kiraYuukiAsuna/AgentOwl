package service

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"github.com/jackc/pgx/v5"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func identityFixture(t *testing.T, s *Service, onIdentity ...func()) (string, *atomic.Int64) {
	t.Helper()
	calls := &atomic.Int64{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		switch r.URL.Path {
		case "/open-apis/authen/v2/oauth/token":
			var b Data
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			if Str(b, "client_id") != "cli_login" || Str(b, "client_secret") != "test-only-secret" || Str(b, "redirect_uri") != s.Config.PublicURL+"/auth/lark/callback" || len(Str(b, "code_verifier")) < 43 {
				t.Error("invalid code exchange")
				w.WriteHeader(400)
				return
			}
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "access_token": "test-only-user-token", "refresh_token": "must-not-persist-plain"})
		case "/open-apis/authen/v1/user_info":
			for _, hook := range onIdentity {
				hook()
			}
			if r.Header.Get("Authorization") != "Bearer test-only-user-token" {
				t.Error("wrong user token")
			}
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"open_id": "ou_person", "name": "飞书成员", "tenant_key": "tenant_other"}})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(server.Close)
	id := supportConfig(t, s, "connectors", Data{"provider": "feishu", "app_id": "cli_login", "name": "团队飞书", "user_login_enabled": true, "base_url": server.URL}, Data{"app_secret": "test-only-secret"})
	return id, calls
}

func TestLarkBindLoginAndUnbind(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()
	// Give the admin a primary Feishu binding so a secondary binding can be safely unbound.
	supportConfig(t, s, "connectors", Data{"provider": "feishu", "app_id": "cli_primary", "name": "主飞书", "user_login_enabled": true}, Data{"app_secret": "primary-secret"})
	supportConfig(t, s, "identity-bindings", Data{"provider": "feishu", "app_id": "cli_primary", "subject_id": "ou_primary", "principal_id": a.ID}, nil)
	app, _ := identityFixture(t, s)
	_, session, err := s.newSession(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	location, state, err := s.LarkLoginStart(ctx, app, a, session, "")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(location)
	if err != nil {
		t.Fatal(err)
	}
	var verifier string
	if err = s.DB.QueryRow(ctx, "SELECT verifier FROM lark_login_transactions WHERE state_hash=$1", Hash([]byte(state))).Scan(&verifier); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(verifier))
	if u.Host != "accounts.feishu.cn" || u.Query().Get("state") != state || u.Query().Get("code_challenge_method") != "S256" || u.Query().Get("code_challenge") != base64.RawURLEncoding.EncodeToString(hash[:]) || u.Query().Get("scope") != "" {
		t.Fatal("unexpected authorization parameters")
	}
	res, err := s.LarkLoginFinish(ctx, state, "code", session)
	if err != nil || !res.Binding || res.Token != "" {
		t.Fatal(res, err)
	}
	who, bindingID, err := resolvePlatformIdentity(ctx, s.DB, "feishu", "cli_login", "ou_person")
	if err != nil || who.ID != a.ID || strings.Join(who.Roles, ",") != strings.Join(a.Roles, ",") {
		t.Fatal("binding changed principal", err)
	}
	if _, _, err = resolvePlatformIdentity(ctx, s.DB, "feishu", "other_app", "ou_person"); !errors.Is(err, NotFound) {
		t.Fatal("cross-app identity", err)
	}
	if _, err = s.LarkLoginFinish(ctx, state, "code", session); err == nil {
		t.Fatal("replayed binding")
	}
	identities, err := s.MyIdentities(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	encoded := string(JSON(identities))
	if !strings.Contains(encoded, "飞书成员") || strings.Contains(encoded, "token") || strings.Contains(encoded, "secret") {
		t.Fatal("unsafe identity view", encoded)
	}
	_, state, err = s.LarkLoginStart(ctx, app, Actor{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	res, err = s.LarkLoginFinish(ctx, state, "code", "")
	if err != nil || res.Binding || res.Token == "" {
		t.Fatal(res, err)
	}
	if who, _, err = s.Authenticate(ctx, res.Token); err != nil || who.ID != a.ID {
		t.Fatal(err)
	}
	current, err := one(ctx, s.DB, "SELECT to_jsonb(c) FROM configs c WHERE id=$1", bindingID)
	if err != nil {
		t.Fatal(err)
	}
	mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.UnbindIdentity(ctx, tx, a, bindingID, Data{"expected_version": Num(current, "version")})
	})
	if _, _, err = s.Authenticate(ctx, res.Token); err == nil {
		t.Fatal("unbound session survived")
	}
	if _, _, err = resolvePlatformIdentity(ctx, s.DB, "feishu", "cli_login", "ou_person"); !errors.Is(err, NotFound) {
		t.Fatal("unbound card identity survived", err)
	}
	if supportCount(t, s, "SELECT count(*) FROM configs WHERE data::text LIKE '%test-only-user-token%' OR data::text LIKE '%must-not-persist-plain%'") != 0 {
		t.Fatal("user token leaked into configs")
	}
	if supportCount(t, s, "SELECT count(*) FROM sessions WHERE oauth_secrets LIKE '%test-only-user-token%' OR oauth_secrets LIKE '%must-not-persist-plain%'") != 0 {
		t.Fatal("user token persisted in plaintext")
	}
}

func TestLarkBindingRequiresSameLiveSessionAndUnchangedApp(t *testing.T) {
	for _, mode := range []string{"different_session", "expired", "logout", "app_changed", "disabled"} {
		t.Run(mode, func(t *testing.T) {
			s, a := testService(t)
			ctx := context.Background()
			app, calls := identityFixture(t, s)
			_, session, err := s.newSession(ctx, a.ID)
			if err != nil {
				t.Fatal(err)
			}
			_, state, err := s.LarkLoginStart(ctx, app, a, session, "")
			if err != nil {
				t.Fatal(err)
			}
			switch mode {
			case "different_session":
				_, session, err = s.newSession(ctx, a.ID)
			case "expired":
				_, err = s.DB.Exec(ctx, "UPDATE lark_login_transactions SET expires_at=now()-interval '1 second'")
			case "logout":
				err = s.Logout(ctx, session)
			case "app_changed":
				_, err = s.DB.Exec(ctx, "UPDATE configs SET version=version+1 WHERE id=$1", app)
			case "disabled":
				_, err = s.DB.Exec(ctx, `UPDATE configs SET data=data||'{"user_login_enabled":false}'::jsonb WHERE id=$1`, app)
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = s.LarkLoginFinish(ctx, state, "code", session); err == nil {
				t.Fatal("invalid binding accepted")
			}
			if calls.Load() != 0 {
				t.Fatal("invalid transaction reached identity provider")
			}
		})
	}
}

func TestConcurrentLarkBindingsCannotTakeOverIdentity(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()
	app, _ := identityFixture(t, s)
	b := Actor{ID: ID(), Name: "Other", Roles: []string{"viewer"}}
	if _, err := s.DB.Exec(ctx, "INSERT INTO principals(id,name,email,roles) VALUES($1,'Other','other@example.test',ARRAY['viewer'])", b.ID); err != nil {
		t.Fatal(err)
	}
	type attempt struct{ state, session string }
	attempts := []attempt{}
	for _, actor := range []Actor{a, b} {
		_, session, err := s.newSession(ctx, actor.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, state, err := s.LarkLoginStart(ctx, app, actor, session, "")
		if err != nil {
			t.Fatal(err)
		}
		attempts = append(attempts, attempt{state, session})
	}
	var wg sync.WaitGroup
	var successes atomic.Int64
	for _, attempt := range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := s.LarkLoginFinish(ctx, attempt.state, "code", attempt.session); err == nil {
				successes.Add(1)
			}
		}()
	}
	wg.Wait()
	if successes.Load() != 1 || supportCount(t, s, "SELECT count(*) FROM configs WHERE kind='identity-bindings'") != 1 {
		t.Fatal("identity takeover or duplicate")
	}
}

func TestLarkLoginSessionFollowsCurrentConfiguration(t *testing.T) {
	for _, change := range []string{"binding_disabled", "principal_disabled", "connector_disabled", "binding_reassigned"} {
		t.Run(change, func(t *testing.T) {
			s, a := testService(t)
			ctx := context.Background()
			app, _ := identityFixture(t, s)
			bindingID := supportConfig(t, s, "identity-bindings", Data{"provider": "feishu", "app_id": "cli_login", "subject_id": "ou_person", "principal_id": a.ID}, nil)
			_, state, err := s.LarkLoginStart(ctx, app, Actor{}, "", "")
			if err != nil {
				t.Fatal(err)
			}
			res, err := s.LarkLoginFinish(ctx, state, "code", "")
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = s.Authenticate(ctx, res.Token); err != nil {
				t.Fatal(err)
			}
			switch change {
			case "binding_disabled":
				_, err = s.DB.Exec(ctx, `UPDATE configs SET data=data||'{"enabled":false}'::jsonb WHERE id=$1`, bindingID)
			case "principal_disabled":
				_, err = s.DB.Exec(ctx, "UPDATE principals SET active=false WHERE id=$1", a.ID)
			case "connector_disabled":
				_, err = s.DB.Exec(ctx, `UPDATE configs SET data=data||'{"status":"disabled"}'::jsonb WHERE id=$1`, app)
			case "binding_reassigned":
				_, err = s.DB.Exec(ctx, "UPDATE configs SET data=data||jsonb_build_object('principal_id',$2::text) WHERE id=$1", bindingID, ID())
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, _, err = s.Authenticate(ctx, res.Token); err == nil {
				t.Fatal("revoked login still works")
			}
		})
	}
}

func TestLarkBindRechecksSessionAfterProviderExchange(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()
	originalApp := supportConfig(t, s, "connectors", Data{"provider": "feishu", "app_id": "cli_origin", "user_login_enabled": true}, nil)
	originalBinding := supportConfig(t, s, "identity-bindings", Data{"provider": "feishu", "app_id": "cli_origin", "subject_id": "ou_origin", "principal_id": a.ID}, nil)
	_, session, err := s.newSession(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec(ctx, `UPDATE sessions SET identity_binding_id=$2 WHERE id_hash=$1`, Hash([]byte(session)), originalBinding); err != nil {
		t.Fatal(err)
	}
	app, _ := identityFixture(t, s, func() {
		if _, err := s.DB.Exec(ctx, `UPDATE configs SET data=data||'{"user_login_enabled":false}'::jsonb WHERE id=$1`, originalApp); err != nil {
			t.Error(err)
		}
	})
	_, state, err := s.LarkLoginStart(ctx, app, a, session, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.LarkLoginFinish(ctx, state, "code", session); err == nil {
		t.Fatal("revoked session completed binding")
	}
	if supportCount(t, s, `SELECT count(*) FROM configs WHERE kind='identity-bindings' AND data->>'app_id'='cli_login'`) != 0 {
		t.Fatal("new binding persisted after revocation")
	}
}

func TestLarkAutoProvisionsViewerAndBlocksDisabledBinding(t *testing.T) {
	s, _ := testService(t)
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/authen/v2/oauth/token":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "access_token": "tok-1", "expires_in": 7200})
		case "/open-apis/authen/v1/user_info":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"open_id": "ou_new_member", "name": "新同事", "enterprise_email": "alice@example.test", "tenant_key": "tenant_corp"}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	app := supportConfig(t, s, "connectors", Data{"provider": "feishu", "app_id": "cli_auto", "tenant_id": "tenant_corp", "name": "团队飞书", "user_login_enabled": true, "base_url": server.URL}, Data{"app_secret": "test-only-secret"})

	// Safe next path is preserved; unsafe open redirects are dropped.
	_, state, err := s.LarkLoginStart(ctx, app, Actor{}, "", "/cases/123?tab=msg")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.LarkLoginFinish(ctx, state, "code", "")
	if err != nil || res.Token == "" || res.Binding || res.NextPath != "/cases/123?tab=msg" {
		t.Fatalf("unexpected auto-provision login result: %#v err=%v", res, err)
	}
	actor, _, err := s.Authenticate(ctx, res.Token)
	if err != nil || !contains(actor.Roles, "viewer") || actor.Name != "新同事" || actor.Email != "alice@example.test" {
		t.Fatalf("unexpected provisioned actor: %#v err=%v", actor, err)
	}
	if supportCount(t, s, "SELECT count(*) FROM principals") != 2 {
		t.Fatal("expected exactly one provisioned principal")
	}

	// Second login reuses existing principal and strips unsafe next paths.
	_, state2, err := s.LarkLoginStart(ctx, app, Actor{}, "", "//evil.example/phish")
	if err != nil {
		t.Fatal(err)
	}
	res2, err := s.LarkLoginFinish(ctx, state2, "code", "")
	if err != nil || res2.NextPath != "" {
		t.Fatalf("unexpected second login: %#v err=%v", res2, err)
	}
	if supportCount(t, s, "SELECT count(*) FROM principals") != 2 {
		t.Fatal("duplicate principal created on repeat login")
	}

	// Disabling the user must block future OAuth logins rather than creating a fresh account.
	if _, err = s.DB.Exec(ctx, "UPDATE principals SET active=false WHERE id=$1", actor.ID); err != nil {
		t.Fatal(err)
	}
	_, state3, err := s.LarkLoginStart(ctx, app, Actor{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.LarkLoginFinish(ctx, state3, "code", ""); err == nil {
		t.Fatal("deactivated user bypassed disable via auto-provisioning")
	}
	if supportCount(t, s, "SELECT count(*) FROM principals") != 2 {
		t.Fatal("deactivated user caused duplicate principal")
	}

	// Tenant mismatch must be rejected.
	otherApp := supportConfig(t, s, "connectors", Data{"provider": "feishu", "app_id": "cli_other_tenant", "tenant_id": "tenant_different", "name": "其他租户", "user_login_enabled": true, "base_url": server.URL}, Data{"app_secret": "test-only-secret"})
	_, state4, err := s.LarkLoginStart(ctx, otherApp, Actor{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.LarkLoginFinish(ctx, state4, "code", ""); err == nil {
		t.Fatal("cross-tenant user was auto-provisioned")
	}
}

func TestLarkFirstLoginClaimsProvisionedAdminByEmail(t *testing.T) {
	s, admin := testService(t)
	ctx := context.Background()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/authen/v2/oauth/token":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "access_token": "tok-admin", "expires_in": 7200})
		case "/open-apis/authen/v1/user_info":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"open_id": "ou_admin", "name": "管理员", "enterprise_email": "Admin@Example.test", "tenant_key": "tenant_corp"}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	app := supportConfig(t, s, "connectors", Data{"provider": "feishu", "app_id": "cli_claim", "tenant_id": "tenant_corp", "name": "团队飞书", "user_login_enabled": true, "base_url": server.URL}, Data{"app_secret": "test-only-secret"})

	// The BOOTSTRAP_EMAIL administrator has no binding yet; the first Lark login must claim
	// that account (case-insensitive email) and keep the admin role instead of provisioning a viewer.
	_, state, err := s.LarkLoginStart(ctx, app, Actor{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.LarkLoginFinish(ctx, state, "code", "")
	if err != nil || res.Token == "" || res.Binding {
		t.Fatalf("unexpected claim login result: %#v err=%v", res, err)
	}
	actor, _, err := s.Authenticate(ctx, res.Token)
	if err != nil || actor.ID != admin.ID || !contains(actor.Roles, "admin") {
		t.Fatalf("bootstrap admin was not claimed: %#v err=%v", actor, err)
	}
	if supportCount(t, s, "SELECT count(*) FROM principals") != 1 {
		t.Fatal("claim created a duplicate principal")
	}
	if supportCount(t, s, "SELECT count(*) FROM audit_events WHERE action='claim_identity'") != 1 {
		t.Fatal("expected claim_identity audit event")
	}

	// Once bound, the same email must never be claimed again: a second Lark identity with that
	// email gets its own viewer account instead of taking over the administrator.
	server2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/authen/v2/oauth/token":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "access_token": "tok-2", "expires_in": 7200})
		case "/open-apis/authen/v1/user_info":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"open_id": "ou_impostor", "name": "冒名者", "enterprise_email": "admin@example.test", "tenant_key": "tenant_corp"}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer server2.Close()
	otherApp := supportConfig(t, s, "connectors", Data{"provider": "feishu", "app_id": "cli_claim_2", "tenant_id": "tenant_corp", "name": "第二个应用", "user_login_enabled": true, "base_url": server2.URL}, Data{"app_secret": "test-only-secret"})
	_, state2, err := s.LarkLoginStart(ctx, otherApp, Actor{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	res2, err := s.LarkLoginFinish(ctx, state2, "code", "")
	if err != nil {
		t.Fatal(err)
	}
	actor2, _, err := s.Authenticate(ctx, res2.Token)
	if err != nil || actor2.ID == admin.ID || !contains(actor2.Roles, "viewer") {
		t.Fatalf("bound admin was re-claimed by email: %#v err=%v", actor2, err)
	}
}

func TestLarkOAuthRefreshRotationAndConcurrency(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()

	var refreshCalls atomic.Int64
	var failMode atomic.Int32
	var mu sync.Mutex
	validRefresh := "rt-initial-secret"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/authen/v2/oauth/token":
			var b Data
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				w.WriteHeader(400)
				return
			}
			switch Str(b, "grant_type") {
			case "authorization_code":
				_ = json.NewEncoder(w).Encode(Data{
					"code":                     0,
					"access_token":             "at-initial-secret",
					"expires_in":               7200,
					"refresh_token":            "rt-initial-secret",
					"refresh_token_expires_in": 2592000,
				})
			case "refresh_token":
				refreshCalls.Add(1)
				switch failMode.Load() {
				case 1:
					w.WriteHeader(503)
					_, _ = w.Write([]byte(`{"code":503,"msg":"temporarily unavailable"}`))
					return
				case 2:
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"code":20064,"error":"invalid_grant"}`))
					return
				}
				mu.Lock()
				expected := validRefresh
				got := Str(b, "refresh_token")
				if got != expected {
					mu.Unlock()
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"code":20064,"error":"invalid_grant"}`))
					return
				}
				next := "rt-rotated-secret"
				validRefresh = next
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(Data{
					"code":                     0,
					"access_token":             "at-rotated-secret",
					"expires_in":               7200,
					"refresh_token":            next,
					"refresh_token_expires_in": 2592000,
				})
			default:
				w.WriteHeader(400)
			}
		case "/open-apis/authen/v1/user_info":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"open_id": "ou_refresh_user", "name": "刷新测试", "tenant_key": "t1"}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()

	app := supportConfig(t, s, "connectors", Data{
		"provider":             "feishu",
		"app_id":               "cli_refresh",
		"name":                 "团队飞书",
		"user_login_enabled":   true,
		"oauth_offline_access": true,
		"base_url":             server.URL,
	}, Data{"app_secret": "test-only-secret"})
	supportConfig(t, s, "identity-bindings", Data{"provider": "feishu", "app_id": "cli_refresh", "subject_id": "ou_refresh_user", "principal_id": a.ID}, nil)

	location, state, err := s.LarkLoginStart(ctx, app, Actor{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(location)
	if err != nil || u.Query().Get("scope") != "offline_access" {
		t.Fatalf("expected offline_access scope in authorize URL: %s", location)
	}
	res, err := s.LarkLoginFinish(ctx, state, "code", "")
	if err != nil || res.Token == "" || res.CookieMaxAge < 29*24*time.Hour {
		t.Fatalf("unexpected refresh login result: %#v err=%v", res, err)
	}
	if supportCount(t, s, "SELECT count(*) FROM sessions WHERE oauth_secrets LIKE '%rt-initial-secret%' OR oauth_secrets LIKE '%at-initial-secret%'") != 0 {
		t.Fatal("oauth tokens were stored in plaintext")
	}

	// Expire access window while keeping refresh_token valid, then trigger 5 concurrent requests.
	if _, err = s.DB.Exec(ctx, "UPDATE sessions SET expires_at=now()-interval '1 minute' WHERE id_hash=$1", Hash([]byte(res.Token))); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var refreshedCookieCount atomic.Int64
	errs := make(chan error, 5)
	for range 5 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			who, ttl, authErr := s.Authenticate(ctx, res.Token)
			if authErr != nil {
				errs <- authErr
				return
			}
			if who.ID != a.ID {
				errs <- errors.New("unexpected refreshed actor")
				return
			}
			if ttl >= 29*24*time.Hour {
				refreshedCookieCount.Add(1)
			}
		}()
	}
	wg.Wait()
	close(errs)
	for authErr := range errs {
		t.Fatal(authErr)
	}
	if refreshCalls.Load() != 1 {
		t.Fatalf("expected single serialized refresh call, got %d", refreshCalls.Load())
	}
	if refreshedCookieCount.Load() < 1 {
		t.Fatal("expected at least one caller to receive refreshed cookie ttl")
	}

	// Transient 503 failure must keep session alive for later retry.
	failMode.Store(1)
	if _, err = s.DB.Exec(ctx, "UPDATE sessions SET expires_at=now()-interval '1 minute' WHERE id_hash=$1", Hash([]byte(res.Token))); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Authenticate(ctx, res.Token)
	var se *Error
	if !errors.As(err, &se) || se.Status != 503 {
		t.Fatalf("expected 503 on transient refresh outage, got %v", err)
	}
	if supportCount(t, s, "SELECT count(*) FROM sessions WHERE id_hash=$1", Hash([]byte(res.Token))) != 1 {
		t.Fatal("transient failure deleted refreshable session")
	}

	// Permanent 400 invalid_grant must delete the session and return 401.
	failMode.Store(2)
	_, _, err = s.Authenticate(ctx, res.Token)
	if !errors.As(err, &se) || se.Status != 401 {
		t.Fatalf("expected 401 on invalid_grant, got %v", err)
	}
	if supportCount(t, s, "SELECT count(*) FROM sessions WHERE id_hash=$1", Hash([]byte(res.Token))) != 0 {
		t.Fatal("revoked oauth session was not deleted")
	}
}

func TestSlidingSessionRenewalWithoutRefreshToken(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()

	_, session, err := s.newSession(ctx, a.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec(ctx, "UPDATE sessions SET created_at=now()-interval '5 days', expires_at=now()+interval '2 days' WHERE id_hash=$1", Hash([]byte(session))); err != nil {
		t.Fatal(err)
	}
	who, refreshedTTL, err := s.Authenticate(ctx, session)
	if err != nil || who.ID != a.ID {
		t.Fatalf("sliding session auth failed: %v", err)
	}
	if refreshedTTL < 6*24*time.Hour {
		t.Fatalf("expected sliding renewal near 7d, got %v", refreshedTTL)
	}
}
