package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"

	"agentowl/backend/internal/platform"
	"agentowl/backend/internal/service"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestLarkOAuthBrowserFlowBindUnbindAndRefresh(t *testing.T) {
	dsn := os.Getenv("AGENTOWL_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("AGENTOWL_TEST_DATABASE_URL required")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := "http_lark_oauth_" + strings.ReplaceAll(service.ID(), "-", "")
	if _, err = admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = admin.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE") }()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	db, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err = platform.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	s, err := service.New(db, platform.Config{
		EncryptionKey:  bytes.Repeat([]byte{2}, 32),
		DataDir:        t.TempDir(),
		BootstrapName:  "Admin",
		BootstrapEmail: "admin@example.test",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/token") {
			var b service.Data
			_ = json.NewDecoder(r.Body).Decode(&b)
			if service.Str(b, "grant_type") == "refresh_token" {
				_ = json.NewEncoder(w).Encode(service.Data{
					"code":                     0,
					"access_token":             "rotated-access",
					"expires_in":               7200,
					"refresh_token":            "rotated-refresh",
					"refresh_token_expires_in": 2592000,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(service.Data{
				"code":                     0,
				"access_token":             "initial-access",
				"expires_in":               7200,
				"refresh_token":            "initial-refresh",
				"refresh_token_expires_in": 2592000,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(service.Data{"code": 0, "data": service.Data{"open_id": "ou_oauth_viewer", "name": "OAuth Viewer"}})
	}))
	defer provider.Close()
	app1 := service.ID()
	secret1, err := s.Vault.Seal(service.JSON(service.Data{"app_secret": "test-only-secret-1"}), []byte("connectors:"+app1))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, "INSERT INTO configs(id,kind,name,data,secrets) VALUES($1,'connectors','Login App 1',$2,$3)", app1, service.JSON(service.Data{"provider": "feishu", "app_id": "cli_oauth_1", "user_login_enabled": true, "oauth_offline_access": true, "base_url": provider.URL}), secret1); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(New(s).Handler())
	defer server.Close()
	s.Config.PublicURL = server.URL
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request := func(method, path, body, csrf string) (int, http.Header, service.Data) {
		t.Helper()
		req, e := http.NewRequest(method, server.URL+path, strings.NewReader(body))
		if e != nil {
			t.Fatal(e)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Origin", server.URL)
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("Idempotency-Key", service.ID())
		res, e := browser.Do(req)
		if e != nil {
			t.Fatal(e)
		}
		defer res.Body.Close()
		raw, _ := io.ReadAll(res.Body)
		result := service.Data{}
		_ = json.Unmarshal(raw, &result)
		return res.StatusCode, res.Header, result
	}

	// Config only lists login apps; the legacy /auth/login and password routes are gone.
	status, _, authCfg := request("GET", "/auth/config", "", "")
	apps, _ := authCfg["lark_apps"].([]any)
	if status != 200 || len(apps) != 1 {
		t.Fatalf("unexpected auth config: %d %#v", status, authCfg)
	}
	for _, legacy := range []struct{ method, path string }{{"GET", "/auth/login"}, {"POST", "/auth/login"}} {
		if status, _, _ = request(legacy.method, legacy.path, `{"email":"admin@example.test","password":"ignored"}`, ""); status != 404 {
			t.Fatalf("expected legacy %s %s removed (404), got %d", legacy.method, legacy.path, status)
		}
	}

	// /auth/lark/login preserves safe ?next= return path and requests offline_access.
	status, headers, _ := request("GET", "/auth/lark/login?next=%2Fcases%2F42", "", "")
	if status != 302 {
		t.Fatalf("expected direct lark redirect, got %d", status)
	}
	loc, err := url.Parse(headers.Get("Location"))
	if err != nil || loc.Query().Get("scope") != "offline_access" {
		t.Fatalf("unexpected authorize redirect: %s", headers.Get("Location"))
	}
	state := loc.Query().Get("state")
	status, headers, _ = request("GET", "/auth/lark/callback?state="+url.QueryEscape(state)+"&code=test-code", "", "")
	if status != 303 || headers.Get("Location") != "/cases/42" {
		t.Fatalf("expected redirect back to /cases/42, got %d %s", status, headers.Get("Location"))
	}
	// Replay must fail cleanly back to login error.
	status, headers, _ = request("GET", "/auth/lark/callback?state="+url.QueryEscape(state)+"&code=test-code", "", "")
	if status != 303 || !strings.HasPrefix(headers.Get("Location"), "/login?login_error=") {
		t.Fatalf("replayed callback unexpectedly succeeded: %d %s", status, headers.Get("Location"))
	}
	status, _, me := request("GET", "/api/v1/me", "", "")
	if status != 200 || strings.Join(service.Strings(me, "roles"), ",") != "viewer" || service.Str(me, "name") != "OAuth Viewer" {
		t.Fatalf("unexpected auto-provisioned me: %d %#v", status, me)
	}
	csrf := service.Str(me, "csrf_token")

	// Expire access window and verify transparent OAuth refresh rotates cookie.
	if _, err = db.Exec(ctx, "UPDATE sessions SET expires_at=now()-interval '1 minute'"); err != nil {
		t.Fatal(err)
	}
	status, headers, me = request("GET", "/api/v1/me", "", "")
	if status != 200 || strings.Join(service.Strings(me, "roles"), ",") != "viewer" {
		t.Fatalf("expected transparent refresh to succeed, got %d %#v", status, me)
	}
	if !strings.Contains(strings.Join(headers.Values("Set-Cookie"), ";"), "agentowl_session=") {
		t.Fatalf("expected refreshed session cookie header, got %v", headers.Values("Set-Cookie"))
	}

	// Viewer can read auth token TTL settings via HTTP API, and only admin can update them.
	status, _, authSettings := request("GET", "/api/v1/settings/auth", "", "")
	if status != 200 || service.Num(authSettings, "access_token_ttl_minutes") != 10080 || service.Num(authSettings, "refresh_token_ttl_minutes") != 43200 {
		t.Fatalf("unexpected default auth settings: %d %#v", status, authSettings)
	}
	updateBody := string(service.JSON(service.Data{
		"expected_version":          service.Num(authSettings, "version"),
		"access_token_ttl_minutes":  60,
		"refresh_token_ttl_minutes": 1440,
	}))
	status, _, _ = request("PUT", "/api/v1/settings/auth", updateBody, csrf)
	if status != 403 {
		t.Fatalf("viewer unexpectedly updated auth settings: %d", status)
	}
	if _, err = db.Exec(ctx, "UPDATE principals SET roles=ARRAY['admin'] WHERE id=$1", service.Str(me, "id")); err != nil {
		t.Fatal(err)
	}
	status, _, authSaved := request("PUT", "/api/v1/settings/auth", updateBody, csrf)
	if status != 200 || service.Num(authSaved, "access_token_ttl_minutes") != 60 || service.Num(authSaved, "refresh_token_ttl_minutes") != 1440 || service.Num(authSaved, "version") != 1 {
		t.Fatalf("saving auth settings failed: %d %#v", status, authSaved)
	}

	// Binding a second Feishu app requires CSRF, then unbinding the first revokes its session.
	app2 := service.ID()
	secret2, err := s.Vault.Seal(service.JSON(service.Data{"app_secret": "test-only-secret-2"}), []byte("connectors:"+app2))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(ctx, "INSERT INTO configs(id,kind,name,data,secrets) VALUES($1,'connectors','Login App 2',$2,$3)", app2, service.JSON(service.Data{"provider": "feishu", "app_id": "cli_oauth_2", "user_login_enabled": true, "base_url": provider.URL}), secret2); err != nil {
		t.Fatal(err)
	}
	bindBody := string(service.JSON(service.Data{"connector_id": app2}))
	status, _, _ = request("POST", "/api/v1/me/identities/bind", bindBody, "")
	if status != 403 {
		t.Fatalf("binding missed CSRF check: %d", status)
	}
	status, _, bindRes := request("POST", "/api/v1/me/identities/bind", bindBody, csrf)
	if status != 200 {
		t.Fatalf("bind start failed: %d %#v", status, bindRes)
	}
	bindLoc, err := url.Parse(service.Str(bindRes, "url"))
	if err != nil {
		t.Fatal(err)
	}
	status, headers, _ = request("GET", "/auth/lark/callback?state="+url.QueryEscape(bindLoc.Query().Get("state"))+"&code=bind-code", "", "")
	if status != 303 || headers.Get("Location") != "/profile?identity_bound=1" {
		t.Fatalf("bind callback failed: %d %s", status, headers.Get("Location"))
	}

	var firstBindingID string
	var firstVersion int
	if err = db.QueryRow(ctx, "SELECT id,version FROM configs WHERE kind='identity-bindings' AND data->>'app_id'='cli_oauth_1'").Scan(&firstBindingID, &firstVersion); err != nil {
		t.Fatal(err)
	}
	status, _, _ = request("DELETE", "/api/v1/me/identities/"+firstBindingID, string(service.JSON(service.Data{"expected_version": firstVersion})), csrf)
	if status != 200 {
		t.Fatalf("unbind failed: %d", status)
	}
	status, _, _ = request("GET", "/api/v1/me", "", "")
	if status != 401 {
		t.Fatalf("unbinding active session identity failed to revoke session: %d", status)
	}
}
