package service

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"time"

	"agentowl/backend/internal/integration"
	"github.com/jackc/pgx/v5"
)

func larkGroup(ch Data) bool {
	return !Bool(ch, "private") && fallback(Str(ch, "kind"), "chat") == "chat" && chatIDPattern.MatchString(Str(ch, "external_id"))
}

// Existing groups retain their CLI setting until an identity is selected.
const larkSyncSQL = `COALESCE(c.data->>'lark_sync_identity', CASE WHEN COALESCE(c.data->>'lark_cli_enabled',c.data->>'enabled')='true' THEN 'user' ELSE 'off' END)`

func larkSyncIdentity(ch Data) string {
	if id := Str(ch, "lark_sync_identity"); id != "" {
		return id
	}
	if cliEnabled(ch) {
		return "user"
	}
	return "off"
}

func cliEnabled(ch Data) bool {
	if _, ok := ch["lark_cli_enabled"]; ok {
		return Bool(ch, "lark_cli_enabled")
	}
	return Bool(ch, "enabled")
}

func larkReplyIdentity(ch Data) string {
	if id := Str(ch, "lark_reply_identity"); id != "" {
		return id
	}
	if Bool(ch, "enabled") {
		return "bot"
	}
	return "user"
}

func (s *Service) scheduleLarkPolls(ctx context.Context) error {
	return s.transaction(ctx, func(tx pgx.Tx) error {
		rows, err := many(ctx, tx, `SELECT to_jsonb(c) FROM configs c LEFT JOIN lark_collector_auth a ON a.purpose='archive' AND a.connector_id::text=c.data->>'connector_id'
   JOIN configs co ON co.kind='connectors' AND co.id::text=c.data->>'connector_id' AND co.data->>'provider' IN ('lark','feishu')
   WHERE c.kind='channels' AND (`+larkSyncSQL+`='bot' OR (`+larkSyncSQL+`='user' AND a.status='ready' AND a.app_id=co.data->>'app_id'))
   AND c.data->>'last_synced_at' IS NOT NULL AND COALESCE(c.data->>'poll_interval_minutes','0')<>'0'
   ORDER BY c.data->>'poll_last_attempt_at' NULLS FIRST LIMIT 1000 FOR UPDATE OF c SKIP LOCKED`)
		if err != nil {
			return err
		}
		for _, row := range rows {
			ch := configPublic(row)
			last, _ := time.Parse(time.RFC3339Nano, Str(ch, "poll_last_attempt_at"))
			if time.Since(last) < time.Duration(Num(ch, "poll_interval_minutes"))*time.Minute {
				continue
			}
			co, _, e := s.config(ctx, tx, Str(ch, "connector_id"), "connectors")
			if e != nil {
				return e
			}
			if !larkConnector(co) || !larkGroup(ch) {
				continue
			}
			if e = queueLarkSync(ctx, tx, ch, co, Data{}); e != nil && !errors.Is(e, errLarkBusy) {
				return e
			}
		}
		return nil
	})
}

var errLarkBusy = Fail(409, "sync_busy", "该群正在同步，请稍后查看结果")

func queueLarkSync(ctx context.Context, tx pgx.Tx, ch, co, p Data) error {
	identity := larkSyncIdentity(ch)
	if !larkConnector(co) || !larkGroup(ch) || !contains([]string{"bot", "user"}, identity) {
		return Fail(422, "disabled", "请先选择此群的同步身份")
	}
	if identity == "user" {
		var profile string
		if err := tx.QueryRow(ctx, `SELECT id FROM lark_collector_auth WHERE purpose='archive' AND connector_id=$1 AND status='ready' AND app_id=$2`, Str(co, "id"), Str(co, "app_id")).Scan(&profile); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return Fail(422, "lark_auth", "请先在「设置 → lark-cli」完成群消息授权")
			}
			return err
		}
		p["profile"] = profile
	}
	p["identity"] = identity
	now := time.Now().UTC()
	start, end := Str(p, "start"), Str(p, "end")
	until := now
	if end != "" {
		t, e := time.Parse(time.RFC3339, end)
		if e != nil || t.After(now) {
			return Fail(422, "validation", "结束时间不能晚于当前时间")
		}
		until = t
	}
	if start == "" {
		if Str(ch, "last_synced_at") == "" || end != "" {
			return Fail(422, "validation", "首次同步或指定区间时请选择起始时间")
		}
	} else if t, e := time.Parse(time.RFC3339, start); e != nil || !t.Before(until) {
		return Fail(422, "validation", "请选择有效的同步时间范围")
	}
	id := Str(ch, "id")
	row, err := locked(ctx, tx, "configs", id)
	if err != nil {
		return err
	}
	if Num(row, "version") != Num(ch, "version") {
		return Conflict
	}
	var active bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT FROM jobs WHERE kind='lark_sync' AND status IN ('pending','running') AND payload->>'channel_id'=$1)`, id).Scan(&active); err != nil {
		return err
	}
	if active {
		return errLarkBusy
	}
	p["channel_id"], p["version"] = id, Num(ch, "version")
	if err := enqueue(ctx, tx, "lark_sync", "lark-sync:"+ID(), p, 0); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `UPDATE configs SET data=data||$2::jsonb WHERE id=$1`, id, JSON(Data{"poll_last_attempt_at": now, "poll_last_error": ""}))
	return err
}

func (s *Service) syncLark(ctx context.Context, p Data) error {
	profile := Str(p, "profile")
	ch, _, err := s.config(ctx, s.DB, Str(p, "channel_id"), "channels")
	if err != nil {
		return err
	}
	identity := fallback(Str(p, "identity"), "user")
	if Num(ch, "version") != Num(p, "version") || !larkGroup(ch) || identity != larkSyncIdentity(ch) {
		return Conflict
	}
	co, _, err := s.config(ctx, s.DB, Str(ch, "connector_id"), "connectors")
	if err != nil {
		return err
	}
	req := larkImportRequest{channel: Str(ch, "id"), version: Num(ch, "version"), profile: profile, Chat: Str(ch, "external_id"), App: Str(co, "app_id")}
	if !larkConnector(co) {
		return Conflict
	}
	if v := Str(p, "start"); v != "" {
		req.Start, err = time.Parse(time.RFC3339, v)
		if err != nil {
			return Conflict
		}
	}
	if v := Str(p, "end"); v != "" {
		req.End, err = time.Parse(time.RFC3339, v)
		if err != nil {
			return Conflict
		}
	}
	if identity == "bot" {
		client, current, e := s.supportLark(ctx, s.DB, Str(co, "id"))
		if e != nil {
			return e
		}
		if Num(current, "version") != Num(co, "version") || profile != "" {
			return Conflict
		}
		req.bot = client
		req.connectorVersion = Num(current, "version")
		return s.runLarkImport(ctx, req, io.Discard, s.pullLark)
	}
	if identity != "user" || !validID(profile) {
		return Conflict
	}
	s.cliUse.RLock()
	defer s.cliUse.RUnlock()
	release, err := s.runtimeEvaluationLock(ctx, "lark-profile:"+profile)
	if err != nil {
		return err
	}
	defer release()
	if err = s.checkCollector(ctx, profile, Str(co, "id"), req.App); err != nil {
		return err
	}
	check, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if _, err = s.larkUser(check, profile, req.App, false, readScopes); err != nil {
		return err
	}
	return s.runLarkImport(ctx, req, io.Discard, s.pullLark)
}

func (s *Service) checkCollector(ctx context.Context, profile, connector, app string) error {
	var ready bool
	err := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT FROM lark_collector_auth WHERE purpose='archive' AND id=$1 AND connector_id=$2 AND app_id=$3 AND status='ready')`, profile, connector, app).Scan(&ready)
	if err != nil {
		return err
	}
	if !ready {
		return Fail(422, "lark_auth", "授权已变更，请在「设置 → lark-cli」检查授权")
	}
	return nil
}

type larkPage struct {
	Messages []integration.LarkCLIMessage `json:"messages"`
	More     *bool                        `json:"has_more"`
	Token    string                       `json:"page_token"`
	Thread   string                       `json:"thread_id"`
}
type larkResult struct {
	larkPage
	Data     *larkPage `json:"data"`
	OK       *bool     `json:"ok"`
	Identity string    `json:"identity"`
	Meta     struct {
		Pagination *struct {
			Complete *bool  `json:"complete"`
			Next     string `json:"next_token"`
		} `json:"pagination"`
	} `json:"meta"`
}

func (s *Service) pullLark(ctx context.Context, r larkImportRequest, known []string, save larkBatch) error {
	threads := append([]string{""}, known...)
	seen := map[string]bool{}
	for _, t := range threads {
		seen[t] = true
	}
	invalid := Fail(422, "lark_output", "飞书消息或分页结果不完整，未推进水位")
	for i := 0; i < len(threads); i++ {
		thread := threads[i]
		var token string
		tokens := map[string]bool{}
		for {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
			var res larkResult
			call, cancel := context.WithTimeout(ctx, 3*time.Minute)
			err := s.larkHistoryPage(call, r, thread, token, &res)
			cancel()
			if errors.Is(err, context.DeadlineExceeded) {
				return Fail(422, "lark_timeout", "飞书消息请求超时，请稍后重试")
			}
			if err != nil {
				return err
			}
			page := res.Data
			if page == nil {
				page = &res.larkPage
			}
			if (res.OK != nil && !*res.OK) || (res.Identity != "" && res.Identity != "user") || page.More == nil || page.Messages == nil || (page.Thread != "" && page.Thread != thread) {
				return invalid
			}
			if meta := res.Meta.Pagination; meta != nil && (meta.Complete == nil || *meta.Complete == *page.More || meta.Next != "" && meta.Next != page.Token) {
				return invalid
			}
			for j := range page.Messages {
				m := &page.Messages[j]
				if thread != "" {
					if m.ThreadID != "" && m.ThreadID != thread {
						return invalid
					}
					m.ThreadID = thread
				}
				if !seen[m.ThreadID] {
					threads = append(threads, m.ThreadID)
					seen[m.ThreadID] = true
				}
			}
			for batch := range slices.Chunk(page.Messages, 100) {
				if err := save(batch); err != nil {
					return err
				}
			}
			if !*page.More {
				break
			}
			if strings.TrimSpace(page.Token) == "" || tokens[page.Token] {
				return invalid
			}
			tokens[page.Token] = true
			token = page.Token
		}
	}
	return nil
}

func (s *Service) larkHistoryPage(ctx context.Context, r larkImportRequest, thread, token string, res *larkResult) error {
	if r.bot == nil {
		args := []string{"im", "+chat-messages-list", "--chat-id", r.Chat, "--start", r.Start.Format(time.RFC3339), "--end", r.End.Format(time.RFC3339)}
		if thread != "" {
			args = []string{"im", "+threads-messages-list", "--thread", thread}
		}
		args = append(args, "--as", "user", "--order", "asc", "--page-size", "50", "--page-all", "--page-limit", "100", "--page-delay", "200", "--no-reactions", "--format", "json")

		if token != "" {
			args = append(args, "--page-token", token)
		}
		return s.larkCommand(ctx, r.profile, "", res, args...)
	}
	q := integration.HistoryRequest{ContainerID: r.Chat, StartTime: r.Start, EndTime: r.End, PageToken: token}
	if thread != "" {
		q = integration.HistoryRequest{ContainerType: "thread", ContainerID: thread, PageToken: token}
	}
	page, err := r.bot.History(ctx, q)
	if err != nil {
		return larkHistoryError(err)
	}
	res.More = page.HasMore
	res.Token = page.PageToken
	res.Messages = make([]integration.LarkCLIMessage, 0, len(page.Items))
	for _, item := range page.Items {
		msg := integration.LarkCLIMessage{Message: item, Updated: item.UpdateTime != "" && item.UpdateTime != item.CreateTime}
		if !item.Deleted {
			event, e := item.Event()
			if e != nil {
				return Fail(422, "lark_output", "Bot 消息格式异常，未推进水位")
			}
			msg.Content, msg.Resources = event.Text, event.Attachments
		}
		res.Messages = append(res.Messages, msg)
	}
	return nil
}

func larkHistoryError(err error) error {
	return Fail(422, "lark_bot_history", "Bot 无法读取群历史或话题，请确认机器人已入群且应用已开通 im:message.group_msg。"+capabilityReadFailure(err))
}

func probeLarkHistory(ctx context.Context, bot *integration.LarkClient, chat string) (integration.MessagePage, error) {
	check, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return bot.History(check, integration.HistoryRequest{ContainerID: chat, PageSize: 1})
}
