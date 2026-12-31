package integration

import "encoding/json"

type AgentResources struct {
	Skills                                                 *SkillLibrary
	Files, PullRequests, TaskContext, TaskInputs, Editable bool
	CLIs                                                   []string
}

func (resources AgentResources) Tools() []ToolDefinition {
	var tools []ToolDefinition
	add := func(name, description, params string) {
		tools = append(tools, ToolDefinition{Name: name, Description: description, Parameters: json.RawMessage(params)})
	}
	if resources.Skills != nil {
		tools = append(tools, resources.Skills.Definition)
	}
	if len(resources.CLIs) > 0 {
		names, _ := json.Marshal(resources.CLIs)
		add("run_cli", "Run one read-only command of an installed CLI inside the Worker using the shared team account. Only query subcommands are allowed; mutating verbs and confirmation-bypass flags are refused. Prefer reading the relevant skill first. Output may be truncated.",
			`{"type":"object","properties":{"cli":{"type":"string","enum":`+string(names)+`},"args":{"type":"array","items":{"type":"string","minLength":1,"maxLength":200},"minItems":1,"maxItems":12}},"required":["cli","args"],"additionalProperties":false}`)
	}
	if resources.Files {
		add("list_files", "List repository paths under a relative prefix (empty for root).", `{"type":"object","properties":{"prefix":{"type":"string","maxLength":1024}},"required":["prefix"],"additionalProperties":false}`)
		add("search_files", "Search repository file paths by keywords.", `{"type":"object","properties":{"query":{"type":"string","minLength":1,"maxLength":200}},"required":["query"],"additionalProperties":false}`)
		add("read_file", "Read UTF-8 repository source, optionally by inclusive line range.", `{"type":"object","properties":{"path":{"type":"string","minLength":1,"maxLength":1024},"start_line":{"type":"integer","minimum":1},"end_line":{"type":"integer","minimum":1}},"required":["path"],"additionalProperties":false}`)
	}
	if resources.PullRequests {
		add("list_pull_requests", "List or search pull requests in the bound repository.", `{"type":"object","properties":{"state":{"type":"string","enum":["open","closed","all"]},"query":{"type":"string","maxLength":200},"limit":{"type":"integer","minimum":1,"maximum":50}},"additionalProperties":false}`)
		add("get_pull_request", "Read a pull request's metadata and changed files.", `{"type":"object","properties":{"number":{"type":"integer","minimum":1}},"required":["number"],"additionalProperties":false}`)
		add("read_pull_request_diff", "Read pull request patches, optionally filtered by path.", `{"type":"object","properties":{"number":{"type":"integer","minimum":1},"path":{"type":"string","maxLength":1024}},"required":["number"],"additionalProperties":false}`)
	}
	if resources.TaskContext {
		add("read_context_manifest", "Read the task's frozen context manifest.", `{"type":"object","properties":{},"additionalProperties":false}`)
		add("read_context_ref", "Read frozen context by reference ID.", `{"type":"object","properties":{"id":{"type":"string","minLength":1,"maxLength":200},"cursor":{"type":"string","maxLength":200}},"required":["id"],"additionalProperties":false}`)
	}
	if resources.TaskInputs {
		add("read_task_input", "Read a page of frozen task input; continue with next_cursor.", `{"type":"object","properties":{"id":{"type":"string"},"cursor":{"type":"string"}},"required":["id","cursor"],"additionalProperties":false}`)
	}
	if resources.Editable {
		add("write_file", "Create or replace a UTF-8 file within approved paths.", `{"type":"object","properties":{"path":{"type":"string","minLength":1,"maxLength":1024},"content":{"type":"string"},"executable":{"type":"boolean"}},"required":["path","content","executable"],"additionalProperties":false}`)
		add("delete_file", "Delete one approved regular file, never a directory.", `{"type":"object","properties":{"path":{"type":"string","minLength":1,"maxLength":1024}},"required":["path"],"additionalProperties":false}`)
	}
	return tools
}
