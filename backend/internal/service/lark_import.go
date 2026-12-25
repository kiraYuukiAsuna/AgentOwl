package service

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"time"

	"agentowl/backend/internal/integration"
	"github.com/jackc/pgx/v5"
)

type larkImportRequest struct {
	profile, channel          string
	version, connectorVersion int64
	bot                       *integration.LarkClient
	threadStarts              map[string]time.Time
	Chat                      string    `json:"chat_id"`
	App                       string    `json:"app_id"`
	Start                     time.Time `json:"start"`
	End                       time.Time `json:"end"`
}

var chatIDPattern = regexp.MustCompile(`^oc_[A-Za-z0-9_-]+$`)

const (
	larkOverlap     = 5 * time.Minute
	larkThreadBatch = 128
)

func (s *Service) larkImportChannel(ctx context.Context, req larkImportRequest) (Data, error) {
	identity := "user"
	if req.bot != nil {
		identity = "bot"
	}
	matches, err := many(ctx, s.DB, `SELECT jsonb_build_object('id',c.id,'version',c.version,'connector_id',a.id,
		'connector_version',a.version,'last_synced_at',c.data->>'last_synced_at')
	FROM configs c JOIN configs a ON a.id::text=c.data->>'connector_id' AND a.kind='connectors'
	WHERE c.kind='channels' AND c.data->>'external_id'=$1 AND `+larkSyncSQL+`=$3
	AND COALESCE(c.data->>'kind','chat')='chat' AND COALESCE(c.data->>'private','false')='false'
	AND a.data->>'provider' IN ('feishu','lark') AND a.data->>'app_id'=$2
	AND COALESCE(a.data->>'enabled','true')='true'
	AND COALESCE(a.data->>'status','') NOT IN ('disabled','revoked')`, req.Chat, req.App, identity)
	if err != nil {
		return nil, err
	}
	if len(matches) != 1 {
		return nil, errors.New("请检查群 ID、应用 ID 和同步身份，需匹配唯一启用的群")
	}
	return matches[0], nil
}

type larkBatch func([]integration.LarkCLIMessage) error
type larkPull func(context.Context, larkImportRequest, []string, larkBatch) error

// The standalone host collector uses the same archive transactions as the managed worker.
func (s *Service) ImportLark(ctx context.Context, in io.Reader, out io.Writer) (err error) {
	dec, enc := json.NewDecoder(in), json.NewEncoder(out)
	var req larkImportRequest
	if dec.Decode(&req) != nil || !chatIDPattern.MatchString(req.Chat) || req.App == "" {
		return errors.New("需要有效的飞书群 ID、应用 ID 和带时区的时间")
	}
	return s.runLarkImport(ctx, req, out, func(_ context.Context, plan larkImportRequest, threads []string, save larkBatch) error {
		if err := enc.Encode(Data{"start": plan.Start, "end": plan.End, "threads": threads}); err != nil {
			return err
		}
		for {
			var batch struct {
				Messages []integration.LarkCLIMessage `json:"messages"`
				Done     bool                         `json:"done"`
			}
			if dec.Decode(&batch) != nil || len(batch.Messages) > 100 || (batch.Done && batch.Messages != nil) || (!batch.Done && len(batch.Messages) == 0) {
				return errors.New("同步数据不完整，未推进水位")
			}
			if batch.Done {
				return nil
			}
			if err := save(batch.Messages); err != nil {
				return err
			}
		}
	})
}

func (s *Service) runLarkImport(ctx context.Context, req larkImportRequest, out io.Writer, pull larkPull) (err error) {
	release, err := s.runtimeEvaluationLock(ctx, "lark-import:"+req.Chat)
	if err != nil {
		return err
	}
	defer release()
	ch, err := s.larkImportChannel(ctx, req)
	if err != nil {
		return err
	}
	cid, co := Str(ch, "id"), Str(ch, "connector_id")
	if req.bot != nil && req.connectorVersion != Num(ch, "connector_version") {
		return Conflict
	}
	if req.channel != "" && (req.channel != cid || req.version != Num(ch, "version")) {
		return Conflict
	}
	now := time.Now().UTC().Truncate(time.Second)
	if req.End.IsZero() {
		req.End = now
	}
	var last time.Time
	if v := Str(ch, "last_synced_at"); v != "" {
		last, err = time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return errors.New("渠道同步水位无效")
		}
	}
	incremental := req.Start.IsZero()
	if incremental {
		if last.IsZero() {
			return errors.New("首次同步请用 --start 指定历史起点")
		}
		req.Start = last.Add(-larkOverlap)
	}
	if !req.Start.Before(req.End) || req.End.After(now) {
		return errors.New("同步时间范围无效，结束时间不能晚于当前时间")
	}
	// A separate historical window must never skip a gap or rewind the live cursor.
	advance := last.IsZero() || (!req.Start.After(last) && req.End.After(last))
	threads := []string{}
	if incremental || (advance && !last.IsZero()) {
		// Keep each cursor even if a skipped thread turns up in the chat page.
		rows, err := s.DB.Query(ctx, `WITH active AS (
			SELECT platform_thread_id FROM source_messages
			WHERE connector_id=$1 AND channel_id=$2 AND platform_thread_id<>'' AND occurred_at >= now()-interval '1 day'
			GROUP BY platform_thread_id ORDER BY max(occurred_at) DESC,platform_thread_id LIMIT 16
		)
		SELECT thread_key,synced_until,thread_key IN (SELECT platform_thread_id FROM active)
		FROM source_sync_status WHERE connector_id=$1 AND channel_id=$2 AND thread_key<>''
		AND coverage->>'chat_id'=$3 ORDER BY synced_until NULLS FIRST,thread_key`, co, cid, req.Chat)
		if err != nil {
			return err
		}
		defer rows.Close()
		req.threadStarts = make(map[string]time.Time)
		for rows.Next() {
			var key string
			var until *time.Time
			var active bool
			if err := rows.Scan(&key, &until, &active); err != nil {
				return err
			}
			if incremental && until != nil && until.Before(last) {
				req.threadStarts[key] = until.Add(-larkOverlap)
			}
			if !incremental || active || len(threads) < larkThreadBatch {
				threads = append(threads, key)
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	defer func() {
		if err != nil {
			const reason = "群消息同步未完成，请检查采集端日志"
			_ = s.recordSourceSyncStatus(ctx, s.DB, co, cid, "", time.Time{}, reason)
			_, _ = s.DB.Exec(ctx, `UPDATE configs SET data=data||$3::jsonb WHERE id=$1 AND version=$2`, cid, Num(ch, "version"), JSON(Data{"poll_last_error": reason}))
		}
	}()
	changed := 0
	discovered := map[string]bool{}
	for _, thread := range threads {
		discovered[thread] = true
	}
	save := func(messages []integration.LarkCLIMessage) error {
		return s.transaction(ctx, func(tx pgx.Tx) error {
			if req.profile != "" {
				if e := tx.QueryRow(ctx, `SELECT FROM lark_collector_auth WHERE purpose='archive' AND connector_id=$1 AND id=$2 AND status='ready' FOR SHARE`, co, req.profile).Scan(); e != nil {
					return Conflict
				}
			}
			if e := tx.QueryRow(ctx, `SELECT FROM configs c, configs a
			WHERE c.id=$1 AND c.version=$2 AND a.id=$3 AND a.version=$4
			AND COALESCE(a.data->>'status','') NOT IN ('disabled','revoked')
			FOR SHARE OF c,a`, cid, Num(ch, "version"), co, Num(ch, "connector_version")).Scan(); e != nil {
				if errors.Is(e, pgx.ErrNoRows) {
					return Conflict
				}
				return e
			}
			for _, m := range messages {
				saved, e := s.importLarkMessage(ctx, tx, ch, req, m, incremental)
				if e != nil {
					return e
				}
				if saved {
					changed++
				}
				if m.ThreadID != "" && !discovered[m.ThreadID] {
					discovered[m.ThreadID] = true
					threads = append(threads, m.ThreadID)
				}
			}
			if messages != nil {
				return nil
			}
			if advance {
				last = req.End
			}
			// Track even empty threads and roots already owned by native events.
			_, e := tx.Exec(ctx, `INSERT INTO source_sync_status(connector_id,channel_id,thread_key,backfilled,synced_until,last_attempt_at,coverage)
			SELECT $1::uuid,$2::text,t,true,$3::timestamptz,now(),jsonb_build_object('chat_id',$4::text) FROM unnest($5::text[]) t
			ON CONFLICT(connector_id,channel_id,thread_key) DO UPDATE SET
			synced_until=CASE WHEN NOT $6 AND source_sync_status.synced_until<$7 THEN source_sync_status.synced_until
				ELSE GREATEST(source_sync_status.synced_until,excluded.synced_until) END,backfilled=true,
			coverage=excluded.coverage,last_attempt_at=now(),last_error='',updated_at=now()`, co, cid, req.End, req.Chat, threads, incremental, req.Start)
			if e != nil {
				return e
			}
			patch := Data{"last_synced_at": last, "last_polled_at": time.Now().UTC(), "poll_last_error": ""}
			if _, e = tx.Exec(ctx, `UPDATE configs SET data=data||$2::jsonb,updated_at=now() WHERE id=$1`, cid, JSON(patch)); e != nil {
				return e
			}
			return s.recordSourceSyncStatus(ctx, tx, co, cid, "", last, "")
		})
	}
	if err = pull(ctx, req, threads, save); err != nil {
		return err
	}
	if err = save(nil); err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(Data{"chat_id": req.Chat, "changed": changed, "threads": len(threads), "last_synced_at": last})
}

func (s *Service) importLarkMessage(ctx context.Context, tx pgx.Tx, ch Data, req larkImportRequest, m integration.LarkCLIMessage, incremental bool) (bool, error) {
	ev, err := m.ArchiveEvent(req.Chat)
	if err != nil {
		return false, err
	}
	start := req.Start
	if earlier, ok := req.threadStarts[m.ThreadID]; ok && earlier.Before(start) {
		start = earlier
	}
	if len(m.CreateTime) == len("2006-01-02 15:04") {
		start = start.Truncate(time.Minute)
	}
	if !ev.OccurredAt.Before(req.End) {
		return false, nil
	}
	co := Str(ch, "connector_id")
	if ev.OccurredAt.Before(start) {
		if !incremental || (!m.Deleted && !m.Updated) {
			return false, nil
		}
		// Don't import older, out-of-range messages just because the thread API returned them.
		var known bool
		if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM source_messages WHERE connector_id=$1 AND channel_id=$2 AND external_id=$3)`, co, Str(ch, "id"), ev.MessageID).Scan(&known); err != nil || !known {
			return false, err
		}
	}
	// Analysis runs separately. Live ingestion also queues task routing and IM operations.
	saved, err := s.archiveSourceEvent(ctx, tx, co, ch, ev, "", sourceThread(ev), &m)
	return saved != nil, err
}
