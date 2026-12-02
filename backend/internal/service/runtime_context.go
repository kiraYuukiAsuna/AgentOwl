package service

import (
	"context"
	"encoding/json"
	"sync"

	"agentowl/backend/internal/runner"
	tiktoken "github.com/pkoukk/tiktoken-go"
	tiktoken_loader "github.com/pkoukk/tiktoken-go-loader"
)

var contextEncodingOnce sync.Once
var contextEncoding *tiktoken.Tiktoken
var contextEncodingErr error

func contextTokenizer() (*tiktoken.Tiktoken, error) {
	contextEncodingOnce.Do(func() {
		tiktoken.SetBpeLoader(tiktoken_loader.NewOfflineLoader())
		contextEncoding, contextEncodingErr = tiktoken.GetEncoding("o200k_base")
	})
	return contextEncoding, contextEncodingErr
}

func EstimateTextTokens(text string) (int, error) {
	if text == "" {
		return 0, nil
	}
	enc, err := contextTokenizer()
	if err != nil {
		return 0, err
	}
	return len(enc.Encode(text, nil, nil)), nil
}

func EstimateJSONTokens(value any) (int, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return 0, err
	}
	return EstimateTextTokens(string(body))
}

func (s *Service) RunnerContextManifest(ctx context.Context, runID string) (Data, error) {
	manifest, err := RuntimeContextProvider{Service: s}.ContextManifest(ctx, runID)
	if err != nil {
		return nil, err
	}
	return decodeData(manifest), nil
}

func (s *Service) RunnerContextPage(ctx context.Context, runID, refID, cursor string) (Data, error) {
	page, err := (RuntimeContextProvider{Service: s}).ContextRefPage(ctx, runID, refID, cursor)
	return decodeData(page), err
}

type RuntimeContextProvider struct{ Service *Service }

func (p RuntimeContextProvider) input(ctx context.Context, runID string) (Data, error) {
	if p.Service == nil || !validID(runID) {
		return nil, NotFound
	}
	r, err := one(ctx, p.Service.DB, "SELECT to_jsonb(r) FROM run_attempts r WHERE id=$1", runID)
	if err != nil {
		return nil, err
	}
	permit, err := p.Service.AuthorizeRun(ctx, Data{"run_id": runID, "attempt_id": runID, "task_id": Str(r, "task_id"), "step_id": Str(r, "step_id"), "epoch": Num(r, "epoch"), "action_digest": Str(r, "action_digest"), "spec_digest": Str(r, "spec_digest"), "phase": "renew"})
	if err != nil {
		return nil, err
	}
	if !Bool(permit, "allowed") {
		return nil, Forbidden
	}
	step, err := one(ctx, p.Service.DB, "SELECT to_jsonb(st) FROM task_steps st WHERE id=$1", Str(r, "step_id"))
	if err != nil {
		return nil, err
	}
	input := Object(step, "input")
	if sources, ok := input["context_sources"]; ok {
		var invalid bool
		err = p.Service.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM jsonb_to_recordset($1::jsonb) AS ref(id text,version bigint) LEFT JOIN source_messages m ON m.id::text=ref.id WHERE m.id IS NULL OR m.deleted OR m.version<>ref.version OR EXISTS(SELECT 1 FROM ingest_events e WHERE e.connector_id=m.connector_id AND e.status='pending' AND e.payload->'event'->>'message_id'=m.external_id AND e.payload->>'channel_id'=m.channel_id AND (COALESCE((e.payload->'event'->>'deleted')::boolean,false) OR COALESCE(e.payload->'event'->>'source_revision','')<>m.source_revision)))`, JSON(sources)).Scan(&invalid)
		if err != nil {
			return nil, err
		}
		if invalid {
			return nil, Fail(409, "input_changed", "上下文引用的消息已更新")
		}
	}
	return input, nil
}

func (p RuntimeContextProvider) ContextManifest(ctx context.Context, runID string) (runner.ContextManifest, error) {
	input, err := p.input(ctx, runID)
	if err != nil {
		return runner.ContextManifest{}, err
	}
	manifest := p.Service.buildContextManifest(ctx, input)
	for i := range manifest.Refs {
		manifest.Refs[i].Inline = ""
	}
	manifest.TokenBudget, err = EstimateJSONTokens(manifest)
	return manifest, err
}

func (p RuntimeContextProvider) contextRef(ctx context.Context, runID, refID string) (string, error) {
	input, err := p.input(ctx, runID)
	if err != nil {
		return "", err
	}
	if docs := Object(input, "context_documents"); len(docs) > 0 {
		if body := Str(docs, refID); body != "" {
			return body, nil
		}
	}
	var manifest runner.ContextManifest
	if raw := Object(input, "context_manifest"); len(raw) > 0 && json.Unmarshal(JSON(raw), &manifest) == nil && len(manifest.Refs) > 0 {
		for _, ref := range manifest.Refs {
			if ref.ID != refID {
				continue
			}
			if ref.Inline != "" {
				return ref.Inline, nil
			}
			if ref.ArtifactID != "" {
				body, e := p.Service.readArtifact(ctx, ref.ArtifactID)
				return string(body), e
			}
		}
		return "", NotFound
	}
	for _, ref := range p.Service.buildContextManifest(ctx, input).Refs {
		if ref.ID != refID {
			continue
		}
		if ref.Inline != "" {
			return ref.Inline, nil
		}
		if ref.ArtifactID != "" {
			body, e := p.Service.readArtifact(ctx, ref.ArtifactID)
			return string(body), e
		}
	}
	return "", NotFound
}

func (p RuntimeContextProvider) ContextRefPage(ctx context.Context, runID, refID, cursor string) (runner.ContextPage, error) {
	body, err := p.contextRef(ctx, runID, refID)
	if err != nil {
		return runner.ContextPage{}, err
	}
	page, err := runner.PageContext(refID, body, cursor)
	if err != nil {
		return page, Fail(422, "invalid_cursor", "引用已变更或分页位置无效，请从第一页重新读取")
	}
	return page, nil
}
