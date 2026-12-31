package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/cloudwego/eino/adk/filesystem"
	"github.com/cloudwego/eino/adk/middlewares/skill"
)

type packagedChatSkill struct {
	name    string
	backend skill.Backend
}

type SkillLibrary struct {
	docs       map[string]packagedChatSkill
	Definition ToolDefinition
}

func PackagedSkills(ctx context.Context) (*SkillLibrary, error) {
	dir := os.Getenv("AGENTOWL_CHAT_SKILLS_DIR")
	if dir == "" {
		return nil, nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return LoadSkills(ctx, root.FS())
}

func LoadSkills(ctx context.Context, source fs.FS) (*SkillLibrary, error) {
	dirs := make(map[string]packagedChatSkill)
	nameCount := make(map[string]int)
	err := fs.WalkDir(source, ".", func(filename string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() || entry.Name() != "SKILL.md" {
			return err
		}
		dir := path.Dir(filename)
		data, err := fs.ReadFile(source, filename)
		if err != nil {
			return err
		}
		cache := filesystem.NewInMemoryBackend()
		if err := cache.Write(ctx, &filesystem.WriteRequest{FilePath: "/" + filename, Content: string(data)}); err != nil {
			return err
		}
		backend, err := skill.NewBackendFromFilesystem(ctx, &skill.BackendFromFilesystemConfig{Backend: cache, BaseDir: path.Dir("/" + dir)})
		if err != nil {
			// Third-party CLIs ship their own SKILL.md; skip any that the loader cannot
			// parse instead of taking every skill (and the Worker) down with it.
			return nil
		}
		entries, err := backend.List(ctx)
		if err != nil {
			return nil
		}
		if len(entries) != 1 || entries[0].Name == "" || entries[0].Description == "" {
			return nil
		}
		name := entries[0].Name
		dirs[dir] = packagedChatSkill{name: name, backend: backend}
		nameCount[name]++
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(dirs) == 0 {
		return nil, fmt.Errorf("no packaged SKILL.md files")
	}
	docs := make(map[string]packagedChatSkill, len(dirs))
	for dir, doc := range dirs {
		id := dir
		if _, taken := dirs[doc.name]; !taken && nameCount[doc.name] == 1 {
			id = doc.name
		}
		docs[id] = doc
	}
	params, err := json.Marshal(map[string]any{"type": "object", "additionalProperties": false, "required": []string{"skill"}, "properties": map[string]any{
		"skill": map[string]any{"type": "string", "enum": slices.Sorted(maps.Keys(docs))}, "keyword": map[string]any{"type": "string", "maxLength": 100},
	}})
	if err != nil {
		return nil, err
	}
	return &SkillLibrary{docs: docs, Definition: ToolDefinition{
		Name: "skill", Description: "从 skill 可选名称中选择对应业务域；不确定时选 bytedcli 并用 keyword 定位业务或子命令。只读取文档，不执行命令，不读取实时数据。",
		Parameters: params,
	}}, nil
}

func (lib *SkillLibrary) Read(ctx context.Context, args json.RawMessage) (string, error) {
	var input struct{ Skill, Keyword string }
	if err := json.Unmarshal(args, &input); err != nil {
		return "", err
	}
	packaged, ok := lib.docs[input.Skill]
	if !ok {
		return "", fmt.Errorf("unknown packaged skill")
	}
	doc, err := packaged.backend.Get(ctx, packaged.name)
	if err != nil {
		return "", err
	}
	body := doc.Content
	if key := strings.TrimSpace(input.Keyword); key != "" {
		lines := strings.Split(body, "\n")
		index := slices.IndexFunc(lines, func(line string) bool {
			return strings.Contains(strings.ToLower(line), strings.ToLower(key))
		})
		if index < 0 {
			return "该 skill 文档未找到这个关键词。", nil
		}
		body = strings.Join(lines[max(0, index-1):], "\n")
	}
	const limit = 16 << 10
	if len(body) > limit {
		body = strings.ToValidUTF8(body[:limit], "") + "\n[文档节选，后文省略]"
	}
	return body, nil
}
