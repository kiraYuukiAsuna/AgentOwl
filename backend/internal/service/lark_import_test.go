package service

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func runLarkImport(t *testing.T, s *Service, req Data, messages []Data, done bool) (Data, Data, error) {
	t.Helper()
	var in, out bytes.Buffer
	enc := json.NewEncoder(&in)
	enc.Encode(req)
	if len(messages) > 0 {
		enc.Encode(Data{"messages": messages})
	}
	if done {
		enc.Encode(Data{"done": true})
	}
	err := s.ImportLark(context.Background(), &in, &out)
	var plan, summary Data
	dec := json.NewDecoder(&out)
	if err == nil {
		if dec.Decode(&plan) != nil || dec.Decode(&summary) != nil {
			t.Fatal("missing import plan or receipt")
		}
	}
	return plan, summary, err
}

func TestLarkUserArchive(t *testing.T) {
	ctx := context.Background()
	s, _ := testService(t)
	connector, channel := supportLarkFixture(t, s)
	at := time.Now().UTC().Add(-time.Hour).Truncate(time.Minute)
	req := Data{"app_id": "cli_test", "chat_id": "oc_test", "start": at.Add(-time.Hour), "end": at.Add(20 * time.Minute)}
	root := Data{"message_id": "om_root", "msg_type": "text", "thread_id": "omt_old", "content": "登录失败", "create_time": at.Format("2006-01-02 15:04"), "sender": Data{"id": "ou_user", "name": "张工"}, "mentions": []Data{{"id": "ou_bot", "key": "@_user_1", "name": "机器人"}}}
	attachment := Data{"message_id": "om_file", "msg_type": "file", "thread_id": "omt_old", "content": "access_token=hidden", "create_time": at.Add(time.Minute), "resources": []Data{{"key": "file_1", "type": "file", "local_path": "/private/file"}}}
	for i, want := range []int64{2, 0} {
		_, result, err := runLarkImport(t, s, req, []Data{root, attachment, root, {"message_id": "om_boundary", "msg_type": "text", "create_time": req["end"]}}, true)
		if err != nil || Num(result, "changed") != want {
			t.Fatalf("run %d: %v %v", i, result, err)
		}
	}
	if supportCount(t, s, `SELECT count(*) FROM source_messages WHERE sender_name='张工' AND actor_id='ou_user' AND 'ou_bot'=ANY(mentioned_subjects) AND cli_metadata->'mentions'->0->>'key'='@_user_1'`) != 1 {
		t.Fatal("missing sender or mentions")
	}
	if supportCount(t, s, "SELECT count(*) FROM source_message_versions") != 2 || supportCount(t, s, "SELECT count(*) FROM source_message_files") != 1 || supportCount(t, s, "SELECT count(*) FROM source_messages WHERE content LIKE '%hidden%'") != 0 {
		t.Fatal("unstable versions or unredacted data")
	}
	next := Data{"app_id": "cli_test", "chat_id": "oc_test", "end": at.Add(40 * time.Minute)}
	reply := Data{"message_id": "om_reply", "thread_id": "omt_old", "create_time": at.Add(30 * time.Minute), "msg_type": "text", "content": "追问"}
	if _, _, err := runLarkImport(t, s, next, []Data{reply}, false); err == nil {
		t.Fatal("truncated run succeeded")
	}
	if supportCount(t, s, `SELECT count(*) FROM source_sync_status WHERE channel_id=$1 AND last_error<>'' AND synced_until=$2`, channel, req["end"]) != 1 {
		t.Fatal("failed sync advanced cursor or lost error")
	}
	plan, result, err := runLarkImport(t, s, next, []Data{reply}, true)
	if err != nil || Str(plan, "start") != at.Add(15*time.Minute).Format(time.RFC3339) || strings.Join(Strings(plan, "threads"), ",") != "omt_old" || Num(result, "changed") != 0 {
		t.Fatal(plan, result, err)
	}
	reply["updated"], reply["content"], reply["update_time"] = true, "编辑", at.Add(33*time.Minute)
	if _, _, err = runLarkImport(t, s, next, []Data{reply}, true); err != nil {
		t.Fatal(err)
	}
	if supportCount(t, s, "SELECT count(*) FROM source_messages WHERE external_id='om_reply' AND content='编辑' AND version=2") != 1 {
		t.Fatal("edit missing")
	}
	reply["deleted"] = true
	if _, _, err = runLarkImport(t, s, next, []Data{reply}, true); err != nil {
		t.Fatal(err)
	}
	if supportCount(t, s, "SELECT count(*) FROM source_messages WHERE deleted AND content=''") != 1 {
		t.Fatal("deletion missing")
	}
	for _, table := range []string{"cases", "ingest_events", "jobs", "external_operations", "replies", "task_inputs"} {
		if supportCount(t, s, "SELECT count(*) FROM "+table) != 0 {
			t.Fatal("silent archive touched", table)
		}
	}
	// A real event must still be able to claim an already archived message once.
	h, b := supportSigned(t, "native", "im.message.receive_v1", supportMessage("om_root", "登录失败", at))
	in, err := s.IngestWebhook(ctx, "feishu", connector, h, b)
	if err != nil || !Bool(in, "accepted") {
		t.Fatal(in, err)
	}
	if err = s.ProcessSupportJob(ctx, "ingest_event", Data{"event_id": Str(in, "id")}); err != nil {
		t.Fatal(err)
	}
	root["content"] = "旧的历史快照"
	_, result, err = runLarkImport(t, s, req, []Data{root}, true)
	if err != nil || Str(result, "last_synced_at") != at.Add(40*time.Minute).Format(time.RFC3339) || supportCount(t, s, "SELECT count(*) FROM cases") != 1 || supportCount(t, s, `SELECT count(*) FROM source_messages WHERE external_id='om_root' AND case_id IS NOT NULL AND cli_metadata IS NULL AND content='登录失败'`) != 1 {
		t.Fatal("native case or cursor overwritten", result, err)
	}
}

func TestLarkUserImportBoundaries(t *testing.T) {
	s, _ := testService(t)
	_, channel := supportLarkFixture(t, s)
	req := Data{"app_id": "cli_test", "chat_id": "oc_test"}
	if _, _, err := runLarkImport(t, s, req, nil, true); err == nil {
		t.Fatal("initial start missing")
	}
	req["start"] = "2026-01-01T00:00:00+08:00"
	for _, bad := range []Data{{"message_id": "om_x", "chat_id": "oc_else", "create_time": "2026-01-01 00:00"}, {"message_id": "om_x", "create_time": "invalid"}, {"message_id": "", "create_time": "2026-01-01 00:00"}} {
		if _, _, err := runLarkImport(t, s, req, []Data{bad}, true); err == nil {
			t.Fatal("accepted invalid message")
		}
	}
	req["app_id"] = "cli_other"
	if _, _, err := runLarkImport(t, s, req, nil, true); err == nil {
		t.Fatal("wrong app")
	}
	req["app_id"] = "cli_test"
	if _, err := s.DB.Exec(context.Background(), `UPDATE configs SET data=data||'{"enabled":false}'::jsonb WHERE id=$1`, channel); err != nil {
		t.Fatal(err)
	}
	if _, _, err := runLarkImport(t, s, req, nil, true); err == nil {
		t.Fatal("disabled group")
	}
	if supportCount(t, s, "SELECT count(*) FROM source_messages") != 0 || supportCount(t, s, "SELECT count(*) FROM configs WHERE data?'last_synced_at'") != 0 {
		t.Fatal("unexpected import")
	}
}
