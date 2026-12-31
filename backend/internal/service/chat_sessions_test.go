package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentowl/backend/internal/integration"
	"github.com/jackc/pgx/v5"
)

func TestStandaloneChatLifecycle(t *testing.T) {
	s, admin := testService(t)
	ctx := context.Background()
	dev := Actor{ID: ID(), Roles: []string{"developer"}}
	if _, err := s.DB.Exec(ctx, `INSERT INTO principals(id,name,email,roles) VALUES($1,'Dev','chat@example.test',ARRAY['developer'])`, dev.ID); err != nil {
		t.Fatal(err)
	}
	var prompts [][]integration.ChatMessage
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct{ Messages []integration.ChatMessage }
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
		}
		prompts = append(prompts, request.Messages)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"分析完成"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":3,"total_tokens":13}}`))
	}))
	defer model.Close()
	saveModelSettingTest(t, s, admin, Data{"expected_version": 0, "allow_http": true, "enabled": true, "base_url": model.URL, "model_name": "test"})
	ask := func(a Actor, id, question, key string) (Data, error) {
		result, _, err := s.Mutate(ctx, a, key, Hash([]byte(id+question)), func(tx pgx.Tx) (Data, int, error) {
			m, err := s.AskChat(ctx, tx, a, id, Data{"question": question})
			return m, 202, err
		})
		return result, err
	}
	run := func(turn Data) {
		t.Helper()
		if err := s.answerCaseChat(ctx, Str(turn, "id")); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ask(dev, "", " ", ID()); err == nil {
		t.Fatal("accepted empty question")
	}
	if _, err := ask(Actor{ID: dev.ID, Roles: []string{"viewer"}}, "", "hello", ID()); !errors.Is(err, Forbidden) {
		t.Fatal(err)
	}
	key := ID()
	first, err := ask(dev, "", " A线程 token=secret-example ", key)
	if err != nil {
		t.Fatal(err)
	}
	id := Str(first, "chat_id")
	replay, err := ask(dev, "", " A线程 token=secret-example ", key)
	if err != nil || !validID(id) || Str(replay, "chat_id") != id || Str(replay, "id") != Str(first, "id") {
		t.Fatal(replay, err)
	}
	if _, err = ask(dev, id, "重复追问", ID()); !strings.Contains(safeError(err), "chat_busy") {
		t.Fatal(err)
	}
	second, err := ask(dev, "", "B线程", ID())
	if err != nil || Str(second, "chat_id") == id {
		t.Fatal(second, err)
	}
	if _, err = s.Chat(ctx, admin, id); !errors.Is(err, NotFound) {
		t.Fatal("admin could read another user's thread", err)
	}
	if _, err = ask(admin, id, "注入", ID()); !errors.Is(err, NotFound) {
		t.Fatal("admin could write another user's thread", err)
	}
	run(first)
	run(second)
	expectNoBytedCLI(t)
	follow, err := ask(dev, id, "查一下 Codebase acme/widget 的默认分支", ID())
	if err != nil {
		t.Fatal(err)
	}
	run(follow)
	if len(prompts) != 3 || len(prompts[0]) != 2 || len(prompts[1]) != 2 || len(prompts[2]) != 4 {
		t.Fatalf("wrong prompt histories: %v", prompts)
	}
	if strings.Contains(string(JSON(prompts)), "secret-example") || strings.Contains(string(JSON(prompts[2])), "B线程") || prompts[2][2].Content != "分析完成" {
		t.Fatal("history or secret isolation failed")
	}
	history, err := s.Chats(ctx, dev, "")
	if err != nil {
		t.Fatal(err)
	}
	list := history["items"].([]Data)
	if len(list) != 2 || Str(list[0], "id") != id || strings.Contains(Str(list[0], "title"), "secret-example") {
		t.Fatal(list)
	}
	turns, err := s.Chat(ctx, dev, id)
	if err != nil || len(turns["items"].([]Data)) != 2 || Str(turns["items"].([]Data)[1], "answer") != "分析完成" {
		t.Fatal(turns, err)
	}
	argos, err := ask(dev, id, sampleLogID, ID())
	if err != nil {
		t.Fatal(err)
	}
	run(argos)
	turns, err = s.Chat(ctx, dev, id)
	if err != nil || Str(turns["items"].([]Data)[2], "answer") != "分析完成" || len(prompts) != 4 || !strings.Contains(prompts[3][1].Content, "没有在你可查看的问题中找到这个 LogID。") {
		t.Fatal("standalone LogID did not reach the agent with case context", turns, err)
	}
	revoked, err := ask(dev, id, "撤销后不能调用模型", ID())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.DB.Exec(ctx, `UPDATE principals SET roles=ARRAY['viewer'] WHERE id=$1`, dev.ID); err != nil {
		t.Fatal(err)
	}
	run(revoked)
	if len(prompts) != 4 || supportCount(t, s, "SELECT count(*) FROM cases") != 0 || supportCount(t, s, "SELECT count(*) FROM chat_sessions") != 2 || supportCount(t, s, `SELECT count(*) FROM case_chat_turns WHERE error LIKE 'forbidden:%'`) != 1 {
		t.Fatal("unexpected side effects after revocation")
	}
}

func TestChatHistoryIncludesOnlyAccessibleCases(t *testing.T) {
	s, admin := testService(t)
	ctx := context.Background()
	channel := ID()
	dev := Actor{ID: ID(), Roles: []string{"developer"}, ChannelIDs: []string{channel}}
	caseID := ID()
	if _, err := s.DB.Exec(ctx, `INSERT INTO principals(id,name,email,roles) VALUES($1,'Dev','history@example.test',ARRAY['developer'])`, dev.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO cases(id,canonical_case_id,title,created_by,channel_id) VALUES($1,$1,'敏感问题标题',$2,$3)`, caseID, admin.ID, channel); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, `INSERT INTO case_chat_turns(id,case_id,principal_id,question,answer) VALUES($1,$2,$3,'旧对话','旧答案')`, ID(), caseID, dev.ID); err != nil {
		t.Fatal(err)
	}
	chats, err := s.Chats(ctx, dev, "")
	if err != nil || len(chats["items"].([]Data)) != 1 || Str(chats["items"].([]Data)[0], "case_id") != caseID {
		t.Fatal(chats, err)
	}
	old, err := s.CaseChat(ctx, dev, caseID)
	if err != nil || Str(old, "title") != "敏感问题标题" || Str(old["items"].([]Data)[0], "answer") != "旧答案" {
		t.Fatal(old, err)
	}
	for _, actor := range []Actor{admin, {ID: dev.ID, Roles: []string{"developer"}}} {
		rows, err := s.Chats(ctx, actor, "")
		if err != nil || len(rows["items"].([]Data)) != 0 {
			t.Fatal("case chat title leaked", rows, err)
		}
	}
	if _, err = s.DB.Exec(ctx, `INSERT INTO chat_sessions(id,principal_id,title,updated_at) SELECT gen_random_uuid(),$1,'thread',now() FROM generate_series(1,32)`, dev.ID); err != nil {
		t.Fatal(err)
	}
	page, err := s.Chats(ctx, dev, "")
	if err != nil || len(page["items"].([]Data)) != 30 || Str(page, "next_cursor") == "" {
		t.Fatal(page, err)
	}
	next, err := s.Chats(ctx, dev, Str(page, "next_cursor"))
	if err != nil || len(next["items"].([]Data)) != 3 || Str(next, "next_cursor") != "" {
		t.Fatal(next, err)
	}
	seen := map[string]bool{}
	for _, row := range append(page["items"].([]Data), next["items"].([]Data)...) {
		id := Str(row, "id")
		if seen[id] {
			t.Fatal("duplicate session", id)
		}
		seen[id] = true
	}
	if _, err = s.Chats(ctx, dev, "not-a-valid-cursor"); err == nil {
		t.Fatal("accepted invalid pagination")
	}
}
