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
	if err := s.LoadChatSkills(t.Context(), files); err != nil {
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
		got, err := s.chatSkills.read(t.Context(), []byte(test.args))
		if err != nil || !strings.Contains(got, test.want) || len(got) > 17<<10 {
			t.Fatalf("read %s: len=%d, err=%v", test.args, len(got), err)
		}
	}
	if _, err := s.chatSkills.read(t.Context(), []byte(`{"skill":"../log/secret.md"}`)); err == nil {
		t.Fatal("accepted a filename instead of a skill name")
	}
	if err := s.LoadChatSkills(t.Context(), fstest.MapFS{"bad/SKILL.md": {Data: []byte("no metadata")}}); err == nil {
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
	s := &Service{}
	if err := s.LoadChatSkills(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	var params struct {
		Properties struct{ Skill struct{ Enum []string } }
	}
	if err := json.Unmarshal(s.chatSkills.tool.Parameters, &params); err != nil {
		t.Fatal(err)
	}
	names := params.Properties.Skill.Enum
	if len(names) != paths {
		t.Fatalf("advertised %d skills for %d SKILL.md files", len(names), paths)
	}
	for _, name := range names {
		got, err := s.chatSkills.read(t.Context(), JSON(Data{"skill": name}))
		if err != nil || got == "" {
			t.Fatalf("reading %s: %v", name, err)
		}
	}
	t.Logf("read all %d packaged skills; tool definition: %d bytes", paths, len(JSON(s.chatSkills.tool)))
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
		if len(req.Tools) > 0 {
			if len(req.Tools) != 1 || req.Tools[0].Function.Name != "skill" || !strings.Contains(string(req.Tools[0].Function.Parameters), `"figma-index"`) || strings.Contains(string(JSON(req.Tools)), "CLI 示例") {
				t.Error("expected only the skill catalog")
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
	for _, turn := range []Data{{"chat_id": ID(), "question": "日志用法"}, {"case_id": caseID, "question": "日志用法"}, {"chat_id": ID(), "question": "普通模型"}} {
		turn["principal"] = Data{"active": true, "role": actor.Role, "id": actor.ID}
		answer, err := s.generateCaseChat(ctx, turn)
		if err != nil || answer != "答复" {
			t.Fatal(answer, err)
		}
	}
	if got := supportCount(t, s, "SELECT COALESCE(sum(actual),0) FROM budget_reservations WHERE status='settled'"); got != 39 {
		t.Fatalf("charged %d tokens, want 39", got)
	}
}
