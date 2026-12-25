package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"agentowl/backend/internal/integration"
	"github.com/jackc/pgx/v5"
)

func TestLarkBotHistoryIdentity(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()
	co, ch := supportLarkFixture(t, s)
	var denied, incomplete atomic.Bool
	var threads atomic.Int32
	denied.Store(true)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		enc := json.NewEncoder(w)
		if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
			_ = enc.Encode(Data{"code": 0, "tenant_access_token": "bot", "expire": 7200})
			return
		}
		if r.Method != "GET" || r.URL.Path != "/open-apis/im/v1/messages" {
			t.Error("unexpected request", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if denied.Load() {
			_ = enc.Encode(Data{"code": 230027, "msg": "denied"})
			return
		}
		q := r.URL.Query()
		msg := Data{"message_id": "om_root", "msg_type": "text", "chat_id": "oc_test", "thread_id": "omt_one", "create_time": "1767225660000", "body": Data{"content": `{"text":"hello"}`}, "sender": Data{"id": "ou_user", "sender_type": "user"}}
		data := Data{"items": []Data{msg}, "has_more": false}
		if incomplete.Load() {
			delete(data, "has_more")
		}
		switch q.Get("container_id_type") {
		case "chat":
			if q.Get("container_id") != "oc_test" {
				t.Error("wrong group")
			}
			if q.Get("page_size") != "1" {
				switch q.Get("start_time") {
				case "1767225600":
					if q.Get("page_token") == "" {
						data["page_token"] = "p2"
						data["has_more"] = true
					} else if q.Get("page_token") != "p2" {
						t.Error("cursor missing")
					}
				case "1767225900":
					data["items"] = []Data{}
				default:
					t.Error("invalid history range", q.Get("start_time"))
				}
			}
		case "thread":
			if q.Get("container_id") != "omt_one" || q.Has("start_time") || q.Has("end_time") {
				t.Error("invalid thread filter")
			}
			n := threads.Add(1)
			msg["message_id"] = "om_child"
			if n == 2 {
				msg["message_id"] = "om_later"
				msg["create_time"] = "1767226440000"
			}
		default:
			t.Error("invalid container type")
		}
		_ = enc.Encode(Data{"code": 0, "data": data})
	}))
	defer api.Close()
	if _, err := s.DB.Exec(ctx, "UPDATE configs SET data=data||$2::jsonb WHERE id=$1", co, JSON(Data{"base_url": api.URL})); err != nil {
		t.Fatal(err)
	}
	save := func(b Data) error {
		return s.transaction(ctx, func(tx pgx.Tx) error { _, e := s.SaveConfig(ctx, tx, a, "channels", ch, b); return e })
	}
	update := Data{"expected_version": 1, "lark_sync_identity": "bot", "lark_reply_identity": "user", "lark_events_enabled": false}
	if err := save(update); err == nil || !strings.Contains(err.Error(), "im:message.group_msg") {
		t.Fatal("missing scope ignored", err)
	}
	if err := save(Data{"expected_version": 1, "lark_sync_identity": "other"}); err == nil {
		t.Fatal("invalid sync identity")
	}
	denied.Store(false)
	incomplete.Store(true)
	if err := save(update); err == nil {
		t.Fatal("incomplete bot history accepted")
	}
	incomplete.Store(false)
	if err := save(update); err != nil {
		t.Fatal(err)
	}
	state, err := s.LarkCollector(ctx, a, co)
	if err != nil {
		t.Fatal(err)
	}
	group := state["groups"].([]Data)[0]
	if Str(group, "lark_sync_identity") != "bot" || Str(group, "lark_reply_identity") != "user" || Str(state, "status") != "disconnected" {
		t.Fatal(group)
	}
	req := Data{"start": "2026-01-01T00:00:00Z", "end": "2026-01-01T00:10:00Z", "expected_version": 2}
	if err = s.transaction(ctx, func(tx pgx.Tx) error { _, e := s.ScheduleResource(ctx, tx, a, "channels", ch, req); return e }); err != nil {
		t.Fatal(err)
	}
	if _, _, err = runLarkImport(t, s, Data{"app_id": "cli_test", "chat_id": "oc_test", "start": req["start"]}, nil, true); err == nil {
		t.Fatal("host CLI bypassed bot selection")
	}
	work := func() {
		t.Helper()
		if ok, e := s.WorkOnce(ctx); !ok || e != nil {
			t.Fatal(ok, e)
		}
	}
	work()
	if supportCount(t, s, "SELECT count(*) FROM source_messages WHERE content='hello'") != 2 || supportCount(t, s, "SELECT count(*) FROM cases") != 0 || supportCount(t, s, "SELECT count(*) FROM external_operations") != 0 {
		t.Fatal("history not silent or not deduplicated")
	}
	if err = save(Data{"expected_version": 2, "poll_interval_minutes": 15}); err != nil {
		t.Fatal(err)
	}
	poll := func() {
		t.Helper()
		if _, err = s.DB.Exec(ctx, "UPDATE configs SET data=data-'poll_last_attempt_at' WHERE id=$1", ch); err != nil {
			t.Fatal(err)
		}
		if err = s.scheduleLarkPolls(ctx); err != nil {
			t.Fatal(err)
		}
		work()
	}
	denied.Store(true)
	poll()
	if supportCount(t, s, "SELECT count(*) FROM configs WHERE id=$1 AND data->>'last_synced_at'=$2 AND data->>'poll_last_error' LIKE '%im:message.group_msg%'", ch, req["end"]) != 1 || supportCount(t, s, "SELECT count(*) FROM jobs WHERE kind='lark_auth_notice'") != 0 {
		t.Fatal("permission denial advanced cursor or expired CLI")
	}
	denied.Store(false)
	poll()
	if threads.Load() != 2 || supportCount(t, s, "SELECT count(*) FROM source_messages WHERE external_id='om_later'") != 1 {
		t.Fatal("old thread skipped")
	}
	if err = save(Data{"expected_version": 3, "lark_sync_identity": "off"}); err != nil {
		t.Fatal(err)
	}
	if err = s.syncLark(ctx, Data{"channel_id": ch, "identity": "bot", "version": 3}); err == nil {
		t.Fatal("old job survived switch")
	}
}

func TestLarkRealtimeEvents(t *testing.T) {
	f := newFeedbackFixture(t, "feishu")
	s, a, ctx := f.s, f.actor, context.Background()
	if _, err := s.DB.Exec(ctx, `UPDATE configs SET data=data||'{"auto_join_groups":true}'::jsonb WHERE id=$1`, f.connector); err != nil {
		t.Fatal(err)
	}
	receive := func(id string) Data {
		t.Helper()
		msg := supportMessage("om_"+id, "@_user_1 question", time.Now())
		Object(msg, "message")["mentions"] = []Data{{"id": Data{"open_id": "ou_bot"}}}
		h, b := supportSigned(t, id, "im.message.receive_v1", msg)
		result, err := s.IngestWebhook(ctx, "feishu", f.connector, h, b)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	save := func(version int, enabled bool) Data {
		return mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
			return s.SaveConfig(ctx, tx, a, "channels", f.channel, Data{"expected_version": version, "lark_events_enabled": enabled})
		})
	}
	queued := receive("before")
	ch := save(1, false)
	if !Bool(ch, "enabled") || larkReplyIdentity(ch) != "bot" || larkSyncIdentity(ch) != "user" {
		t.Fatal("event switch changed channel identities", ch)
	}
	if !Bool(receive("paused"), "ignored") || supportCount(t, s, "SELECT count(*) FROM ingest_events WHERE event_id='paused'") != 0 {
		t.Fatal("paused group received a live mention")
	}
	if err := s.consumeSupportEvent(ctx, Str(queued, "id")); err != nil || supportCount(t, s, "SELECT count(*) FROM source_messages WHERE external_id='om_before'") != 0 {
		t.Fatal("queued event escaped pause", err)
	}
	f.send(t)
	save(2, true)
	if !Bool(receive("after"), "accepted") {
		t.Fatal("re-enabled group ignored a live mention")
	}
}

func TestLarkLegacyGroupOptIn(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()
	co, _ := supportLarkFixture(t, s)
	save := func(id string, update Data) Data {
		return mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
			return s.SaveConfig(ctx, tx, a, "channels", id, update)
		})
	}
	ch := save("", Data{"name": "new", "connector_id": co, "external_id": "oc_new", "lark_events_enabled": false})
	if !Bool(ch, "enabled") || ch["lark_events_enabled"] != false || larkReplyIdentity(ch) != "bot" {
		t.Fatal(ch)
	}
	for _, sender := range []string{"bot", "user"} {
		id := supportConfig(t, s, "channels", Data{"connector_id": co, "external_id": "oc_" + ID(), "reply_mode": "draft", "enabled": false, "lark_cli_enabled": true}, nil)
		ch = save(id, Data{"expected_version": 1, "lark_events_enabled": false})
		if Bool(ch, "enabled") || larkReplyIdentity(ch) != "user" {
			t.Fatal("legacy group unexpectedly reactivated", ch)
		}
		update := Data{"expected_version": 2, "lark_events_enabled": true}
		if sender == "bot" {
			update = Data{"expected_version": 2, "lark_reply_identity": "bot"}
		}
		ch = save(id, update)
		if !Bool(ch, "enabled") || Bool(ch, "lark_events_enabled") != (sender == "user") || larkReplyIdentity(ch) != sender || larkSyncIdentity(ch) != "user" {
			t.Fatal("legacy group settings coupled", ch)
		}
	}
	removed := supportConfig(t, s, "channels", Data{"connector_id": co, "external_id": "oc_left", "reply_mode": "draft", "enabled": false, "bot_removed": true}, nil)
	ch = save(removed, Data{"expected_version": 1, "lark_events_enabled": true})
	if Bool(ch, "enabled") || !Bool(ch, "bot_removed") {
		t.Fatal("bot removal bypassed", ch)
	}
	if err := s.transaction(ctx, func(tx pgx.Tx) error {
		_, err := s.SaveConfig(ctx, tx, a, "channels", removed, Data{"expected_version": 2, "lark_reply_identity": "bot"})
		return err
	}); err == nil {
		t.Fatal("removed bot could be selected for replies")
	}
}

func TestLarkReplyChoiceAndApproval(t *testing.T) {
	f := newFeedbackFixture(t, "feishu")
	s, a, ctx := f.s, f.actor, context.Background()
	body := Data{"expected_version": 1, "message_id": f.source, "message_version": 1, "body": "from bot", "confirmed": true}
	op := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) { return s.ReplyLarkMessage(ctx, tx, a, f.channel, body) })
	if err := s.dispatchExternal(ctx, Str(op, "id")); err != nil {
		t.Fatal(err)
	}
	if supportCount(t, s, "SELECT count(*) FROM external_operations WHERE kind='lark_bot_reply' AND status='succeeded'") != 1 {
		t.Fatal("default bot did not send")
	}
	profile := ID()
	if _, err := s.DB.Exec(ctx, `INSERT INTO lark_collector_auth(connector_id,id,actor_id,app_id,purpose,status) VALUES($1,$2,$3,'cli_test','reply','ready')`, f.connector, profile, a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE configs SET data=data||'{"lark_sync_identity":"bot","lark_cli_enabled":false,"lark_reply_identity":"user"}'::jsonb WHERE id=$1`, f.channel); err != nil {
		t.Fatal(err)
	}
	body["lark_reply_identity"] = "bot"
	op = mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) { return s.ReplyLarkMessage(ctx, tx, a, f.channel, body) })
	if err := s.dispatchExternal(ctx, Str(op, "id")); err != nil || len(f.sent) != 2 {
		t.Fatal("one-time bot override", err)
	}
	if _, err := s.DB.Exec(ctx, `UPDATE configs SET data=data||'{"enabled":false}'::jsonb WHERE id=$1`, f.channel); err != nil {
		t.Fatal(err)
	}
	if err := s.transaction(ctx, func(tx pgx.Tx) error { _, e := s.ReplyLarkMessage(ctx, tx, a, f.channel, body); return e }); err == nil {
		t.Fatal("disabled bot allowed")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	if err := os.MkdirAll(s.larkHome(profile), 0700); err != nil {
		t.Fatal(err)
	}
	const mock = `#!/bin/sh
set -eu
case "$1 $2" in
 'auth status') echo '{"appId":"cli_test","identities":{"user":{"available":true,"status":"ready","scope":"im:message.send_as_user im:message"}}}';;
 'api GET') echo '{"identity":"user","data":{"items":[{"message_id":"om_source","chat_id":"oc_test","deleted":false}]}}';;
 'im +messages-reply')
  test "$(/bin/cat)" = 'approved reply'
  case "$*" in *"--as user --message-id om_source"*) ;; *) exit 4;; esac
  echo '{"ok":true,"identity":"user","data":{"chat_id":"oc_test","message_id":"om_personal"}}';;
 *) exit 9;;
esac`
	if err := os.WriteFile(filepath.Join(bin, "lark-cli"), []byte(mock), 0700); err != nil {
		t.Fatal(err)
	}
	reply := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.CreateReply(ctx, tx, a, Str(f.c, "id"), Data{"body": "approved reply", "expected_version": Num(f.c, "version")})
	})
	submit := Data{"expected_version": Num(reply, "version")}
	if err := s.transaction(ctx, func(tx pgx.Tx) error { _, e := s.SubmitReply(ctx, tx, a, Str(reply, "id"), submit); return e }); err == nil {
		t.Fatal("implicit personal send")
	}
	submit["confirmed"], submit["authorization_id"] = true, Hash([]byte(profile))
	ap := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) { return s.SubmitReply(ctx, tx, a, Str(reply, "id"), submit) })
	if Str(ap, "status") != "pending" || Str(Object(ap, "action"), "lark_reply_identity") != "user" {
		t.Fatal(ap)
	}
	mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.Decide(ctx, tx, a, Str(ap, "id"), Data{"decision": "approve", "expected_version": Num(ap, "version")})
	})
	if err := s.executeApproval(ctx, Str(ap, "id")); err != nil {
		t.Fatal(err)
	}
	userOp, err := one(ctx, s.DB, "SELECT to_jsonb(o) FROM external_operations o WHERE approval_id=$1", Str(ap, "id"))
	if err != nil || !personalReply(userOp) {
		t.Fatal(userOp, err)
	}
	if retry, err := s.retryExternal(ctx, userOp, context.DeadlineExceeded); retry || err != nil {
		t.Fatal("personal reply must not be retried", err)
	}
	if err = s.dispatchExternal(ctx, Str(userOp, "id")); err != nil {
		t.Fatal(err)
	}
	if supportCount(t, s, "SELECT count(*) FROM external_operations WHERE remote_id='om_personal' AND status='succeeded'") != 1 || supportCount(t, s, "SELECT count(*) FROM replies WHERE id=$1 AND status='sent'", Str(reply, "id")) != 1 || len(f.sent) != 2 {
		t.Fatal("personal reply did not use confirmed identity")
	}
}

func TestLarkRepliesOff(t *testing.T) {
	f := newFeedbackFixture(t, "feishu")
	s, a, ctx := f.s, f.actor, context.Background()
	draft := func() Data {
		return mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
			return s.CreateReply(ctx, tx, a, Str(f.c, "id"), Data{"body": "draft", "expected_version": Num(f.c, "version")})
		})
	}
	r := draft()
	ap := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SubmitReply(ctx, tx, a, Str(r, "id"), Data{"expected_version": Num(r, "version")})
	})
	msg := Data{"expected_version": 1, "message_id": f.source, "message_version": 1, "body": "test", "confirmed": true}
	op := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) { return s.ReplyLarkMessage(ctx, tx, a, f.channel, msg) })
	save := func(version int, identity string) Data {
		return mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
			return s.SaveConfig(ctx, tx, a, "channels", f.channel, Data{"expected_version": version, "lark_reply_identity": identity})
		})
	}
	ch := save(1, "off")
	if !Bool(ch, "enabled") || larkSyncIdentity(ch) != "user" || larkReplyIdentity(ch) != "off" {
		t.Fatal(ch)
	}
	if err := s.dispatchExternal(ctx, Str(op, "id")); err != nil || len(f.sent) != 0 ||
		supportCount(t, s, "SELECT count(*) FROM external_operations WHERE id=$1 AND status='failed'", Str(op, "id")) != 1 {
		t.Fatal("queued reply escaped", err)
	}
	if err := s.transaction(ctx, func(tx pgx.Tx) error {
		_, e := s.Decide(ctx, tx, a, Str(ap, "id"), Data{"decision": "approve", "expected_version": Num(ap, "version")})
		return e
	}); err != errLarkReplyOff {
		t.Fatal("old approval allowed", err)
	}
	msg["expected_version"] = 2
	for _, sender := range []string{"", "bot", "user"} {
		if sender != "" {
			msg["lark_reply_identity"] = sender
		}
		if err := s.transaction(ctx, func(tx pgx.Tx) error {
			_, e := s.ReplyLarkMessage(ctx, tx, a, f.channel, msg)
			return e
		}); err != errLarkReplyOff {
			t.Fatal("archive reply override allowed", sender, err)
		}
	}
	r = draft()
	if err := s.transaction(ctx, func(tx pgx.Tx) error {
		_, e := s.SubmitReply(ctx, tx, a, Str(r, "id"), Data{"expected_version": Num(r, "version"), "lark_reply_identity": "bot"})
		return e
	}); err != errLarkReplyOff {
		t.Fatal("draft override allowed", err)
	}
	if err := s.transaction(ctx, func(tx pgx.Tx) error {
		_, _, e := s.persistEvent(ctx, tx, f.connector, ch, integration.Event{ID: "new", Kind: "im.message.receive_v1", ChannelID: "oc_test", MessageID: "om_new", Text: "test"})
		return e
	}); err != nil || supportCount(t, s, "SELECT count(*) FROM external_operations WHERE kind='read_mark'") != 0 {
		t.Fatal("unexpected typing reaction", err)
	}
	if items, err := s.LarkMessages(ctx, a, f.channel, "om_source"); err != nil || len(items["items"].([]Data)) != 1 {
		t.Fatal("archive unavailable", err)
	}
	if larkReplyIdentity(save(2, "bot")) != "bot" {
		t.Fatal("could not re-enable replies")
	}
}
