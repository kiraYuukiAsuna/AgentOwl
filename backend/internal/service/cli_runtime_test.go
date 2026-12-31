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
		return s.SaveUser(ctx, tx, admin, "", Data{"name": "Viewer", "email": "viewer-cli@example.test", "role": "viewer"})
	})
	viewerActor := actorFrom(viewer)
	developer := viewerActor
	developer.Roles = []string{"developer"}
	developer.Role = "developer"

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
	if err == nil || !strings.Contains(err.Error(), "单独登录") {
		t.Fatalf("expected auth hint for login-based CLI, got %v", err)
	}
	// Mutating commands stay refused even with an auto policy.
	_, err = s.runChatCLI(ctx, developer, "bytedcli", []string{"tce", "deploy", "x"})
	if err == nil || !strings.Contains(err.Error(), "只读") {
		t.Fatalf("expected read-only refusal, got %v", err)
	}

	items, err := s.InstalledCLIs(ctx)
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
	items, err = s.InstalledCLIs(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		switch Str(item, "name") {
		case "meegle":
			if Str(item, "status") != "auth_not_configured" || Str(item, "version") != "Meegle CLI 1.0.31" {
				t.Fatalf("meegle should report auth_not_configured, got %s", Str(item, "status"))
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
