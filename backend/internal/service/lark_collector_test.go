package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestLarkCollectorAdminFlow(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()
	co, ch := supportLarkFixture(t, s)
	other := Actor{ID: ID(), Roles: []string{"oncall"}, ChannelIDs: []string{ch}}
	if _, err := s.LarkCollector(ctx, other, co); !errors.Is(err, Forbidden) {
		t.Fatal("non-admin read", err)
	}
	supportConfig(t, s, "channels", Data{"connector_id": co, "external_id": "oc_private", "private": true}, nil)
	supportConfig(t, s, "channels", Data{"connector_id": ID(), "external_id": "oc_other"}, nil)
	checkGroup := func(syncing bool) {
		t.Helper()
		res, err := s.LarkCollector(ctx, a, co)
		groups, ok := res["groups"].([]Data)
		if err != nil || !ok || len(groups) != 1 || Str(groups[0], "id") != ch || groups[0]["syncing"] != syncing {
			t.Fatal("collector groups", groups, err)
		}
	}
	checkGroup(false)
	change := func(a Actor, action string) error {
		return s.transaction(ctx, func(tx pgx.Tx) error {
			_, err := s.ChangeLarkCollector(ctx, tx, a, co, Data{"action": action, "expected_version": 1})
			return err
		})
	}
	schedule := func(a Actor, b Data) error {
		return s.transaction(ctx, func(tx pgx.Tx) error {
			_, err := s.ScheduleResource(ctx, tx, a, "channels", ch, b)
			return err
		})
	}
	if err := change(other, "authorize"); !errors.Is(err, Forbidden) {
		t.Fatal(err)
	}
	if err := change(a, "authorize"); err != nil {
		t.Fatal(err)
	}
	if err := change(a, "authorize"); err == nil {
		t.Fatal("parallel auth")
	}
	var profile string
	if err := s.DB.QueryRow(ctx, "SELECT id FROM lark_collector_auth WHERE connector_id=$1", co).Scan(&profile); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	const mock = `#!/bin/sh
set -eu
case "$1 $2" in
 "config init")
   read -r appsecret
   test "$appsecret" = secret
   test "$*" = "config init --app-id cli_test --app-secret-stdin --brand feishu"
   ;;
 "auth login")
   if [ "$3" = "--scope" ]; then
     test "$4" = "im:message.group_msg:get_as_user im:message:readonly"
     echo '{"verification_url":"https://accounts.feishu.cn/confirm?code=sensitive-link","device_code":"sensitive-device","expires_in":180}'
   else
     test "$4" = sensitive-device
     for i in 1 2 3 4 5 6 7 8 9 10; do test -f allow && break; /bin/sleep 0.1; done
     test -f allow
     echo '{"refresh_token_issued":true}'
   fi
   ;;
 "auth status")
   echo '{"appId":"cli_test","identities":{"user":{"verified":true,"available":true,"status":"ready","scope":"im:message:readonly im:message.group_msg:get_as_user","userName":"Tester"}}}'
   ;;
 "im +chat-messages-list"|"im +threads-messages-list")
   case "$*" in *"--as user"*"--no-reactions"*) ;; *) exit 8;; esac
   if test -f expired; then echo '{"error":{"message":"need_user_authorization sensitive-token"}}' >&2;exit 3;fi
   case "$*" in
     *"--page-token next"*) echo '{"messages":[],"has_more":false}';;
     *"--chat-id oc_test"*) echo '{"ok":true,"identity":"user","data":{"messages":[{"message_id":"om_1","thread_id":"omt_demo","msg_type":"text","create_time":"2026-01-01 00:01","content":"hello"}],"has_more":true,"page_token":"next"}}';;
     *"--thread omt_demo"*) echo '{"messages":[{"message_id":"om_2","msg_type":"text","create_time":"2026-01-01 00:02","content":"reply"}],"has_more":true,"page_token":"next"}';;
     *) exit 9;;
   esac
   ;;
 *) exit 6;;
esac`
	if err := os.WriteFile(filepath.Join(bin, "lark-cli"), []byte(mock), 0700); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := s.WorkOnce(ctx); done <- err }()
	var status Data
	for i := 0; i < 80; i++ {
		status, _ = s.LarkCollector(ctx, a, co)
		if Str(status, "status") == "waiting" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.HasPrefix(Str(status, "verification_url"), "https://accounts.feishu.cn/") {
		t.Fatal(status)
	}
	hidden, err := s.LarkCollector(ctx, Actor{ID: ID(), Roles: []string{"admin"}}, co)
	if err != nil || Str(hidden, "verification_url") != "" || Str(hidden, "link") != "" {
		t.Fatal("link exposed")
	}
	if supportCount(t, s, "SELECT count(*) FROM lark_collector_auth WHERE login_link LIKE '%sensitive%'") != 0 {
		t.Fatal("unprotected login URL")
	}
	home := s.larkHome(profile)
	if err = os.WriteFile(filepath.Join(home, "allow"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = <-done; err != nil {
		t.Fatal(err)
	}
	status, err = s.LarkCollector(ctx, a, co)
	if err != nil || Str(status, "status") != "ready" || Str(status, "user_name") != "Tester" || Str(status, "verification_url") != "" {
		t.Fatal(status, err)
	}
	if err = schedule(other, Data{"expected_version": 1}); !errors.Is(err, Forbidden) {
		t.Fatal(err)
	}
	if err = schedule(a, Data{"expected_version": 1}); err == nil {
		t.Fatal("first sync needs start")
	}
	req := Data{"expected_version": 1, "start": "2026-01-01T00:00:00Z", "end": "2026-01-02T00:00:00Z"}
	if err = schedule(a, req); err != nil {
		t.Fatal(err)
	}
	if err = schedule(a, req); !errors.Is(err, errLarkBusy) {
		t.Fatal("duplicate sync", err)
	}
	checkGroup(true)
	work := func() {
		t.Helper()
		if ok, e := s.WorkOnce(ctx); e != nil || !ok {
			t.Fatal(ok, e)
		}
	}
	work()
	checkGroup(false)
	if supportCount(t, s, "SELECT count(*) FROM source_messages WHERE platform_thread_id='omt_demo'") != 2 || supportCount(t, s, "SELECT count(*) FROM cases") != 0 {
		result, _ := one(ctx, s.DB, "SELECT to_jsonb(j) FROM jobs j WHERE kind='lark_sync'")
		t.Fatal(result)
	}
	mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "channels", ch, Data{"expected_version": 1, "poll_interval_minutes": 10})
	})
	if _, err = s.DB.Exec(ctx, "UPDATE configs SET data=data-'poll_last_attempt_at' WHERE id=$1", ch); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(home, "expired"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err = s.scheduleLarkPolls(ctx); err != nil {
		t.Fatal(err)
	}
	work()
	status, err = s.LarkCollector(ctx, a, co)
	if err != nil || Str(status, "status") != "failed" || !strings.Contains(Str(status, "detail"), "auth login") {
		t.Fatal(status, err)
	}
	if supportCount(t, s, "SELECT count(*) FROM configs WHERE id=$1 AND data->>'last_synced_at'='2026-01-02T00:00:00Z'", ch) != 1 {
		t.Fatal("cursor advanced")
	}
	if supportCount(t, s, "SELECT count(*) FROM jobs WHERE payload::text LIKE '%sensitive%' OR last_error LIKE '%sensitive%'") != 0 {
		t.Fatal("leaked CLI output")
	}
	supportConfig(t, s, "owner-routes", Data{"module": "*", "channel_id": ch, "primary_id": a.ID, "enabled": true}, nil)
	work()
	if err = s.notifyLarkExpired(ctx, profile); err != nil {
		t.Fatal(err)
	}
	op, err := one(ctx, s.DB, "SELECT to_jsonb(o) FROM external_operations o WHERE kind='notify'")
	if err != nil || supportCount(t, s, "SELECT count(*) FROM external_operations") != 1 || Str(Object(op, "target"), "channel_id") != ch {
		t.Fatal(op, err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "tenant_access_token": "bot_token", "expire": 7200})
		case "/open-apis/im/v1/messages":
			var msg Data
			if json.NewDecoder(r.Body).Decode(&msg) != nil || Str(msg, "msg_type") != "interactive" || Str(msg, "receive_id") != "oc_test" || Str(msg, "uuid") != Str(op, "id") {
				t.Error("expected interactive card in internal group")
			}
			card := Str(msg, "content")
			if !strings.Contains(card, "前往重新授权") || !strings.Contains(card, "/settings/lark-cli?connector="+co) || strings.Contains(card, "sensitive") || strings.Contains(card, profile) {
				t.Error(card)
			}
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"message_id": "om_notice"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	if _, err = s.DB.Exec(ctx, "UPDATE configs SET data=data||$2::jsonb WHERE id=$1", co, JSON(Data{"base_url": server.URL})); err != nil {
		t.Fatal(err)
	}
	work()
	if supportCount(t, s, "SELECT count(*) FROM external_operations WHERE kind='notify' AND status='succeeded' AND remote_id='om_notice'") != 1 {
		t.Fatal("expiry card was not delivered")
	}
	if err = change(a, "disconnect"); err != nil {
		t.Fatal(err)
	}
	work()
	if _, err = os.Stat(home); !os.IsNotExist(err) {
		t.Fatal("profile retained")
	}
	if err = s.scheduleLarkPolls(ctx); err != nil || supportCount(t, s, "SELECT count(*) FROM jobs WHERE status='pending'") != 0 {
		t.Fatal("disconnected poll")
	}
	for _, edit := range []struct {
		version, interval int64
		chat              string
	}{
		{2, 10, "oc_test"},
		{3, 0, "oc_changed"},
	} {
		mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
			return s.SaveConfig(ctx, tx, a, "channels", ch, Data{"expected_version": edit.version, "external_id": edit.chat})
		})
		channel, _, err := s.config(ctx, s.DB, ch, "channels")
		if err != nil || Num(channel, "poll_interval_minutes") != edit.interval || (edit.interval == 0 && Str(channel, "last_synced_at") != "") {
			t.Fatal("unexpected archive settings after channel edit", channel, err)
		}
	}
}

func TestLarkIndependentReply(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()
	co, ch := supportLarkFixture(t, s)
	mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "channels", ch, Data{"expected_version": 1, "enabled": false})
	})
	profile := ID()
	if _, err := s.DB.Exec(ctx, `INSERT INTO lark_collector_auth(connector_id,id,actor_id,app_id,purpose,status)
 VALUES($1,$2,$3,'cli_test','reply','ready'),($1,$4,$3,'cli_test','archive','ready')`, co, profile, a.ID, ID()); err != nil {
		t.Fatal(err)
	}
	c, err := s.LarkCollector(ctx, a, co)
	if err != nil {
		t.Fatal(err)
	}
	g := c["groups"].([]Data)[0]
	auth := Str(Object(c, "reply_auth"), "authorization_id")
	if !Bool(g, "lark_cli_enabled") || Bool(g, "enabled") || auth == "" {
		t.Fatal(c)
	}
	other := Actor{ID: ID(), Roles: []string{"admin"}}
	hidden, err := s.LarkCollector(ctx, other, co)
	if err != nil || Str(Object(hidden, "reply_auth"), "status") != "disconnected" {
		t.Fatal(hidden, err)
	}
	mid := ID()
	if _, err := s.DB.Exec(ctx, `INSERT INTO source_messages(id,connector_id,channel_id,external_id,content,platform_thread_id) VALUES($1,$2,$3,'om_root','hello','omt_1')`, mid, co, ch); err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	home := s.larkHome(profile)
	if err = os.MkdirAll(home, 0700); err != nil {
		t.Fatal(err)
	}
	const mock = `#!/bin/sh
set -eu
case "$1 $2" in
 'auth status')
   if test -f expired; then echo '{"error":{"type":"authentication"}}' >&2; exit 3;fi
   echo '{"appId":"cli_test","identities":{"user":{"available":true,"status":"needs_refresh","scope":"im:message.send_as_user im:message"}}}';;
 'api GET')
   test "$*" = "api GET /open-apis/im/v1/messages/om_root --as user --format json"
   if test -f denied; then echo '{"error":{"subtype":"missing_scope"}}' >&2; exit 3;fi
   echo '{"identity":"user","data":{"items":[{"message_id":"om_root","chat_id":"oc_test","deleted":false}]}}';;
 'im +messages-reply')
   case "$*" in *"--as user --message-id om_root --text - --idempotency-key "*"--format json --reply-in-thread") ;; *) exit 4;; esac
   test "$(/bin/cat)" = 'hello world'
   echo sent >> sent
   if test -f ambiguous; then exit 1;fi
   echo '{"ok":true,"identity":"user","data":{"chat_id":"oc_test","message_id":"om_sent"}}';;
 *) exit 9;;
esac`
	if err = os.WriteFile(filepath.Join(bin, "lark-cli"), []byte(mock), 0700); err != nil {
		t.Fatal(err)
	}
	b := Data{"expected_version": 2, "message_id": mid, "message_version": 1, "authorization_id": auth, "confirmed": false, "body": "hello world"}
	reply := func(who Actor) error {
		return s.transaction(ctx, func(tx pgx.Tx) error { _, e := s.ReplyLarkMessage(ctx, tx, who, ch, b); return e })
	}
	if reply(a) == nil {
		t.Fatal("no confirmation")
	}
	b["confirmed"] = true
	if reply(other) == nil {
		t.Fatal("borrowed a profile")
	}
	for _, tc := range []struct{ marker, want string }{{"denied", "failed"}, {"", "succeeded"}, {"ambiguous", "outcome_unknown"}, {"expired", "failed"}} {
		if tc.marker != "" {
			if err = os.WriteFile(filepath.Join(home, tc.marker), nil, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err = reply(a); err != nil {
			t.Fatal(err)
		}
		if ok, e := s.WorkOnce(ctx); e != nil || !ok {
			t.Fatal(ok, e)
		}
		res, e := s.LarkMessages(ctx, a, ch, "hello")
		if e != nil {
			t.Fatal(e)
		}
		messages := res["items"].([]Data)
		if len(messages) != 1 || Str(messages[0], "reply_status") != tc.want {
			t.Fatal(tc, messages)
		}
		if tc.marker != "" {
			if err = os.Remove(filepath.Join(home, tc.marker)); err != nil {
				t.Fatal(err)
			}
		}
	}
	if content, e := os.ReadFile(filepath.Join(home, "sent")); e != nil || string(content) != "sent\nsent\n" {
		t.Fatal(string(content), e)
	}
	if supportCount(t, s, "SELECT count(*) FROM lark_collector_auth WHERE purpose='archive' AND status='ready'") != 1 || supportCount(t, s, "SELECT count(*) FROM jobs WHERE kind='lark_auth_notice'") != 1 {
		t.Fatal("wrong session invalidated")
	}
	if err = s.checkLarkSessions(ctx); err != nil {
		t.Fatal(err)
	}
	if err = s.checkLarkSessions(ctx); err != nil || supportCount(t, s, "SELECT count(*) FROM jobs WHERE kind='lark_auth_notice'") != 2 {
		t.Fatal("one alert per expired session", err)
	}
}
