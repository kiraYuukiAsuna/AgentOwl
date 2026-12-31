package service

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestValidateCLIArgsReadOnly(t *testing.T) {
	ok := [][]string{
		{"argos", "log", "query", "--app", "foo"},
		{"tce", "app", "list"},
		{"auth", "userinfo"},
		{"--version"},
		{"issue", "get", "ABC-1"},
	}
	for _, args := range ok {
		if err := validateCLIArgs(args); err != nil {
			t.Fatalf("expected %v to be allowed: %v", args, err)
		}
	}
	blocked := map[string][]string{
		"empty":            {},
		"mutating verb":    {"tce", "deploy", "app"},
		"verb with suffix": {"pipeline", "trigger-build"},
		"login":            {"auth", "login"},
		"bypass flag":      {"argos", "--yes", "log"},
		"identity flag":    {"--as", "app", "x"},
		"short force":      {"x", "-f"},
		"newlines":         {"a\nb"},
		"too long":         {strings.Repeat("x", 201)},
		"too many":         make([]string, 13),
	}
	for name, args := range blocked {
		if err := validateCLIArgs(args); err == nil {
			t.Fatalf("%s: expected %v to be refused", name, args)
		}
	}
}

func TestChatCLIToolGatedByPolicyAndAuth(t *testing.T) {
	s, admin := testService(t)
	ctx := context.Background()
	viewer := mutateTest(t, s, admin, func(tx pgx.Tx) (Data, error) {
		return s.SaveUser(ctx, tx, admin, "", Data{"name": "Viewer", "email": "viewer-cli@example.test", "roles": []string{"viewer"}})
	})
	viewerActor := actorFrom(viewer)
	developer := viewerActor
	developer.Roles = []string{"developer"}
	developer.Roles = []string{"developer"}

	// Without a matching rule the chat_cli policy defaults to manual, so the tool refuses
	// before touching the filesystem or the team account.
	_, err := s.runChatCLI(ctx, developer, "bytedcli", []string{"auth", "userinfo"})
	if err == nil || !strings.Contains(err.Error(), "审批策略") {
		t.Fatalf("expected policy refusal, got %v", err)
	}
	if _, err = s.runChatCLI(ctx, viewerActor, "bytedcli", []string{"auth", "userinfo"}); err != Forbidden {
		t.Fatalf("expected non-developers to be forbidden, got %v", err)
	}
	if _, err = s.runChatCLI(ctx, developer, "unknown-cli", []string{"x"}); err == nil {
		t.Fatal("expected unknown CLI to be rejected")
	}

	mutateTest(t, s, admin, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, admin, "policies", "", Data{"name": "会话执行 CLI", "kind": "chat_cli", "mode": "auto", "enabled": true})
	})
	// Policy now allows execution; bytecloud CLIs still need the team login, and CLIs
	// with their own login or API key are refused with a setup hint.
	_, err = s.runChatCLI(ctx, developer, "bytedcli", []string{"auth", "userinfo"})
	if err == nil || !strings.Contains(err.Error(), "团队账号") {
		t.Fatalf("expected team login requirement, got %v", err)
	}
	_, err = s.runChatCLI(ctx, developer, "meegle", []string{"issue", "list"})
	if err == nil || !strings.Contains(err.Error(), "完成登录") {
		t.Fatalf("expected login hint for device-code CLI, got %v", err)
	}
	// Mutating commands stay refused even with an auto policy.
	_, err = s.runChatCLI(ctx, developer, "bytedcli", []string{"tce", "deploy", "x"})
	if err == nil || !strings.Contains(err.Error(), "只读") {
		t.Fatalf("expected read-only refusal, got %v", err)
	}

	items, err := s.InstalledCLIs(ctx, admin)
	if err != nil || len(items) != len(cliSpecs) {
		t.Fatalf("unexpected CLI listing: %v %v", items, err)
	}
	for _, item := range items {
		// Without a Worker probe every CLI reports unknown; the API never probes binaries itself.
		if Str(item, "status") != "unknown" {
			t.Fatalf("%s should be unknown before the Worker probes, got %s", Str(item, "name"), Str(item, "status"))
		}
	}
	// Simulate the Worker's probe result: meegle present, bytedcli absent.
	// A ready team login (its profile directory is a Worker-side fact covered by team_home_ready).
	if _, err = s.DB.Exec(ctx, `INSERT INTO system_settings(name,data) VALUES($1,$2)`, bytedWorkspace, JSON(Data{"status": "ready", "profile": ID(), "account": "team@example.test"})); err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec(ctx, `INSERT INTO system_settings(name,data) VALUES($1,$2)`, cliRuntimeSetting, JSON(Data{"items": Data{
		"meegle": Data{"installed": true, "version": "Meegle CLI 1.0.31"}, "bytedcli": Data{"installed": false, "version": ""},
		"dev-cli": Data{"installed": true, "version": "devcli version 0.1.9"},
	}, "team_home_ready": true, "checked_at": "2026-12-31T00:00:00Z"})); err != nil {
		t.Fatal(err)
	}
	items, err = s.InstalledCLIs(ctx, admin)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		switch Str(item, "name") {
		case "meegle":
			if Str(item, "status") != "login_required" || Str(item, "version") != "Meegle CLI 1.0.31" {
				t.Fatalf("meegle should require its own login, got %s", Str(item, "status"))
			}
		case "bytedcli":
			if Str(item, "status") != "not_installed" {
				t.Fatalf("bytedcli should require the team login, got %s", Str(item, "status"))
			}
		case "dev-cli":
			if Str(item, "status") != "ready" || !Bool(item, "executable") {
				t.Fatalf("installed bytecloud CLI with team login and auto policy should be ready, got %s", Str(item, "status"))
			}
		}
	}
	settings, err := s.CLISettings(ctx, admin)
	if err != nil || Str(settings, "policy_mode") != "auto" {
		t.Fatalf("unexpected CLI settings: %#v %v", settings, err)
	}
}

func TestManageCLIAuthStateTransitions(t *testing.T) {
	s, admin := testService(t)
	ctx := context.Background()
	run := func(name string, body Data) (Data, error) {
		var out Data
		var err error
		mutateTestRaw(t, s, admin, func(tx pgx.Tx) error {
			out, err = s.ManageCLIAuth(ctx, tx, admin, name, body)
			return err
		})
		return out, err
	}
	// meegle needs a host before a device-code login can start.
	if _, err := run("meegle", Data{"action": "authorize", "expected_version": 0}); err == nil || !strings.Contains(err.Error(), "主机名") {
		t.Fatalf("expected host validation, got %v", err)
	}
	if _, err := run("meegle", Data{"action": "authorize", "host": "bad host!", "expected_version": 0}); err == nil {
		t.Fatal("expected invalid host to be rejected")
	}
	// Stale versions conflict; unknown CLIs and wrong auth kinds are rejected.
	if _, err := run("meegle", Data{"action": "authorize", "host": "project.feishu.cn", "expected_version": 7}); err != Conflict {
		t.Fatalf("expected version conflict, got %v", err)
	}
	mutateTestRaw(t, s, admin, func(tx pgx.Tx) error {
		if _, err := s.ManageCLIAuth(ctx, tx, admin, "bytedcli", Data{"action": "authorize"}); err == nil {
			t.Fatal("bytecloud CLIs must not accept a separate login")
		}
		if _, err := s.ManageCLIAuth(ctx, tx, admin, "mediakit-cli", Data{"action": "authorize"}); err == nil {
			t.Fatal("api-key CLIs must reject authorize")
		}
		if _, err := s.ManageCLIAuth(ctx, tx, admin, "mediakit-cli", Data{"action": "save_key", "api_key": "short"}); err == nil {
			t.Fatal("expected API key validation")
		}
		return nil
	})
	// A saved API key is sealed, never stored in clear text, and makes the CLI ready.
	if _, err := run("mediakit-cli", Data{"action": "save_key", "api_key": "mk_test_key_1234567890", "expected_version": 0}); err != nil {
		t.Fatal(err)
	}
	raw, err := one(ctx, s.DB, "SELECT data::text AS d FROM system_settings WHERE name=$1", cliAuthSetting("mediakit-cli"))
	if err != nil || strings.Contains(Str(raw, "d"), "mk_test_key_1234567890") {
		t.Fatalf("API key must be sealed at rest: %v %s", err, Str(raw, "d"))
	}
	home, extra, err := s.cliAuthForRun(ctx, cliSpecs[6])
	if err != nil || home != "" || extra["MEDIAKIT_API_KEY"] != "mk_test_key_1234567890" {
		t.Fatalf("expected the saved key to be injected, got home=%q extra=%v err=%v", home, extra, err)
	}
	if _, err = run("mediakit-cli", Data{"action": "disconnect", "expected_version": 1}); err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.cliAuthForRun(ctx, cliSpecs[6]); err == nil {
		t.Fatal("expected disconnected CLI to refuse execution")
	}
}

// mutateTestRaw runs a mutation and returns its error instead of failing the test.
func mutateTestRaw(t *testing.T, s *Service, a Actor, fn func(pgx.Tx) error) {
	t.Helper()
	_, _, _ = s.Mutate(context.Background(), a, ID(), ID(), func(tx pgx.Tx) (Data, int, error) { return Data{"ok": true}, 200, fn(tx) })
}

func TestCLIAuthJobFailsCleanlyWhenCLIMissing(t *testing.T) {
	s, admin := testService(t)
	ctx := context.Background()
	mutateTestRaw(t, s, admin, func(tx pgx.Tx) error {
		_, err := s.ManageCLIAuth(ctx, tx, admin, "cis-cli", Data{"action": "authorize", "expected_version": 0})
		return err
	})
	// Outside the Worker image the binary is absent: the job must record a readable
	// failure, drop the sealed link, and schedule profile cleanup instead of hanging.
	if err := s.cliAuthJob(ctx, Data{"cli": "cis-cli", "action": "authorize", "profile": mustProfile(t, s, "cis-cli")}); err != nil {
		t.Fatal(err)
	}
	st, err := cliAuthRow(ctx, s.DB, "cis-cli", false)
	if err != nil || Str(st, "status") != "failed" || Str(st, "detail") == "" {
		t.Fatalf("expected a recorded failure, got %#v %v", st, err)
	}
	var forget bool
	if err = s.DB.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM jobs WHERE kind='cli_auth' AND payload->>'action'='forget' AND payload->>'profile'=$1)", Str(st, "profile")).Scan(&forget); err != nil || !forget {
		t.Fatalf("expected a forget job for the profile, got %v %v", forget, err)
	}
}

func mustProfile(t *testing.T, s *Service, name string) string {
	t.Helper()
	st, err := cliAuthRow(context.Background(), s.DB, name, false)
	if err != nil || !validID(Str(st, "profile")) {
		t.Fatalf("no profile for %s: %#v %v", name, st, err)
	}
	return Str(st, "profile")
}

func TestCappedBufferDropsOverflowWithoutBlocking(t *testing.T) {
	b := &cappedBuffer{limit: 8}
	for _, chunk := range [][]byte{[]byte("123456"), []byte("789"), []byte("0123"), nil} {
		if n, err := b.Write(chunk); err != nil || n != len(chunk) {
			t.Fatalf("write must consume everything: n=%d err=%v", n, err)
		}
	}
	if string(b.bytes()) != "12345678" || !b.truncated {
		t.Fatalf("expected the first 8 bytes and the truncated flag, got %q %v", b.bytes(), b.truncated)
	}
}
