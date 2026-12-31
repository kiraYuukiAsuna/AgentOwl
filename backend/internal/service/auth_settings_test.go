package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestAuthSettingsPermissionsValidationAndVersioning(t *testing.T) {
	s, admin := testService(t)
	ctx := context.Background()
	viewer := Actor{ID: admin.ID, Roles: []string{"viewer"}}

	initial, err := s.GetAuthSettings(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	if Num(initial, "access_token_ttl_minutes") != defaultAccessTokenTTLMinutes ||
		Num(initial, "refresh_token_ttl_minutes") != defaultRefreshTokenTTLMinutes ||
		Num(initial, "version") != 0 {
		t.Fatalf("unexpected default auth settings: %#v", initial)
	}
	if _, err = s.GetAuthSettings(ctx, Actor{}); err != Forbidden {
		t.Fatalf("anonymous actor read auth settings: %v", err)
	}
	if _, err = s.GetAuthSettings(ctx, viewer); err != nil {
		t.Fatalf("viewer should read auth settings: %v", err)
	}

	// Non-admin cannot save auth settings.
	if _, _, err = s.Mutate(ctx, viewer, ID(), "auth-viewer", func(tx pgx.Tx) (Data, int, error) {
		v, e := s.SaveAuthSettings(ctx, tx, viewer, Data{"expected_version": 0, "access_token_ttl_minutes": 60, "refresh_token_ttl_minutes": 1440})
		return v, 200, e
	}); err != Forbidden {
		t.Fatalf("viewer saved auth settings: %v", err)
	}

	// Validation rejects out-of-range values, unknown fields, and refresh < access.
	invalidPayloads := []Data{
		{"expected_version": 0, "access_token_ttl_minutes": 4, "refresh_token_ttl_minutes": 60},
		{"expected_version": 0, "access_token_ttl_minutes": maxAccessTokenTTLMinutes + 1, "refresh_token_ttl_minutes": maxRefreshTokenTTLMinutes},
		{"expected_version": 0, "access_token_ttl_minutes": 60, "refresh_token_ttl_minutes": 30},
		{"expected_version": 0, "access_token_ttl_minutes": 60, "refresh_token_ttl_minutes": maxRefreshTokenTTLMinutes + 1},
		{"expected_version": 0, "access_token_ttl_minutes": 60, "refresh_token_ttl_minutes": 120, "extra": 1},
	}
	for i, payload := range invalidPayloads {
		if _, _, err = s.Mutate(ctx, admin, ID(), "auth-invalid-"+ID(), func(tx pgx.Tx) (Data, int, error) {
			v, e := s.SaveAuthSettings(ctx, tx, admin, payload)
			return v, 200, e
		}); err == nil {
			t.Fatalf("invalid payload %d was accepted: %#v", i, payload)
		}
	}

	// Admin saves valid settings and optimistic locking catches stale version.
	saved, _, err := s.Mutate(ctx, admin, ID(), "auth-save-1", func(tx pgx.Tx) (Data, int, error) {
		v, e := s.SaveAuthSettings(ctx, tx, admin, Data{
			"expected_version":          0,
			"access_token_ttl_minutes":  30,
			"refresh_token_ttl_minutes": 1440,
		})
		return v, 200, e
	})
	if err != nil {
		t.Fatal(err)
	}
	if Num(saved, "version") != 1 || Num(saved, "access_token_ttl_minutes") != 30 || Num(saved, "refresh_token_ttl_minutes") != 1440 {
		t.Fatalf("unexpected saved auth settings: %#v", saved)
	}
	if _, _, err = s.Mutate(ctx, admin, ID(), "auth-stale", func(tx pgx.Tx) (Data, int, error) {
		v, e := s.SaveAuthSettings(ctx, tx, admin, Data{
			"expected_version":          0,
			"access_token_ttl_minutes":  60,
			"refresh_token_ttl_minutes": 1440,
		})
		return v, 200, e
	}); err != Conflict {
		t.Fatalf("expected Conflict on stale version, got %v", err)
	}
	if supportCount(t, s, "SELECT count(*) FROM audit_events WHERE resource_type='system_settings' AND resource_id='auth' AND action='save'") != 1 {
		t.Fatal("missing audit event for auth settings save")
	}
}

func TestAuthSettingsControlOAuthTokenCapsAndSessionMaxLifetime(t *testing.T) {
	s, admin := testService(t)
	ctx := context.Background()

	// Configure tighter caps than Feishu's defaults (2h access / 30d refresh): 30m access / 24h refresh.
	_, _, err := s.Mutate(ctx, admin, ID(), "auth-cap-1", func(tx pgx.Tx) (Data, int, error) {
		v, e := s.SaveAuthSettings(ctx, tx, admin, Data{
			"expected_version":          0,
			"access_token_ttl_minutes":  30,
			"refresh_token_ttl_minutes": 24 * 60,
		})
		return v, 200, e
	})
	if err != nil {
		t.Fatal(err)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/authen/v2/oauth/token":
			_ = json.NewEncoder(w).Encode(Data{
				"code":                     0,
				"access_token":             "at-secret",
				"expires_in":               7200, // 2h from Feishu
				"refresh_token":            "rt-secret",
				"refresh_token_expires_in": 2592000, // 30d from Feishu
			})
		case "/open-apis/authen/v1/user_info":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"open_id": "ou_cap_user", "name": "限流测试", "tenant_key": "t1"}})
		default:
			w.WriteHeader(404)
		}
	}))
	defer server.Close()

	app := supportConfig(t, s, "connectors", Data{
		"provider":             "feishu",
		"app_id":               "cli_cap",
		"name":                 "团队飞书",
		"user_login_enabled":   true,
		"oauth_offline_access": true,
		"base_url":             server.URL,
	}, Data{"app_secret": "test-only-secret"})
	supportConfig(t, s, "identity-bindings", Data{"provider": "feishu", "app_id": "cli_cap", "subject_id": "ou_cap_user", "principal_id": admin.ID}, nil)

	_, state, err := s.LarkLoginStart(ctx, app, Actor{}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.LarkLoginFinish(ctx, state, "code", "")
	if err != nil {
		t.Fatal(err)
	}
	// Refresh TTL must be capped to admin's 24h (not Feishu's 30d).
	if res.CookieMaxAge < 23*time.Hour || res.CookieMaxAge > 25*time.Hour {
		t.Fatalf("expected CookieMaxAge capped at 24h, got %v", res.CookieMaxAge)
	}
	var expiresAt, refreshExpiresAt time.Time
	if err = s.DB.QueryRow(ctx, "SELECT expires_at, refresh_expires_at FROM sessions WHERE id_hash=$1", Hash([]byte(res.Token))).Scan(&expiresAt, &refreshExpiresAt); err != nil {
		t.Fatal(err)
	}
	accessRemaining := time.Until(expiresAt)
	if accessRemaining < 25*time.Minute || accessRemaining > 31*time.Minute {
		t.Fatalf("expected access expires_at capped at 30m, got %v", accessRemaining)
	}
	refreshRemaining := time.Until(refreshExpiresAt)
	if refreshRemaining < 23*time.Hour || refreshRemaining > 25*time.Hour {
		t.Fatalf("expected refresh_expires_at capped at 24h, got %v", refreshRemaining)
	}

	// When admin shortens refresh_token_ttl_minutes below a session's age, Authenticate immediately rejects it.
	if _, err = s.DB.Exec(ctx, "UPDATE sessions SET created_at=now()-interval '2 hours' WHERE id_hash=$1", Hash([]byte(res.Token))); err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Mutate(ctx, admin, ID(), "auth-cap-2", func(tx pgx.Tx) (Data, int, error) {
		v, e := s.SaveAuthSettings(ctx, tx, admin, Data{
			"expected_version":          1,
			"access_token_ttl_minutes":  30,
			"refresh_token_ttl_minutes": 60,
		})
		return v, 200, e
	})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = s.Authenticate(ctx, res.Token)
	var se *Error
	if !errors.As(err, &se) || se.Status != 401 {
		t.Fatalf("expected 401 when session exceeds shortened refresh_token_ttl_minutes, got %v", err)
	}
}
