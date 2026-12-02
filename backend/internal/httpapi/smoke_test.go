package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"agentowl/backend/internal/platform"
	"agentowl/backend/internal/service"
	"github.com/jackc/pgx/v5/pgxpool"
)

func TestHTTPSmokeFlow(t *testing.T) {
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
	schema := "http_smoke_" + strings.ReplaceAll(service.ID(), "-", "")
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
		AuthMode:          "local",
		EncryptionKey:     bytes.Repeat([]byte{2}, 32),
		DataDir:           t.TempDir(),
		BootstrapName:     "Smoke Admin",
		BootstrapEmail:    "smoke@example.test",
		BootstrapPassword: "smoke-test-password",
		SessionTTL:        time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Bootstrap(ctx); err != nil {
		t.Fatal(err)
	}
	app := httptest.NewServer(New(s).Handler())
	defer app.Close()
	s.Config.PublicURL = app.URL

	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	csrf := ""

	req := func(method, path string, body any, expected int, key string, withCSRF bool) service.Data {
		t.Helper()
		var raw io.Reader
		if body != nil {
			raw = bytes.NewReader(service.JSON(body))
		}
		r, err := http.NewRequest(method, app.URL+path, raw)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", app.URL)
		if key == "" {
			key = service.ID()
		}
		r.Header.Set("Idempotency-Key", key)
		if withCSRF && csrf != "" {
			r.Header.Set("X-CSRF-Token", csrf)
		}
		res, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		content, _ := io.ReadAll(res.Body)
		if res.StatusCode != expected {
			t.Fatalf("%s %s: expected %d, got %d (%s)", method, path, expected, res.StatusCode, string(content))
		}
		out := service.Data{}
		if strings.Contains(res.Header.Get("Content-Type"), "json") && len(content) > 0 {
			_ = json.Unmarshal(content, &out)
		}
		return out
	}

	if service.Str(req("GET", "/auth/config", nil, 200, "", true), "mode") != "local" {
		t.Fatal("expected local auth mode")
	}
	req("GET", "/api/v1/me", nil, 401, "", true)
	user := req("POST", "/auth/login", service.Data{"email": "smoke@example.test", "password": "smoke-test-password"}, 200, "", true)
	csrf = service.Str(user, "csrf_token")

	req("POST", "/api/v1/cases", service.Data{"title": "must fail without csrf"}, 403, "", false)

	idemKey := service.ID()
	caseBody := service.Data{"title": "Smoke: Auth feedback", "description": "Synthetic test record"}
	created := req("POST", "/api/v1/cases", caseBody, 201, idemKey, true)
	replayed := req("POST", "/api/v1/cases", caseBody, 201, idemKey, true)
	if service.Str(created, "id") != service.Str(replayed, "id") {
		t.Fatal("idempotency replay created duplicate case")
	}
	req("POST", "/api/v1/cases", service.Data{"title": "different"}, 409, idemKey, true)

	caseID := service.Str(created, "id")
	claimed := req("POST", "/api/v1/cases/"+caseID+"/actions", service.Data{"action": "claim", "expected_version": service.Num(created, "version")}, 200, "", true)
	if service.Str(claimed, "assignee_id") != service.Str(user, "id") {
		t.Fatal("case claim failed")
	}
	oldVer := service.Num(claimed, "version")
	resolved := req("POST", "/api/v1/cases/"+caseID+"/feedback", service.Data{"action": "resolved", "expected_version": oldVer, "reason": "Verified"}, 200, "", true)
	if service.Str(resolved, "status") != "resolved" {
		t.Fatal("case feedback failed")
	}
	req("POST", "/api/v1/cases/"+caseID+"/feedback", service.Data{"action": "unresolved", "expected_version": oldVer}, 409, "", true)

	knowledge := req("POST", "/api/v1/knowledge", service.Data{"title": "Smoke: evidence", "body": "Redacted diagnostics.", "visibility": "internal"}, 201, "", true)
	kid := service.Str(knowledge, "id")
	ap := req("POST", "/api/v1/knowledge/"+kid+"/submit", service.Data{"expected_version": service.Num(knowledge, "version")}, 200, "", true)
	req("POST", "/api/v1/approvals/"+service.Str(ap, "id")+"/decisions", service.Data{"decision": "approve", "expected_version": service.Num(ap, "version")}, 200, "", true)
	for range 10 {
		if ok, _ := s.WorkOnce(ctx); !ok {
			break
		}
	}
	published := req("GET", "/api/v1/knowledge/"+kid, nil, 200, "", true)
	if service.Str(published, "status") != "published" {
		t.Fatalf("expected published knowledge, got %v", published)
	}

	req("POST", "/internal/runner/authorize", service.Data{}, 404, "", true)
	req("POST", "/auth/logout", service.Data{}, 200, "", true)
	req("GET", "/api/v1/me", nil, 401, "", true)
}
