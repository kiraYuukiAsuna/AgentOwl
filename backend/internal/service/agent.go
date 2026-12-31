package service

import (
	"context"
	"errors"

	"agentowl/backend/internal/integration"
	"github.com/cloudwego/eino/schema"
)

func (s *Service) agentRepository(ctx context.Context, caseData Data, repositoryID string, actor *Actor) (*supportCodeRepo, error) {
	if actor != nil && caseData == nil && repositoryID == "" {
		rows, err := many(ctx, s.DB, `SELECT jsonb_build_object('id',id) FROM configs WHERE kind='repositories' AND data->>'enabled'='true' AND ($1 OR id::text=ANY($2::text[])) LIMIT 2`, actor.Repository("*"), actor.RepositoryIDs)
		if err != nil || len(rows) != 1 {
			return nil, err
		}
		repositoryID = Str(rows[0], "id")
	}
	var repo Data
	var client *integration.GitHubClient
	var secrets []string
	var err error
	if repositoryID != "" {
		repo, client, secrets, err = s.codeRepositoryBinding(ctx, s.DB, repositoryID, nil, nil)
	} else {
		repo, client, secrets, err = s.caseCodeRepositoryBinding(ctx, s.DB, caseData)
	}
	if err != nil || repo == nil || actor != nil && !actor.Repository(Str(repo, "id")) {
		return nil, err
	}
	return &supportCodeRepo{repo: repo, client: client, knownSecrets: secrets}, nil
}

func (s *Service) agentCompletion(ctx context.Context, request integration.ChatRequest, repo *supportCodeRepo, actor *Actor, complete func(context.Context, integration.ChatRequest) (integration.ChatResponse, error)) (integration.ChatResponse, error) {
	session := s.agentSession(repo, actor)
	return session.complete(ctx, request, complete)
}

// A non-nil actor enables the run_cli tool for the chat; background agents pass nil.
func (s *Service) agentSession(repo *supportCodeRepo, actor *Actor) *supportCodeSession {
	return &supportCodeSession{skills: s.Skills, codeRepo: repo, cliActor: actor, cliRun: s.runChatCLI, blobCache: map[string][]byte{}, readFiles: map[string]integration.GitTreeEntry{}, readPRs: map[int]integration.GitHubPullRequest{}}
}

func (session *supportCodeSession) complete(ctx context.Context, request integration.ChatRequest, complete func(context.Context, integration.ChatRequest) (integration.ChatResponse, error)) (integration.ChatResponse, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	session.cancel = cancel
	tools, err := session.tools()
	if err != nil {
		return integration.ChatResponse{}, err
	}
	messages := make([]*schema.Message, 0, len(request.Messages))
	for _, msg := range request.Messages {
		messages = append(messages, &schema.Message{Role: schema.RoleType(msg.Role), Content: msg.Content})
	}
	var last integration.ChatResponse
	var usage integration.Usage
	agent := integration.AgentModel{Request: request, Complete: func(ctx context.Context, turn integration.ChatRequest) (integration.ChatResponse, error) {
		resp, err := complete(ctx, turn)
		var upstream *integration.APIError
		if len(turn.Tools) > 0 && len(turn.Messages) == len(messages) && errors.As(err, &upstream) && (upstream.StatusCode == 400 || upstream.StatusCode == 422) {
			turn.Tools = nil
			resp, err = complete(ctx, turn)
		}
		usage.TotalTokens += resp.Usage.TotalTokens
		usage.PromptTokens += resp.Usage.PromptTokens
		usage.CompletionTokens += resp.Usage.CompletionTokens
		last = resp
		return resp, err
	}}
	_, err = integration.RunAgent(ctx, agent, tools, messages, 20)
	last.Usage = usage
	if cause := context.Cause(ctx); cause != nil {
		return last, cause
	}
	return last, err
}

func (s *Service) budgetedAgent(model *integration.ModelClient, limit int64, caseData Data, repositoryID string) *integration.ModelClient {
	return model.WithCompletion(func(ctx context.Context, request integration.ChatRequest) (integration.ChatResponse, error) {
		repo, err := s.agentRepository(ctx, caseData, repositoryID, nil)
		if err != nil {
			return integration.ChatResponse{}, err
		}
		return s.agentCompletion(ctx, request, repo, nil, limitedCompletion(model, limit))
	})
}

func limitedCompletion(model *integration.ModelClient, remaining int64) func(context.Context, integration.ChatRequest) (integration.ChatResponse, error) {
	return func(ctx context.Context, turn integration.ChatRequest) (integration.ChatResponse, error) {
		if remaining < 256 {
			return integration.ChatResponse{}, errors.New("model token budget exhausted")
		}
		turn.MaxTokens = min(turn.MaxTokens, int(remaining))
		resp, err := model.Complete(ctx, turn)
		remaining -= resp.Usage.TotalTokens
		if err == nil && remaining < 0 {
			err = errors.New("model token budget exceeded")
		}
		return resp, err
	}
}
