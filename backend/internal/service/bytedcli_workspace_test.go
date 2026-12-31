package service

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestTeamLoginLifecycle(t *testing.T) {
	s, admin := testService(t)
	ctx := t.Context()
	other := Actor{ID: ID(), Roles: []string{"admin"}}
	dev := Actor{ID: ID(), Roles: []string{"developer"}}
	state := func() Data {
		t.Helper()
		row, err := teamLoginRow(ctx, s.DB, false)
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	change := func(a Actor, action string, extra Data) error {
		body := Data{"action": action, "expected_version": Num(state(), "version")}
		for k, v := range extra {
			body[k] = v
		}
		return s.transaction(ctx, func(tx pgx.Tx) error { _, err := s.ManageWorkspaceCLI(ctx, tx, a, body); return err })
	}
	run := func(kind, action, profile string) {
		t.Helper()
		if err := s.processJob(ctx, kind, Data{"action": action, "profile": profile}); err != nil {
			t.Fatal(err)
		}
	}
	mockBytedCLI(t, `[ -z "${BYTEDCLI_USER_CLOUD_JWT+x}" ] && [ -z "${BYTECLOUD_AUTH_SECRET_ACCESS_KEY+x}" ] || exit 7
case "$*" in
  "--as user --site cn --json --no-auto-upgrade --http-timeout-ms 15000 auth login --begin") echo '{"status":"success","data":{"login_status":"pending","verification_uri_complete":"https://cloud.bytedance.net/confirm?c=private-link","complete_token":"never-return"}}';;
  *"auth login --complete") if [ -f "$HOME/pending" ]; then echo '{"status":"success","data":{"login_status":"pending"}}'; else echo '{"status":"success","data":{"login_status":"success"}}'; fi;;
  *"auth userinfo") [ ! -f "$HOME/transient" ] || exit 1; echo '{"status":"success","data":{"auth_source":"bytecloud_auth","username":"ops-team"}}';;
  *) exit 5;;
esac`)
	t.Setenv("BYTEDCLI_USER_CLOUD_JWT", "never-inherit")
	t.Setenv("BYTECLOUD_AUTH_SECRET_ACCESS_KEY", "never-inherit")
	if _, err := s.WorkspaceCLI(ctx, dev); !errors.Is(err, Forbidden) {
		t.Fatal(err)
	}
	if err := change(dev, "authorize", nil); !errors.Is(err, Forbidden) {
		t.Fatal(err)
	}
	if err := change(admin, "authorize", Data{"account": "ops-team"}); err == nil {
		t.Fatal("unconfirmed account")
	}
	start := func(account string) string {
		t.Helper()
		var extra Data
		if account != "" {
			extra = Data{"account": account, "dedicated": true}
		}
		if err := change(admin, "authorize", extra); err != nil {
			t.Fatal(err)
		}
		id := Str(state(), "profile")
		run("bytedcli_login", "authorize", id)
		return id
	}
	old := start("wrong-account")
	if a, err := s.WorkspaceCLI(ctx, admin); err != nil || Str(a, "verification_url") == "" || strings.Contains(string(JSON(a)), "never-return") {
		t.Fatal("initiator link")
	}
	if a, err := s.WorkspaceCLI(ctx, other); err != nil || Str(a, "verification_url") != "" {
		t.Fatal("leaked link")
	}
	if strings.Contains(string(JSON(state())), "private-link") {
		t.Fatal("unsealed link")
	}
	if err := change(other, "check", nil); !errors.Is(err, Conflict) {
		t.Fatal(err)
	}
	if err := change(admin, "check", nil); err != nil {
		t.Fatal(err)
	}
	run("bytedcli_login", "check", old)
	if Str(state(), "status") != "failed" {
		t.Fatal("account mismatch accepted")
	}
	profile := start("")
	run("bytedcli_forget", "", old)
	poll := func(seq string) {
		t.Helper()
		job, err := one(ctx, s.DB, `SELECT payload FROM jobs WHERE dedupe_key=$1`, "bytedcli_poll:"+profile+":"+seq)
		if err != nil || s.processJob(ctx, "bytedcli_login", job) != nil {
			t.Fatal("missing or failed scheduled check", seq)
		}
	}
	pendingMarker := s.teamHome(profile) + "/pending"
	if err := os.WriteFile(pendingMarker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	poll("1")
	if Str(state(), "status") != "waiting" {
		t.Fatal("unapproved login advanced")
	}
	if err := os.Remove(pendingMarker); err != nil {
		t.Fatal(err)
	}
	poll("2")
	poll("2")
	if st := state(); Str(st, "status") != "review" || Str(st, "account") != "ops-team" || Str(st, "sealed_link") != "" {
		t.Fatal("verified account must be displayed before sharing")
	}
	confirm := Data{"account": "ops-team", "dedicated": true}
	if v, err := s.WorkspaceCLI(ctx, other); err != nil || Str(v, "status") != "awaiting_initiator" || Str(v, "account") != "" {
		t.Fatal("another admin should not review this login")
	}
	if change(other, "confirm", confirm) == nil || change(admin, "confirm", Data{"account": "someone-else", "dedicated": true}) == nil ||
		change(admin, "confirm", Data{"account": "ops-team"}) == nil ||
		change(admin, "confirm", Data{"account": "ops-team", "dedicated": true, "expected_version": Num(state(), "version") - 1}) == nil {
		t.Fatal("shared without the initiating admin's confirmation of this exact account and version")
	}
	if err := change(admin, "confirm", confirm); err != nil {
		t.Fatal(err)
	}
	if Str(state(), "status") != "ready" {
		t.Fatal("not ready")
	}
	if _, err := s.DB.Exec(ctx, `UPDATE system_settings SET data=data||'{"repositories":["acme/widget"]}'::jsonb WHERE name=$1`, bytedWorkspace); err != nil {
		t.Fatal(err)
	}
	settings, err := s.WorkspaceCLI(ctx, admin)
	if err != nil || settings["repositories"] != nil {
		t.Fatal("retired repository list returned", settings, err)
	}
	if err := change(admin, "configure", Data{"repositories": []string{"acme/widget"}}); !strings.HasPrefix(safeError(err), "bytedcli_action:") {
		t.Fatal("retired repository setting accepted", err)
	}
	marker := s.teamHome(profile) + "/transient"
	if err := os.WriteFile(marker, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := change(admin, "check", nil); err != nil {
		t.Fatal(err)
	}
	run("bytedcli_login", "verify", profile)
	if Str(state(), "status") != "unverified" {
		t.Fatal("unverified session still ready")
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if err := change(admin, "check", nil); err != nil {
		t.Fatal(err)
	}
	run("bytedcli_login", "verify", profile)
	if st := state(); Str(st, "status") != "ready" || Str(st, "profile") != profile || st["repositories"] != nil {
		t.Fatal("failed to restore the existing login without legacy settings")
	}
	if err := change(admin, "disconnect", nil); err != nil {
		t.Fatal(err)
	}
	if st := state(); Str(st, "status") != "disconnected" || Str(st, "profile") != "" {
		t.Fatal("disconnect retained the active profile")
	}
	run("bytedcli_login", "authorize", profile)
	run("bytedcli_forget", "", profile)
	if _, err := os.Stat(s.teamHome(profile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("retained credentials")
	}
	pending := start("")
	run("bytedcli_login", "poll", pending)
	if Str(state(), "status") != "review" {
		t.Fatal("missing review")
	}
	if _, err = s.DB.Exec(ctx, `UPDATE system_settings SET data=data||jsonb_build_object('expires',$2::bigint) WHERE name=$1`, bytedWorkspace, time.Now().Unix()-1); err != nil {
		t.Fatal(err)
	}
	if change(admin, "confirm", confirm) == nil {
		t.Fatal("expired review accepted")
	}
	run("bytedcli_expire", "", pending)
	if Str(state(), "status") != "expired" {
		t.Fatal("remaining expired challenge")
	}
}

func TestTeamLoginTrustBoundaries(t *testing.T) {
	for _, raw := range []string{"http://cloud.bytedance.net/q", "https://cloud.bytedance.net.evil.test/", "https://cloud.bytedance.net@evil.test/", "https://evil.test/", "file:///tmp/key"} {
		if validTeamLoginURL(raw) {
			t.Fatal("untrusted login link", raw)
		}
	}
}
