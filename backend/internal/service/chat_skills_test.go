package service

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"

	"agentowl/backend/internal/integration"
)

func fixtureSkills(t *testing.T, s *Service) {
	t.Helper()
	files := fstest.MapFS{
		"log/SKILL.md":                  {Data: []byte("---\nname: bytedance-log\ndescription: 按 LogID 查看日志命令用法\n---\n" + strings.Repeat("intro\n", 4000) + "CLI 示例：get-logid-log\n")},
		"log/secret.md":                 {Data: []byte("not a skill")},
		"bytedcli/SKILL.md":             {Data: []byte("---\nname: bytedcli\ndescription: CLI\n---\n标准版文档")},
		"doubao-bytedcli/SKILL.md":      {Data: []byte("---\nname: bytedcli\ndescription: CLI\n---\n豆包版文档")},
		"d2c/references/figma/SKILL.md": {Data: []byte("---\nname: figma-index\ndescription: 设计稿索引\n---\n嵌套文档")},
	}
	var err error
	if s.Skills, err = integration.LoadSkills(t.Context(), files); err != nil {
		t.Fatal(err)
	}
}

func TestPackagedChatSkills(t *testing.T) {
	s := &Service{}
	fixtureSkills(t, s)
	for _, test := range []struct{ args, want string }{
		{`{"skill":"bytedance-log","keyword":"GET-LOGID"}`, "CLI 示例：get-logid-log"},
		{`{"skill":"bytedance-log"}`, "[文档节选"},
		{`{"skill":"bytedance-log","keyword":"missing command"}`, "未找到"},
		{`{"skill":"bytedcli"}`, "标准版文档"},
		{`{"skill":"doubao-bytedcli"}`, "豆包版文档"},
		{`{"skill":"figma-index"}`, "嵌套文档"},
	} {
		got, err := s.Skills.Read(t.Context(), []byte(test.args))
		if err != nil || !strings.Contains(got, test.want) || len(got) > 17<<10 {
			t.Fatalf("read %s: len=%d, err=%v", test.args, len(got), err)
		}
	}
	if _, err := s.Skills.Read(t.Context(), []byte(`{"skill":"../log/secret.md"}`)); err == nil {
		t.Fatal("accepted a filename instead of a skill name")
	}
	if _, err := integration.LoadSkills(t.Context(), fstest.MapFS{"bad/SKILL.md": {Data: []byte("no metadata")}}); err == nil {
		t.Fatal("accepted malformed SKILL.md")
	}
}

func TestBytedCLIReleaseSkills(t *testing.T) {
	dir := os.Getenv("AGENTOWL_TEST_BYTEDCLI_SKILLS")
	if dir == "" {
		t.Skip("set AGENTOWL_TEST_BYTEDCLI_SKILLS to the extracted release skills directory")
	}
	source := os.DirFS(dir)
	var paths int
	if err := fs.WalkDir(source, ".", func(_ string, entry fs.DirEntry, err error) error {
		if err == nil && entry.Type().IsRegular() && entry.Name() == "SKILL.md" {
			paths++
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	lib, err := integration.LoadSkills(t.Context(), source)
	if err != nil {
		t.Fatal(err)
	}
	var params struct {
		Properties struct{ Skill struct{ Enum []string } }
	}
	if err := json.Unmarshal(lib.Definition.Parameters, &params); err != nil {
		t.Fatal(err)
	}
	names := params.Properties.Skill.Enum
	if len(names) != paths {
		t.Fatalf("advertised %d skills for %d SKILL.md files", len(names), paths)
	}
	for _, name := range names {
		got, err := lib.Read(t.Context(), JSON(Data{"skill": name}))
		if err != nil || got == "" {
			t.Fatalf("reading %s: %v", name, err)
		}
	}
	t.Logf("read all %d packaged skills; tool definition: %d bytes", paths, len(JSON(lib.Definition)))
}

func TestChatSkillToolTurns(t *testing.T) {
	s, actor := testService(t)
	ctx := context.Background()
	fixtureSkills(t, s)
	caseID := ID()
	if _, err := s.DB.Exec(ctx, `INSERT INTO cases(id,canonical_case_id,title,created_by) VALUES($1,$1,'测试问题',$2)`, caseID, actor.ID); err != nil {
		t.Fatal(err)
	}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []integration.ChatMessage
			Tools    []struct{ Function integration.ToolDefinition }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		last := req.Messages[len(req.Messages)-1]
		if strings.Contains(req.Messages[0].Content, "未调用 Argos 或 StreamLog") {
			t.Error("system prompt asserted a log lookup outcome")
		}
		if len(req.Tools) > 0 && last.Role != "tool" {
			// Developer chats expose the skill catalog plus the policy-gated run_cli tool.
			names := make([]string, 0, len(req.Tools))
			for _, tool := range req.Tools {
				names = append(names, tool.Function.Name)
			}
			if strings.Join(names, ",") != "skill,run_cli" || !strings.Contains(string(req.Tools[0].Function.Parameters), `"figma-index"`) || !strings.Contains(string(req.Tools[1].Function.Parameters), `"bytedcli"`) || strings.Contains(string(JSON(req.Tools)), "CLI 示例") {
				t.Errorf("expected the skill catalog and run_cli, got %v", names)
			}
			if last.Content == "普通模型" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"call1","type":"function","function":{"name":"skill","arguments":"{\"skill\":\"bytedance-log\",\"keyword\":\"get-logid\"}"}}]}}],"usage":{"prompt_tokens":5,"completion_tokens":1,"total_tokens":6}}`))
			return
		}
		if last.Content != "普通模型" && (last.Role != "tool" || last.ToolCallID != "call1" || !strings.Contains(last.Content, "CLI 示例：get-logid-log")) {
			t.Errorf("missing selected skill excerpt: %+v", last)
		}
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"role":"assistant","content":"答复"}}],"usage":{"prompt_tokens":7,"completion_tokens":2,"total_tokens":9}}`))
	}))
	defer model.Close()
	saveModelSettingTest(t, s, actor, Data{"expected_version": 0, "enabled": true, "allow_http": true, "base_url": model.URL, "model_name": "test"})
	for _, turn := range []Data{{"chat_id": ID(), "question": sampleLogID + " 看一下"}, {"case_id": caseID, "question": sampleLogID}, {"chat_id": ID(), "question": "普通模型"}} {
		turn["principal"] = Data{"active": true, "roles": actor.Roles, "id": actor.ID}
		answer, err := s.generateCaseChat(ctx, turn)
		if err != nil || answer != "答复" {
			t.Fatal(answer, err)
		}
	}
	if got := supportCount(t, s, "SELECT COALESCE(sum(actual),0) FROM budget_reservations WHERE status='settled'"); got != 39 {
		t.Fatalf("charged %d tokens, want 39", got)
	}
}

func TestAgentRepositoryUsesOnlyBoundOrAccessibleRepository(t *testing.T) {
	s, admin := testService(t)
	ctx := t.Context()
	repoID := supportConfig(t, s, "repositories", Data{"name": "repo", "owner": "org", "repo": "one", "enabled": true}, nil)
	dev := Actor{ID: ID(), Roles: []string{"developer"}}
	check := func(actor Actor, want string) {
		t.Helper()
		repo, err := s.agentRepository(ctx, nil, "", &actor)
		if err != nil || (repo == nil) != (want == "") || repo != nil && Str(repo.repo, "id") != want {
			t.Fatalf("repository selection: repo=%v error=%v", repo != nil, err)
		}
	}
	check(dev, "")
	dev.RepositoryIDs = []string{repoID}
	check(dev, repoID)
	supportConfig(t, s, "repositories", Data{"name": "another", "owner": "org", "repo": "two", "enabled": true}, nil)
	check(dev, repoID)
	check(admin, "")
}

func TestStructuredAgentAndSupportReadSameSkill(t *testing.T) {
	s, _ := testService(t)
	fixtureSkills(t, s)
	var schemas []string
	var catalogs []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools    json.RawMessage
			Messages []integration.ChatMessage
			Format   struct {
				Schema struct{ Name string } `json:"json_schema"`
			} `json:"response_format"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		last := req.Messages[len(req.Messages)-1]
		if last.Role != "tool" {
			schemas = append(schemas, req.Format.Schema.Name)
			catalogs = append(catalogs, string(req.Tools))
			_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","tool_calls":[{"id":"doc","type":"function","function":{"name":"skill","arguments":"{\"skill\":\"bytedcli\"}"}}]}}],"usage":{"prompt_tokens":3,"completion_tokens":2,"total_tokens":5}}`))
			return
		}
		if last.ToolCallID != "doc" || !strings.Contains(last.Content, "标准版文档") {
			t.Error("skill result missing")
		}
		content := `{"in_scope":true,"module":"cli","summary":"documented","highlights":[]}`
		if req.Format.Schema.Name == "support_answer" {
			content = `{"disposition":"clarify","text":"需要更多证据","citation_ids":[],"missing_info":["实际结果"]}`
		}
		_ = json.NewEncoder(w).Encode(Data{"choices": []Data{{"finish_reason": "stop", "message": Data{"role": "assistant", "content": content}}}, "usage": Data{"prompt_tokens": 6, "completion_tokens": 2, "total_tokens": 8}})
	}))
	defer up.Close()
	model, err := integration.NewModelClient(integration.ModelConfig{BaseURL: up.URL, Model: "test", AllowHTTP: true})
	if err != nil {
		t.Fatal(err)
	}
	_, usage, err := s.budgetedAgent(model, 10000, nil, "").SummarizePullRequest(t.Context(), "example")
	if err != nil || usage.TotalTokens != 13 {
		t.Fatal(usage, err)
	}
	_, usage, _, err = s.answerWithCodeAgent(t.Context(), model, integration.AnswerInput{Question: "怎么用"}, nil, 10000)
	if err != nil || usage.TotalTokens != 13 || strings.Join(schemas, ",") != "pr_summary,support_answer" || catalogs[0] != catalogs[1] {
		t.Fatal(schemas, usage, err)
	}
}
