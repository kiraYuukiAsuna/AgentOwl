package integration

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/cloudwego/eino/components/model"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/compose"
	einoagent "github.com/cloudwego/eino/flow/agent"
	"github.com/cloudwego/eino/flow/agent/react"
	"github.com/cloudwego/eino/schema"
	"github.com/eino-contrib/jsonschema"
)

func RunAgent(ctx context.Context, chat model.ToolCallingChatModel, tools []tool.BaseTool, messages []*schema.Message, steps int) (*schema.Message, error) {
	if len(tools) == 0 {
		return chat.Generate(ctx, messages)
	}
	agent, err := react.NewAgent(ctx, &react.AgentConfig{
		ToolCallingModel: chat, ToolsConfig: compose.ToolsNodeConfig{Tools: tools, ExecuteSequentially: true}, MaxStep: 16,
	})
	if err != nil {
		return nil, err
	}
	return agent.Generate(ctx, messages, einoagent.WithComposeOptions(compose.WithRuntimeMaxSteps(steps)))
}

type AgentModel struct {
	Complete func(context.Context, ChatRequest) (ChatResponse, error)
	Request  ChatRequest
}

func (agent AgentModel) WithTools(infos []*schema.ToolInfo) (model.ToolCallingChatModel, error) {
	agent.Request.Tools = nil
	for _, info := range infos {
		params, err := info.ToJSONSchema()
		if err != nil {
			return nil, err
		}
		raw, err := json.Marshal(params)
		if err != nil {
			return nil, err
		}
		agent.Request.Tools = append(agent.Request.Tools, ToolDefinition{Name: info.Name, Description: info.Desc, Parameters: raw})
	}
	return agent, nil
}

func (agent AgentModel) Generate(ctx context.Context, messages []*schema.Message, _ ...model.Option) (*schema.Message, error) {
	request := agent.Request
	request.Messages = make([]ChatMessage, 0, len(messages))
	for index, message := range messages {
		if message == nil {
			return nil, ErrInvalidInput
		}
		converted := ChatMessage{Role: string(message.Role), Content: message.Content, ToolCallID: message.ToolCallID}
		if index < len(agent.Request.Messages) {
			converted.Parts = agent.Request.Messages[index].Parts
		}
		for _, call := range message.ToolCalls {
			converted.ToolCalls = append(converted.ToolCalls, ToolCall{ID: call.ID, Name: call.Function.Name, Arguments: json.RawMessage(call.Function.Arguments)})
		}
		request.Messages = append(request.Messages, converted)
	}
	response, err := agent.Complete(ctx, request)
	if err != nil {
		return nil, err
	}
	if len(response.Message.ToolCalls) != 0 && len(request.Tools) == 0 {
		return nil, ErrInvalidModelOutput
	}
	result := &schema.Message{Role: schema.Assistant, Content: response.Message.Content, ResponseMeta: &schema.ResponseMeta{FinishReason: response.FinishReason, Usage: &schema.TokenUsage{PromptTokens: int(response.Usage.PromptTokens), CompletionTokens: int(response.Usage.CompletionTokens), TotalTokens: int(response.Usage.TotalTokens)}}}
	for _, call := range response.Message.ToolCalls {
		result.ToolCalls = append(result.ToolCalls, schema.ToolCall{ID: call.ID, Type: "function", Function: schema.FunctionCall{Name: call.Name, Arguments: string(call.Arguments)}})
	}
	return result, nil
}

func (AgentModel) Stream(context.Context, []*schema.Message, ...model.Option) (*schema.StreamReader[*schema.Message], error) {
	return nil, errors.New("agent uses non-streaming model requests")
}

func AgentToolInfo(def ToolDefinition) (*schema.ToolInfo, error) {
	var params jsonschema.Schema
	if err := json.Unmarshal(def.Parameters, &params); err != nil {
		return nil, err
	}
	return &schema.ToolInfo{Name: def.Name, Desc: def.Description, ParamsOneOf: schema.NewParamsOneOfByJSONSchema(&params)}, nil
}
