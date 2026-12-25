package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestLarkArchiveAnalysis(t *testing.T) {
	ctx := context.Background()
	s, a := testService(t)
	_, ch := supportLarkFixture(t, s)
	if _, err := s.DB.Exec(ctx, `UPDATE configs SET data=data||'{"reply_mode":"mentions","enabled":false,"lark_cli_enabled":true,"lark_reply_identity":"off","lark_events_enabled":false}' WHERE id=$1`, ch); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	expectNoBytedCLI(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		calls.Add(1)
		if strings.Contains(string(b), "argos_diagnosis") {
			t.Error("archive unexpectedly received a log lookup")
		}
		if strings.Contains(string(b), "ignored-") {
			t.Error("non-user message sent for analysis")
		}
		relevance := "out_of_scope"
		if strings.Contains(string(b), "登录失败") {
			relevance = "in_scope"
		}
		supportModelResponse(w, Data{"support_relevance": relevance, "type": "bug", "module": "auth", "title": "飞书 CLI 登录失败", "reason": "用户反馈无法登录", "missing_info": []string{}, "needs_human": false})
	}))
	defer server.Close()
	saveModelSettingTest(t, s, a, Data{"expected_version": 0, "enabled": true, "base_url": server.URL, "allow_http": true, "model_name": "test"})
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	msg := func(id, thread, body string, offset int) Data {
		return Data{"message_id": "om_" + id, "msg_type": "text", "thread_id": "omt_" + thread, "content": body, "create_time": at.Add(time.Duration(offset) * time.Minute), "sender": Data{"id": "ou_user", "sender_type": "user"}}
	}
	first := msg("root", "one", "登录失败 "+sampleLogID, 1)
	bot := msg("bot", "one", "ignored-bot", 3)
	bot["sender"] = Data{"sender_type": "app", "id": "cli_test"}
	deleted := msg("gone", "one", "ignored-deleted", 4)
	deleted["deleted"] = true
	system := msg("system", "sys", "ignored-system", 5)
	system["msg_type"] = "system"
	req := Data{"app_id": "cli_test", "chat_id": "oc_test", "start": at, "end": at.Add(10 * time.Minute)}
	batch := []Data{first, msg("reply", "one", "如何处理", 2), msg("chat", "two", "谢谢", 0), bot, deleted, system}
	if _, _, err := runLarkImport(t, s, req, batch, false); err == nil {
		t.Fatal("incomplete sync accepted")
	}
	scan := func() {
		t.Helper()
		if err := s.scheduleLarkAnalysis(ctx); err != nil {
			t.Fatal(err)
		}
	}
	scan()
	if supportCount(t, s, "SELECT count(*) FROM jobs") != 0 {
		t.Fatal("incomplete sync analyzed")
	}
	if _, _, err := runLarkImport(t, s, req, batch, true); err != nil {
		t.Fatal(err)
	}
	// Rows archived before this upgrade have neither chat_id nor an analysis flag.
	if _, err := s.DB.Exec(ctx, "UPDATE source_messages SET cli_metadata=cli_metadata-'chat_id'"); err != nil {
		t.Fatal(err)
	}
	scan()
	scan()
	if supportCount(t, s, "SELECT count(*) FROM jobs WHERE kind='lark_analyze'") != 2 {
		t.Fatal("expected exactly two archived threads")
	}
	drainJobsTest(t, s, 5)
	if calls.Load() != 2 || supportCount(t, s, `SELECT count(*) FROM cases WHERE status='open' AND title='飞书 CLI 登录失败' AND description LIKE '%如何处理%' AND environment->>'historical'='true'`) != 1 || supportCount(t, s, "SELECT count(*) FROM source_messages WHERE case_id IS NOT NULL") != 2 {
		t.Fatal("history analysis did not group and classify", calls.Load())
	}
	if _, _, err := runLarkImport(t, s, req, batch, true); err != nil {
		t.Fatal(err)
	}
	scan()
	if supportCount(t, s, "SELECT count(*) FROM jobs WHERE kind='lark_analyze'") != 2 {
		t.Fatal("duplicate classification")
	}
	next := Data{"app_id": "cli_test", "chat_id": "oc_test", "end": at.Add(25 * time.Minute)}
	if _, _, err := runLarkImport(t, s, next, []Data{msg("follow", "one", "仍然有问题", 16), msg("new", "new", "另一个登录失败", 17)}, true); err != nil {
		t.Fatal(err)
	}
	scan()
	drainJobsTest(t, s, 5)
	if calls.Load() != 3 || supportCount(t, s, "SELECT count(*) FROM cases") != 2 || supportCount(t, s, `SELECT count(*) FROM cases WHERE description LIKE '%仍然有问题%' AND environment->>'last_message_id'='om_follow'`) != 1 {
		t.Fatal("incremental analysis lost follow-up or duplicated case", calls.Load())
	}
	recall := msg("new", "new", "", 17)
	recall["deleted"] = true
	next["end"] = at.Add(30 * time.Minute)
	if _, _, err := runLarkImport(t, s, next, []Data{recall}, true); err != nil {
		t.Fatal(err)
	}
	scan()
	drainJobsTest(t, s, 5)
	if supportCount(t, s, `SELECT count(*) FROM cases WHERE status='closed' AND title='已撤回的用户问题' AND description='' AND summary=''`) != 1 {
		t.Fatal("a recalled question remained visible")
	}
	if err := s.MaintainSupport(ctx); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"ingest_events", "replies", "external_operations", "task_inputs", "approvals"} {
		if supportCount(t, s, "SELECT count(*) FROM "+table) != 0 {
			t.Fatal("archive side effect", table)
		}
	}
	if supportCount(t, s, "SELECT count(*) FROM jobs WHERE kind<>'lark_analyze' OR status<>'succeeded'") != 0 {
		t.Fatal("unexpected jobs")
	}
}

func TestLarkArchiveOwnerScopes(t *testing.T) {
	const scope = "凭证续期与失效，不含表格同步"
	for _, tc := range []struct {
		name, relevance, module string
		scoped, wantCase        bool
	}{
		{"fallback", "in_scope", "tables", false, true},
		{"match", "in_scope", "auth", true, true},
		{"unrelated", "out_of_scope", "auth", true, false},
		{"insufficient", "uncertain", "auth", true, false},
		{"unknown_module", "in_scope", "tables", true, false},
		{"scope_changed", "in_scope", "auth", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, actor := testService(t)
			connector, channel := supportLarkFixture(t, s)
			for _, route := range []Data{
				{"module": "*", "enabled": true, "focus_scope": "wildcard scope"},
				{"module": "disabled", "enabled": false, "focus_scope": "disabled scope"},
				{"module": "unset", "enabled": true},
			} {
				supportConfig(t, s, "owner-routes", route, nil)
			}
			if tc.scoped {
				mutateTest(t, s, actor, func(tx pgx.Tx) (Data, error) {
					return s.SaveConfig(ctx, tx, actor, "owner-routes", "", Data{"module": "auth", "primary_id": actor.ID, "enabled": true, "focus_scope": " " + scope + " "})
				})
			}
			var calls atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				var req struct{ Messages []struct{ Content string } }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
					t.Errorf("unexpected classifier request: %v", err)
					return
				}
				input := req.Messages[1].Content
				if strings.Contains(input, `"oncall_scopes":`) != tc.scoped || tc.scoped && !strings.Contains(input, `"oncall_scopes":{"auth":"`+scope+`"}`) {
					t.Error("wrong scopes in classifier input:", input)
				}
				if tc.name == "scope_changed" {
					if _, err := s.DB.Exec(ctx, `UPDATE configs SET data=data||'{"enabled":false}' WHERE kind='owner-routes' AND name='auth'`); err != nil {
						t.Error(err)
					}
				}
				supportModelResponse(w, Data{"support_relevance": tc.relevance, "type": "question", "module": tc.module, "title": "凭证无法续期", "reason": "测试范围判断", "missing_info": []string{}, "needs_human": false})
			}))
			defer server.Close()
			saveModelSettingTest(t, s, actor, Data{"expected_version": 0, "enabled": true, "base_url": server.URL, "allow_http": true, "model_name": "test"})
			at := time.Now().UTC().Add(-time.Hour)
			req := Data{"app_id": "cli_test", "chat_id": "oc_test", "start": at, "end": at.Add(2 * time.Minute)}
			msg := Data{"message_id": "om_scope", "msg_type": "text", "content": "昨天能用，今天续期失败", "create_time": at.Add(time.Minute)}
			if _, _, err := runLarkImport(t, s, req, []Data{msg}, true); err != nil {
				t.Fatal(err)
			}
			err := s.analyzeLarkThread(ctx, Data{"channel_id": channel, "connector_id": connector, "chat_id": "oc_test", "thread_id": "om_scope", "job_key": "scope-test"})
			if calls.Load() != 1 {
				t.Fatalf("expected one classification, got %d", calls.Load())
			}
			if tc.name == "scope_changed" {
				var stale *Error
				if !errors.As(err, &stale) || stale.Code != "source_pending" || supportCount(t, s, `SELECT count(*) FROM source_messages WHERE cli_metadata ? 'analyzed'`) != 0 {
					t.Fatal("stale decision did not stay pending", err)
				}
			} else if err != nil || supportCount(t, s, `SELECT count(*) FROM source_messages WHERE cli_metadata ? 'analyzed'`) != 1 {
				t.Fatal("analysis did not finish", err)
			}
			if (supportCount(t, s, "SELECT count(*) FROM cases") != 0) != tc.wantCase || tc.wantCase && supportCount(t, s, "SELECT count(*) FROM cases WHERE module=$1", tc.module) != 1 {
				t.Fatal("unexpected case or module")
			}
		})
	}
}

func TestOwnerRouteScopeEdits(t *testing.T) {
	s, actor := testService(t)
	ctx := context.Background()
	var route Data
	save := func(fields Data) {
		t.Helper()
		fields["expected_version"] = Num(route, "version")
		route = mutateTest(t, s, actor, func(tx pgx.Tx) (Data, error) {
			return s.SaveConfig(ctx, tx, actor, "owner-routes", Str(route, "id"), fields)
		})
	}
	save(Data{"module": "auth", "primary_id": actor.ID, "focus_scope": " 登录与续期 "})
	save(Data{"claim_minutes": 30})
	if Str(route, "focus_scope") != "登录与续期" {
		t.Fatal("unrelated edit lost scope", route)
	}
	save(Data{"focus_scope": ""})
	if _, exists := route["focus_scope"]; exists {
		t.Fatal("could not clear scope")
	}
	save(Data{"module": "*", "focus_scope": "所有问题"})
	if _, exists := route["focus_scope"]; exists {
		t.Fatal("wildcard route retained an AI scope")
	}
}

func TestLarkAnalysisJoinsLiveThread(t *testing.T) {
	ctx := context.Background()
	s, a := testService(t)
	co, ch := supportLarkFixture(t, s)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	req := Data{"app_id": "cli_test", "chat_id": "oc_test", "start": at, "end": at.Add(10 * time.Minute)}
	m := Data{"message_id": "om_reply", "thread_id": "omt_live", "msg_type": "text", "content": "补充信息", "create_time": at.Add(time.Minute)}
	if _, _, err := runLarkImport(t, s, req, []Data{m}, true); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("live thread reclassified") }))
	defer server.Close()
	saveModelSettingTest(t, s, a, Data{"expected_version": 0, "enabled": true, "base_url": server.URL, "allow_http": true, "model_name": "test"})
	if err := s.scheduleLarkAnalysis(ctx); err != nil {
		t.Fatal(err)
	}
	// A newer native event wins even if it was processed after the archive watermark.
	c := supportCase(t, s, a, ch)
	if _, err := s.DB.Exec(ctx, `INSERT INTO source_messages(id,connector_id,channel_id,external_id,case_id,actor_id,thread_id,content,source_revision)
		VALUES ($1,$2,$3,'om_live',$4,'ou_user','omt_live','live message','1')`, ID(), co, ch, Str(c, "id")); err != nil {
		t.Fatal(err)
	}
	// SaveCase also queued its own classifier. Run only the earlier archive job.
	if ok, err := s.WorkOnce(ctx); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if supportCount(t, s, "SELECT count(*) FROM source_messages WHERE case_id=$1", Str(c, "id")) != 2 || supportCount(t, s, "SELECT count(*) FROM cases") != 1 {
		t.Fatal("sync and native delivery produced separate cases")
	}
}

func TestLarkIncrementalThreadRotation(t *testing.T) {
	s, _ := testService(t)
	ctx := context.Background()
	co, ch := supportLarkFixture(t, s)
	at := time.Now().UTC().Add(-48 * time.Hour).Truncate(time.Second)
	req := Data{"app_id": "cli_test", "chat_id": "oc_test", "start": at.Add(-time.Hour), "end": at}
	if _, _, err := runLarkImport(t, s, req, nil, true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO source_sync_status(connector_id,channel_id,thread_key,synced_until,coverage)
 SELECT $1,$2,'omt_'||lpad(i::text,4,'0'),$3,'{"chat_id":"oc_test"}' FROM generate_series(1,$4::int) i`, co, ch, at, larkThreadBatch+1); err != nil {
		t.Fatal(err)
	}
	id := fmt.Sprintf("omt_%04d", larkThreadBatch+1)
	next := Data{"app_id": "cli_test", "chat_id": "oc_test", "end": at.Add(30 * time.Minute)}
	plan, _, err := runLarkImport(t, s, next, nil, true)
	if err != nil || len(Strings(plan, "threads")) != larkThreadBatch || contains(Strings(plan, "threads"), id) {
		t.Fatal(plan, err)
	}
	if supportCount(t, s, "SELECT count(*) FROM source_sync_status WHERE channel_id=$1 AND thread_key=$2 AND synced_until=$3", ch, id, at) != 1 {
		t.Fatal("skipped thread cursor advanced")
	}
	// A manual backfill spanning the group cursor does not cover the older thread gap.
	req["start"], req["end"] = at.Add(25*time.Minute), at.Add(40*time.Minute)
	if _, _, err := runLarkImport(t, s, req, nil, true); err != nil {
		t.Fatal(err)
	}
	next["end"] = at.Add(time.Hour)
	late := Data{"message_id": "om_late", "thread_id": id, "msg_type": "text", "content": "上轮回复", "create_time": at.Add(10 * time.Minute)}
	plan, receipt, err := runLarkImport(t, s, next, []Data{late}, true)
	if err != nil || !contains(Strings(plan, "threads"), id) || Num(receipt, "changed") != 1 {
		t.Fatal("reply predating group cursor lost", receipt, err)
	}
}

func TestLarkWaitingProfileDoesNotBlockWorker(t *testing.T) {
	s, _ := testService(t)
	ctx := context.Background()
	if err := s.transaction(ctx, func(tx pgx.Tx) error {
		for _, name := range []string{"active", "waiting"} {
			if err := enqueue(ctx, tx, "lark_sync", name, Data{"profile": "shared"}, 0); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, `UPDATE jobs SET status='running',lease_until=now()+interval '1 minute' WHERE dedupe_key='active'`)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkOnce(ctx); err != nil || ok {
		t.Fatal("picked a blocked job", ok, err)
	}
}
