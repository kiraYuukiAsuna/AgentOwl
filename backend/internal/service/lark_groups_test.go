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

func TestLarkAutoJoinBotAddedBackfillsContextAndRepliesToMention(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()

	var mu sync.Mutex
	var replyBodies []string
	var replyTargets []string
	historyTime := time.Now().Add(-5 * time.Minute)
	larkServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "tenant_access_token": "tat-test", "expire": 7200})
		case r.URL.Path == "/open-apis/bot/v3/info":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "bot": Data{"open_id": "ou_bot", "app_name": "AgentOwl", "activate_status": 2}})
		case r.URL.Path == "/open-apis/im/v1/messages" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{
				"has_more": false,
				"items": []Data{{
					"message_id":  "om_hist_1",
					"chat_id":     "oc_auto_1",
					"msg_type":    "text",
					"create_time": fmt.Sprint(historyTime.UnixMilli()),
					"body":        Data{"content": `{"text":"付款网关报 ECONNRESET 连接重置错误"}`},
					"sender":      Data{"id": "ou_colleague", "id_type": "open_id", "sender_type": "user"},
				}},
			}})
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

	var modelAnswerInputs []string
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		if strings.Contains(body, "support_relevance") {
			supportModelResponse(w, Data{
				"type":              "question",
				"module":            "gateway",
				"support_relevance": "in_scope",
				"needs_human":       false,
				"missing_info":      []string{},
				"reason":            "群聊上下文提到了付款网关 ECONNRESET 错误",
			})
			return
		}
		mu.Lock()
		modelAnswerInputs = append(modelAnswerInputs, body)
		mu.Unlock()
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

	// Leave bot_open_id unset initially to verify automatic BotInfo resolution on mention.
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

	// 1. Bot is pulled into a group: im.chat.member.bot.added_v1 creates channel & backfills history.
	addedPayload := Data{"chat_id": "oc_auto_1", "name": "研发答疑群", "operator_id": Data{"open_id": "ou_admin"}}
	h, b := supportSigned(t, "evt-bot-added-1", "im.chat.member.bot.added_v1", addedPayload)
	res, err := s.IngestWebhook(ctx, "feishu", connector, h, b)
	if err != nil || !Bool(res, "accepted") || Bool(res, "duplicate") {
		t.Fatalf("bot added ingest failed: %v %v", res, err)
	}
	channelID := Str(res, "channel_id")
	if channelID == "" {
		t.Fatalf("missing auto-joined channel_id: %v", res)
	}
	dupRes, err := s.IngestWebhook(ctx, "feishu", connector, h, b)
	if err != nil || !Bool(dupRes, "duplicate") {
		t.Fatalf("duplicate bot added not deduplicated: %v %v", dupRes, err)
	}
	ch, _, err := s.config(ctx, s.DB, channelID, "channels")
	if err != nil {
		t.Fatal(err)
	}
	if Str(ch, "name") != "研发答疑群" || Str(ch, "reply_mode") != "mentions" || !Bool(ch, "auto_joined") || !Bool(ch, "enabled") {
		t.Fatalf("unexpected auto-joined channel config: %#v", ch)
	}

	drainJobsTest(t, s, 10)
	if n := supportCount(t, s, "SELECT count(*) FROM source_messages WHERE channel_id=$1 AND external_id='om_hist_1' AND case_id IS NULL", channelID); n != 1 {
		t.Fatalf("expected backfilled history message without case, got %d", n)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM cases"); n != 0 {
		t.Fatalf("backfilled history should not create cases, got %d", n)
	}

	// 2. Unmentioned group message is archived as context without creating a case.
	chatter := supportMessage("om_live_chatter", "刚刚线上又复现了一次这个报错", time.Now().Add(-time.Minute))
	Object(chatter, "message")["chat_id"] = "oc_auto_1"
	Object(chatter, "message")["chat_type"] = "group"
	h, b = supportSigned(t, "evt-chatter-1", "im.message.receive_v1", chatter)
	if _, err := s.IngestWebhook(ctx, "feishu", connector, h, b); err != nil {
		t.Fatal(err)
	}
	drainJobsTest(t, s, 10)
	if n := supportCount(t, s, "SELECT count(*) FROM source_messages WHERE channel_id=$1 AND external_id='om_live_chatter' AND case_id IS NULL", channelID); n != 1 {
		t.Fatalf("expected unmentioned message archived without case, got %d", n)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM cases"); n != 0 {
		t.Fatalf("unmentioned message should not create case, got %d", n)
	}

	// 3. @bot message triggers Q&A using the archived group messages as context and auto-replies!
	ask := supportMessage("om_ask_bot", "@_user_1 帮我看下上面这个问题怎么解决？", time.Now())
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
	if len(modelAnswerInputs) != 1 || !strings.Contains(modelAnswerInputs[0], "ECONNRESET") || !strings.Contains(modelAnswerInputs[0], "刚刚线上又复现了一次") {
		t.Fatalf("model answer input missing archived group context: %v", modelAnswerInputs)
	}
	if len(replyTargets) != 1 || replyTargets[0] != "/open-apis/im/v1/messages/om_ask_bot/reply" || !strings.Contains(replyBodies[0], "keep-alive") {
		t.Fatalf("expected automatic reply to om_ask_bot, got targets=%v bodies=%v", replyTargets, replyBodies)
	}
	mu.Unlock()

	// 4. Bot removed disables auto-joined channel; re-adding bot re-enables it.
	h, b = supportSigned(t, "evt-bot-removed-1", "im.chat.member.bot.deleted_v1", Data{"chat_id": "oc_auto_1"})
	if _, err := s.IngestWebhook(ctx, "feishu", connector, h, b); err != nil {
		t.Fatal(err)
	}
	ch, _, err = s.config(ctx, s.DB, channelID, "channels")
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

func TestLarkSocketAutoJoinJoinedChatsAndUnmentionedFiltering(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()

	// Verify SaveConfig cannot forge auto_joined on manual channels.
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
	// Verify auto_join_groups=false still ignores unknown groups.
	unknown := supportMessage("om_unknown_ignored", "hello", time.Now())
	Object(unknown, "message")["chat_id"] = "oc_unlisted_group"
	h, b := supportSigned(t, "evt-unlisted-ignored", "im.message.receive_v1", unknown)
	ignoredRes, err := s.IngestWebhook(ctx, "feishu", manualConnector, h, b)
	if err != nil || !Bool(ignoredRes, "ignored") {
		t.Fatalf("expected unlisted group ignored when auto_join_groups is false: %v %v", ignoredRes, err)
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
		case "/open-apis/im/v1/messages":
			_ = json.NewEncoder(w).Encode(Data{"code": 0, "data": Data{"has_more": false, "items": []Data{}}})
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

	// JoinedChats should have discovered oc_preexisting on socket startup.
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

	// Subscribed read receipt event should ACK 200 cleanly without dispatcher errors.
	readEvent := JSON(Data{
		"schema": "2.0",
		"header": Data{"event_id": "ws-read-1", "event_type": "im.message.message_read_v1", "app_id": "cli_ws", "tenant_key": "tenant_ws", "create_time": fmt.Sprint(time.Now().UnixMilli())},
		"event":  Data{"reader": Data{"reader_id": Data{"open_id": "ou_user"}}},
	})
	if code := sendFrame(1, "m-read", readEvent); code != 200 {
		t.Fatalf("expected 200 for message_read_v1, got %d", code)
	}

	// Fallback auto-join on unmentioned message in brand-new group oc_fallback:
	// archives message without creating a case!
	unmentioned := supportMessage("om_ws_bg", "大家看下这个超时日志", time.Now().Add(-time.Minute))
	Object(unmentioned, "message")["chat_id"] = "oc_fallback"
	Object(unmentioned, "message")["chat_type"] = "group"
	wsMsg1 := JSON(Data{
		"schema": "2.0",
		"header": Data{"event_id": "ws-msg-1", "event_type": "im.message.receive_v1", "app_id": "cli_ws", "tenant_key": "tenant_ws", "create_time": fmt.Sprint(time.Now().UnixMilli())},
		"event":  unmentioned,
	})
	if code := sendFrame(2, "m-1", wsMsg1); code != 200 {
		t.Fatalf("expected 200 for fallback group message, got %d", code)
	}
	drainJobsTest(t, s, 10)

	if n := supportCount(t, s, "SELECT count(*) FROM configs WHERE kind='channels' AND data->>'connector_id'=$1 AND data->>'external_id'='oc_fallback' AND name='临时排查群'", connector); n != 1 {
		t.Fatalf("expected fallback group auto-created and renamed via ChatInfo, got %d", n)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM source_messages WHERE external_id='om_ws_bg' AND case_id IS NULL"); n != 1 {
		t.Fatalf("expected unmentioned websocket message archived without case, got %d", n)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM cases"); n != 0 {
		t.Fatalf("unmentioned websocket message must not create a case, got %d", n)
	}

	// Subsequent @bot message over WebSocket DOES create a case!
	mentioned := supportMessage("om_ws_at", "@_user_1 请帮忙分析", time.Now())
	Object(mentioned, "message")["chat_id"] = "oc_fallback"
	Object(mentioned, "message")["chat_type"] = "group"
	Object(mentioned, "message")["mentions"] = []Data{{"id": Data{"open_id": "ou_bot"}}}
	wsMsg2 := JSON(Data{
		"schema": "2.0",
		"header": Data{"event_id": "ws-msg-2", "event_type": "im.message.receive_v1", "app_id": "cli_ws", "tenant_key": "tenant_ws", "create_time": fmt.Sprint(time.Now().UnixMilli())},
		"event":  mentioned,
	})
	if code := sendFrame(3, "m-2", wsMsg2); code != 200 {
		t.Fatalf("expected 200 for @bot websocket message, got %d", code)
	}
	drainJobsTest(t, s, 10)
	if n := supportCount(t, s, "SELECT count(*) FROM cases WHERE environment->>'external_channel_id'='oc_fallback' AND environment->>'mentioned_bot'='true'"); n != 1 {
		t.Fatalf("expected @bot websocket message to create case, got %d", n)
	}
}
