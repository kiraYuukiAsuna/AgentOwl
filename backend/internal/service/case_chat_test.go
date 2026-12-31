package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentowl/backend/internal/integration"
	"github.com/jackc/pgx/v5"
)

func TestCaseChat(t *testing.T) {
	s, admin := testService(t)
	ctx := context.Background()
	dev := Actor{ID: ID(), Roles: []string{"developer"}}
	id := ID()
	if _, err := s.DB.Exec(ctx, "INSERT INTO principals(id,name,email,roles) VALUES($1,'Dev','dev@example.test',ARRAY['developer'])", dev.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, "INSERT INTO cases(id,canonical_case_id,title,description,created_by) VALUES($1,$1,'登录失败','返回 401',$2)", id, dev.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CaseChat(ctx, Actor{ID: dev.ID, Roles: []string{"viewer"}}, id); err != Forbidden {
		t.Fatal(err)
	}
	if _, err := s.CaseChat(ctx, Actor{ID: ID(), Roles: []string{"developer"}}, id); err != NotFound {
		t.Fatal(err)
	}
	ask := func(q string) error {
		_, _, err := s.Mutate(ctx, dev, ID(), ID(), func(tx pgx.Tx) (Data, int, error) {
			d, e := s.AskCase(ctx, tx, dev, id, Data{"question": q})
			return d, 202, e
		})
		return err
	}
	run := func() {
		t.Helper()
		if ok, err := s.WorkOnce(ctx); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	read := func(a Actor) []Data {
		d, err := s.CaseChat(ctx, a, id)
		if err != nil {
			t.Fatal(err)
		}
		return d["items"].([]Data)
	}
	if ask("  ") == nil || ask(strings.Repeat("问", 4001)) == nil {
		t.Fatal("accepted invalid question")
	}
	if err := ask("模型未配置"); err != nil {
		t.Fatal(err)
	}
	if ask("重复提问") == nil {
		t.Fatal("accepted overlapping turns")
	}
	run()
	if Str(read(dev)[0], "error") == "" {
		t.Fatal("missing failure")
	}
	requests := make(chan []integration.ChatMessage, 3)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Messages []integration.ChatMessage }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		requests <- body.Messages
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"检查过期时间"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`))
	}))
	defer server.Close()
	saveModelSettingTest(t, s, admin, Data{"expected_version": 0, "enabled": true, "allow_http": true, "base_url": server.URL, "model_name": "test"})
	for i, q := range []string{"怎么定位？", "时间正常，下一步呢？"} {
		if err := ask(q); err != nil {
			t.Fatal(err)
		}
		run()
		if got := read(dev); len(got) != i+2 || Str(got[i+1], "answer") != "检查过期时间" {
			t.Fatal(got)
		}
		msgs := <-requests
		if len(msgs) != 3+2*i || !strings.Contains(msgs[1].Content, "返回 401") || msgs[len(msgs)-1].Content != q {
			t.Fatal(msgs)
		}
		if i == 1 && (msgs[2].Content != "怎么定位？" || msgs[3].Role != "assistant" || msgs[3].Content != "检查过期时间") {
			t.Fatal(msgs)
		}
	}
	if len(read(admin)) != 0 {
		t.Fatal("another user saw private chat")
	}
	if err := ask("新的追问"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, "UPDATE principals SET roles=ARRAY['viewer'] WHERE id=$1", dev.ID); err != nil {
		t.Fatal(err)
	}
	run()
	if len(requests) != 0 || Str(read(dev)[3], "error") == "" {
		t.Fatal("worker did not check permission")
	}
	var ok bool
	if err := s.DB.QueryRow(ctx, `SELECT version=1 AND status='triage' AND NOT EXISTS(SELECT FROM replies WHERE case_id=$1) AND (SELECT sum(actual) FROM budget_reservations)=30 FROM cases WHERE id=$1`, id).Scan(&ok); err != nil || !ok {
		t.Fatal(ok, err)
	}
}
