package service

import (
	"context"
	"maps"
	"strings"

	"agentowl/backend/internal/integration"
	"github.com/jackc/pgx/v5"
)

// A successful import publishes last_polled_at after all pages have committed.
// Old archives have no analysis marker. Editing a message replaces its metadata.
const larkAnalysisSource = `
 FROM source_messages m
 JOIN configs c ON c.kind='channels' AND c.id::text=m.channel_id AND c.data->>'connector_id'=m.connector_id::text
 JOIN configs co ON co.kind='connectors' AND co.id=m.connector_id
 WHERE co.data->>'provider' IN ('feishu','lark') AND co.data->>'app_id'<>'' AND COALESCE(co.data->>'status','') NOT IN ('disabled','revoked')
 AND COALESCE(co.data->>'enabled','true')='true' AND ` + larkSyncSQL + ` IN ('user','bot')
 AND COALESCE(c.data->>'kind','chat')='chat' AND COALESCE(c.data->>'private','false')='false'
 AND c.data->>'last_synced_at' IS NOT NULL AND c.data->>'external_id' ~ '^oc_[A-Za-z0-9_-]+$'
 AND (m.cli_metadata IS NULL AND m.case_id IS NOT NULL OR m.cli_metadata IS NOT NULL AND m.updated_at <= (c.data->>'last_polled_at')::timestamptz)
 AND (m.cli_metadata->>'chat_id' IS NULL OR m.cli_metadata->>'chat_id'=c.data->>'external_id')
 AND NOT m.bot AND m.thread_id<>'' AND (m.case_id IS NOT NULL OR
   (NOT m.deleted AND m.message_type IN ('text','post','merge_forward') AND btrim(m.content)<>''))`

func (s *Service) scheduleLarkAnalysis(ctx context.Context) error {
	// Keep the archive backlog out of the live work queue. Prefer recent threads.
	rows, err := many(ctx, s.DB, `WITH active AS (
		SELECT payload FROM jobs WHERE kind='lark_analyze' AND status IN ('pending','running')
	), candidates AS (
		SELECT DISTINCT ON (m.channel_id,m.thread_id)
			m.channel_id,m.thread_id,c.data->>'external_id' AS chat_id,m.connector_id,m.occurred_at,
			'lark-analyze:'||m.id||':'||m.version||':'||c.version AS job_key
		`+larkAnalysisSource+`
		AND m.cli_metadata IS NOT NULL AND NOT (m.cli_metadata ? 'analyzed')
		ORDER BY m.channel_id,m.thread_id,m.updated_at DESC,m.id
	)
	SELECT to_jsonb(t) FROM candidates t
	WHERE NOT EXISTS (SELECT FROM active WHERE payload->>'channel_id'=t.channel_id AND payload->>'thread_id'=t.thread_id)
	AND NOT EXISTS (SELECT FROM jobs WHERE dedupe_key=t.job_key)
	ORDER BY t.occurred_at DESC,t.channel_id,t.thread_id
	LIMIT GREATEST(0,2-(SELECT count(*) FROM active))`)
	if err != nil || len(rows) == 0 {
		return err
	}
	model, err := s.CurrentModel(ctx)
	if err != nil || model == nil {
		return err
	}
	for _, p := range rows {
		if err = enqueue(ctx, s.DB, "lark_analyze", Str(p, "job_key"), p, 0); err != nil {
			return err
		}
	}
	return nil
}

func larkAnalysisMessages(ctx context.Context, q DB, p Data, lock bool) ([]Data, error) {
	query := `SELECT jsonb_build_object('id',m.id,'external_id',m.external_id,'version',m.version,
		'case_id',m.case_id,'content',m.content,'deleted',m.deleted,'thread',m.platform_thread_id,
		'archive',m.cli_metadata IS NOT NULL,'pending',m.cli_metadata IS NOT NULL AND NOT (m.cli_metadata ? 'analyzed'),
		'provider',co.data->>'provider','name',c.name,'scope',c.data->>'focus_scope',
		'channel_version',c.version,'connector_version',co.version)
		` + larkAnalysisSource + `
		AND m.channel_id=$1 AND m.connector_id=$2 AND c.data->>'external_id'=$4
		AND (m.thread_id=$3 OR (m.external_id=$3 AND m.case_id IS NOT NULL))
		ORDER BY m.occurred_at,m.external_id`
	if lock {
		query += " FOR UPDATE OF m FOR SHARE OF c,co"
	}
	return many(ctx, q, query, Str(p, "channel_id"), Str(p, "connector_id"), Str(p, "thread_id"), Str(p, "chat_id"))
}

func larkArchiveOwnerScopes(ctx context.Context, q DB) (map[string]string, error) {
	var scopes map[string]string
	err := q.QueryRow(ctx, `SELECT COALESCE(jsonb_object_agg(data->>'module',data->>'focus_scope'),'{}'::jsonb)
		FROM configs WHERE kind='owner-routes' AND data->>'enabled'='true'
		AND btrim(data->>'module') NOT IN ('','*') AND btrim(data->>'focus_scope')<>''`).Scan(&scopes)
	return scopes, err
}

func (s *Service) analyzeLarkThread(ctx context.Context, p Data) error {
	msgs, err := larkAnalysisMessages(ctx, s.DB, p, false)
	if err != nil || len(msgs) == 0 {
		return err
	}
	first := msgs[0]
	var ids, parts []string
	var cid, last string
	var pending, revised bool
	for _, m := range msgs {
		if Bool(m, "pending") {
			pending = true
			revised = revised || Str(m, "case_id") != ""
		}
		if Bool(m, "archive") && (Bool(m, "pending") || Str(m, "case_id") == "") {
			ids = append(ids, Str(m, "id"))
		}
		if Str(m, "case_id") != "" {
			cid = Str(m, "case_id")
		}
		if !Bool(m, "deleted") {
			parts = append(parts, Str(m, "content"))
			last = Str(m, "external_id")
		}
	}
	if !pending {
		return nil
	}
	description := boundedText(strings.Join(parts, "\n\n"), 64000)
	var result integration.Classification
	var usage integration.Usage
	var scopes map[string]string
	if cid == "" && strings.TrimSpace(description) != "" {
		model, err := s.CurrentModel(ctx)
		if err != nil {
			return err
		}
		if model == nil {
			return Fail(503, "model_unavailable", "请先配置问题分类模型")
		}
		facts := Data{"source": Str(first, "provider"), "group": Str(first, "name"), "configured_support_scope": Str(first, "scope")}
		scopes, err = larkArchiveOwnerScopes(ctx, s.DB)
		if err != nil {
			return err
		}
		if len(scopes) != 0 {
			facts["oncall_scopes"] = scopes
		}
		input := "<agentowl_context>" + string(JSON(facts)) + "</agentowl_context>\n" + boundedText(description, 24000)
		limit := int64(len(input) + 8192)
		reservation, err := s.ReserveBudget(ctx, Str(p, "job_key"), limit)
		if err != nil {
			return err
		}
		result, usage, err = s.budgetedAgent(model, limit, Data{"channel_id": Str(p, "channel_id")}, "").ClassifyInput(ctx, integration.ClassificationInput{Text: input, Archive: true})
		if settle := s.SettleBudget(ctx, reservation, usage.TotalTokens); settle != nil {
			return settle
		}
		if err != nil {
			return err
		}
	}
	return s.transaction(ctx, func(tx pgx.Tx) error {
		// Serialize with native ingestion only after the network call.
		channel, thread := Str(p, "channel_id"), Str(p, "thread_id")
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", Str(p, "connector_id")+":"+channel+":"+thread); err != nil {
			return err
		}
		current, err := larkAnalysisMessages(ctx, tx, p, true)
		if err != nil {
			return err
		}
		if Hash(JSON(current)) != Hash(JSON(msgs)) {
			return Fail(409, "source_pending", "话题已更新，等待重新分析")
		}
		if scopes != nil {
			currentScopes, err := larkArchiveOwnerScopes(ctx, tx)
			if err != nil {
				return err
			}
			if !maps.Equal(scopes, currentScopes) {
				return Fail(409, "source_pending", "值班范围已更新，等待重新分析")
			}
		}
		if cid == "" && result.SupportRelevance == "in_scope" && (len(scopes) == 0 || scopes[result.Module] != "") {
			cid = ID()
			title := sanitizeTitleLine(integration.Redact(result.Title))
			if title == "" {
				title = cleanFallbackCaseTitle(description)
			}
			env := Data{"source_thread": thread, "historical": true, "lark_archive": true, "external_channel_id": Str(p, "chat_id"), "platform_thread_id": Str(first, "thread"), "last_message_id": last}
			module := result.Module
			if len(scopes) == 0 {
				module = boundedText(fallback(integration.Redact(module), "general"), 80)
			}
			_, err = tx.Exec(ctx, `INSERT INTO cases(id,canonical_case_id,title,description,channel_id,reply_mode,source,created_by,environment,support_relevance,category,module,summary,status)
				VALUES($1,$1,$2,$3,$4,'draft',$5,'system:ingest',$6,'in_scope',$7,$8,$9,'open')`,
				cid, boundedText(title, 120), description, channel, Str(first, "provider"), JSON(env), result.Type,
				module, integration.Redact(result.Reason))
			if err != nil {
				return err
			}
			if err = caseEvent(ctx, tx, cid, "classified", "system:model", result.Reason, Data{"usage": usage, "historical": true, "needs_human": result.NeedsHuman}); err != nil {
				return err
			}
		} else if cid != "" {
			if err = updateLarkArchiveCase(ctx, tx, cid, description, last, revised); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `UPDATE source_messages SET case_id=COALESCE(case_id,$2::uuid),
			cli_metadata=cli_metadata||'{"analyzed":true}'::jsonb WHERE id=ANY($1::uuid[])`, ids, nullIfBlank(cid))
		return err
	})
}

func updateLarkArchiveCase(ctx context.Context, tx pgx.Tx, cid, description, last string, revised bool) error {
	title := fallback(cleanFallbackCaseTitle(description), "已撤回的用户问题")
	tag, err := tx.Exec(ctx, `UPDATE cases SET description=$2,environment=jsonb_set(environment,'{last_message_id}',to_jsonb($3::text)),
		title=CASE WHEN $4 THEN $5 ELSE title END,summary=CASE WHEN $4 THEN '' ELSE summary END,
		status=CASE WHEN $3='' THEN 'closed' ELSE status END,version=version+1,updated_at=now()
		WHERE id=$1 AND environment->>'lark_archive'='true'`, cid, description, last, revised, title)
	if err != nil || tag.RowsAffected() == 0 {
		return err
	}
	return invalidateSourceReplies(ctx, tx, cid)
}
