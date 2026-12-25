package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"agentowl/backend/internal/integration"

	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	"github.com/cloudwego/eino/schema"
)

// Each run owns its counters. Eino executes model turns and tool calls serially.
type agentSession struct {
	controller      *Controller
	run             *activeRun
	cancel          context.CancelCauseFunc
	tokens          int64
	toolCount       int
	successfulReads int
}

func (s *agentSession) complete(ctx context.Context, request integration.ChatRequest) (integration.ChatResponse, error) {
	c, a := s.controller, s.run
	if err := ctx.Err(); err != nil {
		return integration.ChatResponse{}, err
	}
	if err := c.checkRunPermission(a); err != nil {
		return integration.ChatResponse{}, err
	}
	if a.spec.Stage == "review" {
		request.ResponseSchema = &integration.JSONSchema{Name: "agentowl_code_review", Schema: reviewSchema}
	}
	budget := tokenBudget(a.spec)
	var remaining int64
	if budget > 0 {
		if s.tokens >= budget {
			return integration.ChatResponse{}, errors.New("model token budget exhausted")
		}
		remaining = budget - s.tokens
	}
	promptReserve, err := reserveRequestBudget(&request, remaining)
	if err != nil {
		return integration.ChatResponse{}, err
	}
	reserved := addSize(promptReserve, int64(request.MaxTokens))
	// Ambiguous transport failures may still consume the full reservation.
	c.mu.Lock()
	a.run.Result.Tokens = addSize(s.tokens, reserved)
	c.mu.Unlock()
	response, err := a.model.Complete(ctx, request)
	if a.spec.Stage == "review" && len(response.Message.ToolCalls) == 0 && len(response.Message.Content) <= 64<<10 {
		c.mu.Lock()
		a.run.Result.Summary = redact(response.Message.Content)
		c.mu.Unlock()
	}
	if err != nil {
		return response, fmt.Errorf("model request failed: %w", err)
	}
	if err = c.recordIncludedInputs(a, request); err != nil {
		return response, err
	}
	outputBytes, _ := json.Marshal(response.Message)
	used := max(response.Usage.TotalTokens, addSize(promptReserve, max(response.Usage.CompletionTokens, int64(len(outputBytes)))))
	s.tokens = addSize(s.tokens, used)
	c.mu.Lock()
	a.run.Result.Tokens = s.tokens
	c.mu.Unlock()
	if budget > 0 && s.tokens > budget {
		return response, errors.New("model token budget exceeded")
	}
	if response.FinishReason == "length" {
		return response, errors.New("model output was truncated")
	}
	if err := ctx.Err(); err != nil {
		return response, err
	}
	if err := c.checkRunPermission(a); err != nil {
		return response, err
	}
	return response, nil
}

type agentFileTool struct {
	session *agentSession
	info    *schema.ToolInfo
}

func (s *agentSession) tools() ([]tool.BaseTool, error) {
	var tools []tool.BaseTool
	definitions := (integration.AgentResources{Skills: s.controller.cfg.Skills, Files: true, TaskContext: true, TaskInputs: len(s.run.spec.TaskInputs) != 0, Editable: s.run.spec.Stage == "edit"}).Tools()
	for _, definition := range definitions {
		info, err := integration.AgentToolInfo(definition)
		if err != nil {
			return nil, err
		}
		tools = append(tools, &agentFileTool{session: s, info: info})
	}
	return tools, nil
}

func (t *agentFileTool) Info(context.Context) (*schema.ToolInfo, error) { return t.info, nil }

func (t *agentFileTool) InvokableRun(ctx context.Context, arguments string, _ ...tool.Option) (output string, err error) {
	s := t.session
	c, a := s.controller, s.run
	// Eino visits every call in a sequential batch even after an error. Cancel
	// the shared context so later tools cannot act, preserving the original cause.
	defer func() {
		if err != nil {
			s.cancel(err)
		}
	}()
	if err = context.Cause(ctx); err != nil {
		return "", err
	}
	if a.spec.Limits.MaxToolCalls > 0 && s.toolCount >= a.spec.Limits.MaxToolCalls {
		return "", errors.New("agent tool-call budget exhausted")
	}
	if err = c.checkRunPermission(a); err != nil {
		return "", err
	}
	s.toolCount++
	c.mu.Lock()
	a.run.Result.ToolCalls = s.toolCount
	c.mu.Unlock()
	call := integration.ToolCall{ID: compose.GetToolCallID(ctx), Name: t.info.Name, Arguments: json.RawMessage(arguments)}
	output, toolErr := c.tool(ctx, a, call)
	if call.Name == "read_file" && toolErr == nil {
		s.successfulReads++
	}
	if toolErr != nil {
		output = "Tool refused: " + toolErr.Error()
	}
	if err = c.recordTool(a, call, toolErr); err != nil {
		return "", err
	}
	return redact(output), nil
}
