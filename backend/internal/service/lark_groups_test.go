package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/jackc/pgx/v5"
	larkws "github.com/larksuite/oapi-sdk-go/v3/ws"
)

func drainJobsTest(t *testing.T, s *Service, max int) {
	t.Helper()
	ctx := context.Background()
	for i := 0; i < max; i++ {
		worked, err := s.WorkOnce(ctx)
		if err != nil {
			t.Fatalf("work once (%d): %v", i, err)
		}
		if !worked {
			return
		}
	}
}

func TestLarkAutoJoinBotAddedAndMentionReplyWithoutGroupHistoryScope(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()

	var mu sync.Mutex
	var replyBodies []string
	var replyTargets []string
	larkServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "tenant_access_token": "tat-test", "expire": 7200})
		case r.URL.Path == "/open-apis/bot/v3/info":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "bot": Data{"open_id": "ou_bot", "app_name": "AgentOwl", "activate_status": 2}})
		case r.URL.Path == "/open-apis/im/v1/chats/oc_auto_1":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"name": "研发答疑群"}})
		case r.URL.Path == "/open-apis/im/v1/messages" && r.Method == http.MethodGet:
			t.Errorf("unexpected im:message.group_msg history request: %s", r.URL.String())
			w.WriteHeader(http.StatusForbidden)
		case strings.HasSuffix(r.URL.Path, "/reactions") && r.Method == http.MethodPost:
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"reaction_id": "rx_1"}})
		case strings.HasSuffix(r.URL.Path, "/reply") && r.Method == http.MethodPost:
			raw, _ := io.ReadAll(r.Body)
			mu.Lock()
			replyTargets = append(replyTargets, r.URL.Path)
			replyBodies = append(replyBodies, string(raw))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"message_id": "om_bot_reply_1", "chat_id": "oc_auto_1", "create_time": fmt.Sprint(time.Now().UnixMilli())}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer larkServer.Close()

	knowledgeID := ID()
	if _, err := s.DB.Exec(ctx, `INSERT INTO knowledge(id,title,body,module,status,visibility,author_id) VALUES($1,'付款网关 ECONNRESET 排障','遇到付款网关 ECONNRESET 时请检查上游连接池 keep-alive 超时配置。','gateway','published','internal','test')`, knowledgeID); err != nil {
		t.Fatal(err)
	}

	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if strings.Contains(body, "support_relevance") {
			supportModelResponse(w, Data{
				"type":              "question",
				"module":            "gateway",
				"title":             "付款网关 ECONNRESET 错误排查",
				"support_relevance": "in_scope",
				"needs_human":       false,
				"missing_info":      []string{},
				"reason":            "提问付款网关 ECONNRESET 错误处理方法",
			})
			return
		}
		supportModelResponse(w, Data{
			"disposition":  "answer",
			"text":         "请检查付款网关上游连接池的 keep-alive 超时配置。",
			"citation_ids": []string{knowledgeID},
			"missing_info": []string{},
		})
	}))
	defer modelServer.Close()
	saveModelSettingTest(t, s, a, Data{"expected_version": 0, "enabled": true, "base_url": modelServer.URL, "allow_http": true, "model_name": "test"})

	supportConfig(t, s, "policies", Data{
		"name":        "Auto reply all channels",
		"kind":        "reply_send",
		"mode":        "auto",
		"enabled":     true,
		"max_tokens":  50000,
		"max_files":   10,
		"max_seconds": 120,
	}, nil)

	connector := supportConfig(t, s, "connectors", Data{
		"provider":         "feishu",
		"app_id":           "cli_test",
		"tenant_id":        "tenant_test",
		"base_url":         larkServer.URL,
		"status":           "unverified",
		"auto_join_groups": true,
	}, Data{
		"app_secret":         "secret",
		"verification_token": "verify-test",
		"encrypt_key":        "encryption-test",
	})

	// 1. Bot is pulled into group: creates channel with zero history-sync jobs.
	addedPayload := Data{"chat_id": "oc_auto_1", "name": "研发答疑群", "operator_id": Data{"open_id": "ou_admin"}}
	h, b := supportSigned(t, "evt-bot-added-1", "im.chat.member.bot.added_v1", addedPayload)
	res, err := s.IngestWebhook(ctx, "feishu", connector, h, b)
	if err != nil || !Bool(res, "accepted") || Bool(res, "duplicate") {
		t.Fatalf("bot added ingest failed: %v %v", res, err)
	}
	channelID := Str(res, "channel_id")
	if n := supportCount(t, s, "SELECT count(*) FROM jobs WHERE kind='sync_channel'"); n != 0 {
		t.Fatalf("expected zero sync_channel jobs on Feishu auto-join, got %d", n)
	}

	// 2. Unmentioned group message is ignored completely without archiving.
	chatter := supportMessage("om_live_chatter", "无关群聊消息", time.Now().Add(-time.Minute))
	Object(chatter, "message")["chat_id"] = "oc_auto_1"
	Object(chatter, "message")["chat_type"] = "group"
	h, b = supportSigned(t, "evt-chatter-1", "im.message.receive_v1", chatter)
	chatterRes, err := s.IngestWebhook(ctx, "feishu", connector, h, b)
	if err != nil || !Bool(chatterRes, "ignored") {
		t.Fatalf("expected unmentioned group message ignored, got %v %v", chatterRes, err)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM source_messages WHERE channel_id=$1", channelID); n != 0 {
		t.Fatalf("unmentioned message should not be archived, got %d", n)
	}

	// 3. @bot message triggers Q&A and auto-replies without needing im:message.group_msg!
	ask := supportMessage("om_ask_bot", "@_user_1 付款网关报 ECONNRESET 怎么解决？", time.Now())
	Object(ask, "message")["chat_id"] = "oc_auto_1"
	Object(ask, "message")["chat_type"] = "group"
	Object(ask, "message")["mentions"] = []Data{{"id": Data{"open_id": "ou_bot"}}}
	h, b = supportSigned(t, "evt-ask-1", "im.message.receive_v1", ask)
	if _, err := s.IngestWebhook(ctx, "feishu", connector, h, b); err != nil {
		t.Fatal(err)
	}
	drainJobsTest(t, s, 20)

	if n := supportCount(t, s, "SELECT count(*) FROM cases WHERE channel_id=$1 AND environment->>'mentioned_bot'='true'", channelID); n != 1 {
		t.Fatalf("expected 1 mentioned case, got %d", n)
	}
	mu.Lock()
	if len(replyTargets) != 1 || replyTargets[0] != "/open-apis/im/v1/messages/om_ask_bot/reply" || !strings.Contains(replyBodies[0], "keep-alive") {
		t.Fatalf("expected automatic reply to om_ask_bot, got targets=%v bodies=%v", replyTargets, replyBodies)
	}
	mu.Unlock()

	// 4. Bot removed disables auto-joined channel; re-adding bot re-enables it.
	h, b = supportSigned(t, "evt-bot-removed-1", "im.chat.member.bot.deleted_v1", Data{"chat_id": "oc_auto_1"})
	if _, err := s.IngestWebhook(ctx, "feishu", connector, h, b); err != nil {
		t.Fatal(err)
	}
	ch, _, err := s.config(ctx, s.DB, channelID, "channels")
	if err != nil || Bool(ch, "enabled") {
		t.Fatalf("expected channel disabled after bot removed: %v %v", ch, err)
	}
	h, b = supportSigned(t, "evt-bot-readded-2", "im.chat.member.bot.added_v1", Data{"chat_id": "oc_auto_1", "name": "研发答疑群-新名称"})
	if _, err := s.IngestWebhook(ctx, "feishu", connector, h, b); err != nil {
		t.Fatal(err)
	}
	ch, _, err = s.config(ctx, s.DB, channelID, "channels")
	if err != nil || !Bool(ch, "enabled") || Str(ch, "name") != "研发答疑群-新名称" {
		t.Fatalf("expected channel re-enabled after bot re-added: %v %v", ch, err)
	}
}

func TestLarkSocketAutoJoinJoinedChatsAndMentionOnly(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()

	manualConnector, _ := supportLarkFixture(t, s)
	forged := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "channels", "", Data{
			"name":         "Manual Group",
			"connector_id": manualConnector,
			"external_id":  "oc_manual_only",
			"enabled":      true,
			"auto_joined":  true,
		})
	})
	if Bool(forged, "auto_joined") {
		t.Fatalf("SaveConfig allowed forging auto_joined: %v", forged)
	}
	// Polling on Feishu channels must be rejected.
	if _, _, err := s.Mutate(ctx, a, ID(), ID(), func(tx pgx.Tx) (Data, int, error) {
		res, e := s.SaveConfig(ctx, tx, a, "channels", "", Data{
			"name":                  "Invalid Poll Group",
			"connector_id":          manualConnector,
			"external_id":           "oc_invalid_poll",
			"enabled":               true,
			"poll_interval_minutes": 5,
		})
		return res, 200, e
	}); err == nil {
		t.Fatal("expected Feishu channel polling to be rejected")
	}

	var schema string
	if err := s.DB.QueryRow(ctx, "SELECT current_schema()").Scan(&schema); err != nil {
		t.Fatal(err)
	}
	dsn, err := url.Parse(os.Getenv("AGENTOWL_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	q := dsn.Query()
	q.Set("search_path", schema+",public")
	dsn.RawQuery = q.Encode()
	s.Config.DatabaseURL = dsn.String()

	connections := make(chan *websocket.Conn, 2)
	up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	var gateway *httptest.Server
	gateway = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/callback/ws/endpoint":
			_ = json.NewEncoder(w).Encode(larkws.EndpointResp{
				Code: 0,
				Data: &larkws.Endpoint{
					Url:          "ws" + strings.TrimPrefix(gateway.URL, "http") + "/socket?service_id=1&device_id=test",
					ClientConfig: &larkws.ClientConfig{PingInterval: 3600, ReconnectInterval: 1},
				},
			})
		case "/socket":
			conn, e := up.Upgrade(w, r, nil)
			if e == nil {
				connections <- conn
			}
		case "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "tenant_access_token": "tat-ws", "expire": 7200})
		case "/open-apis/bot/v3/info":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "bot": Data{"open_id": "ou_bot", "app_name": "AgentOwl", "activate_status": 2}})
		case "/open-apis/im/v1/chats":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{
				"has_more": false,
				"items":    []Data{{"chat_id": "oc_preexisting", "name": "存量值班群"}},
			}})
		case "/open-apis/im/v1/chats/oc_fallback":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"name": "临时排查群"}})
		default:
			if strings.HasSuffix(r.URL.Path, "/reactions") {
				_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"reaction_id": "rx_ws"}})
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer gateway.Close()

	connector := supportConfig(t, s, "connectors", Data{
		"provider":         "feishu",
		"app_id":           "cli_ws",
		"tenant_id":        "tenant_ws",
		"base_url":         gateway.URL,
		"ws_enabled":       true,
		"auto_join_groups": true,
	}, Data{"app_secret": "secret-ws"})

	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { defer close(done); s.runLarkSocket(runCtx, connector) }()
	defer func() { cancel(); <-done }()

	var conn *websocket.Conn
	select {
	case conn = <-connections:
	case <-time.After(10 * time.Second):
		t.Fatal("socket not connected")
	}
	defer conn.Close()

	if n := supportCount(t, s, "SELECT count(*) FROM configs WHERE kind='channels' AND data->>'connector_id'=$1 AND data->>'external_id'='oc_preexisting' AND name='存量值班群'", connector); n != 1 {
		t.Fatalf("expected JoinedChats to onboard oc_preexisting, got %d", n)
	}

	sendFrame := func(seq uint64, msgID string, payload []byte) int {
		t.Helper()
		f := larkws.Frame{
			SeqID:   seq,
			LogID:   seq,
			Service: 1,
			Method:  int32(larkws.FrameTypeData),
			Headers: []larkws.Header{{Key: "type", Value: "event"}, {Key: "message_id", Value: msgID}, {Key: "sum", Value: "1"}},
			Payload: payload,
		}
		encoded, err := f.Marshal()
		if err != nil {
			t.Fatal(err)
		}
		if err = conn.WriteMessage(websocket.BinaryMessage, encoded); err != nil {
			t.Fatal(err)
		}
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		for {
			_, reply, err := conn.ReadMessage()
			if err != nil {
				t.Fatal(err)
			}
			var response larkws.Frame
			if err = response.Unmarshal(reply); err != nil {
				t.Fatal(err)
			}
			if response.Method != int32(larkws.FrameTypeData) {
				continue
			}
			var out struct {
				Code int `json:"code"`
			}
			if err = json.Unmarshal(response.Payload, &out); err != nil {
				t.Fatal(err)
			}
			return out.Code
		}
	}

	// Fallback auto-join on @bot message in brand-new group oc_fallback:
	// resolves group name via ChatInfo (im:chat:readonly) without any History call!
	mentioned := supportMessage("om_ws_at", "@_user_1 请帮忙分析", time.Now())
	Object(mentioned, "message")["chat_id"] = "oc_fallback"
	Object(mentioned, "message")["chat_type"] = "group"
	Object(mentioned, "message")["mentions"] = []Data{{"id": Data{"open_id": "ou_bot"}}}
	wsMsg := JSON(Data{
		"schema": "2.0",
		"header": Data{"event_id": "ws-msg-1", "event_type": "im.message.receive_v1", "app_id": "cli_ws", "tenant_key": "tenant_ws", "create_time": fmt.Sprint(time.Now().UnixMilli())},
		"event":  mentioned,
	})
	if code := sendFrame(1, "m-1", wsMsg); code != 200 {
		t.Fatalf("expected 200 for @bot websocket message, got %d", code)
	}
	drainJobsTest(t, s, 10)
	if n := supportCount(t, s, "SELECT count(*) FROM configs WHERE kind='channels' AND data->>'connector_id'=$1 AND data->>'external_id'='oc_fallback' AND name='临时排查群'", connector); n != 1 {
		t.Fatalf("expected fallback group auto-created and renamed via ChatInfo, got %d", n)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM cases WHERE environment->>'external_channel_id'='oc_fallback' AND environment->>'mentioned_bot'='true'"); n != 1 {
		t.Fatalf("expected @bot websocket message to create case, got %d", n)
	}
}
