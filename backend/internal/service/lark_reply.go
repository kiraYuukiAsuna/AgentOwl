package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"agentowl/backend/internal/integration"
	"github.com/jackc/pgx/v5"
)

func (s *Service) LarkMessages(ctx context.Context, a Actor, id, query string) (Data, error) {
	if !a.Has("admin") {
		return nil, Forbidden
	}
	ch, _, err := s.config(ctx, s.DB, id, "channels")
	if err != nil {
		return nil, err
	}
	if !larkGroup(ch) || len(query) > 500 {
		return nil, NotFound
	}
	items, err := many(ctx, s.DB, `SELECT jsonb_build_object('id',m.id,'version',m.version,'external_id',m.external_id,'sender_name',m.sender_name,
 'occurred_at',m.occurred_at,'content',left(m.content,500),'reply_status',o.status,'reply_error',o.error,'reply_identity',CASE WHEN o.kind='lark_bot_reply' THEN 'bot' WHEN o.kind='lark_user_reply' THEN 'user' END)
 FROM source_messages m LEFT JOIN LATERAL (SELECT kind,status,error FROM external_operations
 WHERE kind IN ('lark_user_reply','lark_bot_reply') AND subject_id=m.id::text AND request->>'actor_id'=$4 ORDER BY created_at DESC LIMIT 1) o ON true
 WHERE m.channel_id=$1 AND m.connector_id=$2 AND NOT m.deleted AND m.external_id ~ '^om_[A-Za-z0-9_-]+$'
 AND ($3='' OR m.external_id=$3 OR strpos(m.content,$3)>0) ORDER BY m.occurred_at DESC,m.id DESC LIMIT 30`, id, Str(ch, "connector_id"), strings.TrimSpace(query), a.ID)
	if err != nil {
		return nil, err
	}
	for _, m := range items {
		m["content"] = integration.Redact(Str(m, "content"))
	}
	return Data{"items": items}, nil
}

func (s *Service) ReplyLarkMessage(ctx context.Context, tx pgx.Tx, a Actor, id string, b Data) (Data, error) {
	if !a.Has("admin") {
		return nil, Forbidden
	}
	body := strings.TrimSpace(Str(b, "body"))
	if !Bool(b, "confirmed") || !validID(Str(b, "message_id")) || body == "" || len(body) > 24000 || integration.Redact(body) != body {
		return nil, Fail(422, "invalid_message", "请确认目标消息和回复正文，正文不能为空、过长或含有敏感凭据")
	}
	ch, _, err := s.config(ctx, tx, id, "channels")
	if err != nil {
		return nil, err
	}
	if err = checkVersion(ch, b); err != nil {
		return nil, err
	}
	co, _, err := s.config(ctx, tx, Str(ch, "connector_id"), "connectors")
	if err != nil {
		return nil, err
	}
	identity, err := requestedLarkReply(ch, b)
	if err != nil {
		return nil, err
	}
	target := larkTarget(ch, co)
	subject := Str(b, "message_id")
	req := Data{"actor_id": a.ID, "authorization_id": Str(b, "authorization_id"), "message_version": Num(b, "message_version"), "body": body}
	kind := "lark_" + identity + "_reply"
	if _, err = s.larkReplyTarget(ctx, tx, Data{"kind": kind, "subject_id": subject, "target": target, "request": req}); err != nil {
		return nil, err
	}
	op := ID()
	if _, err = tx.Exec(ctx, `INSERT INTO external_operations(id,kind,subject_id,dedupe_key,target,request) VALUES($1,$6,$2,$3,$4,$5)`, op, subject, kind+":"+op, JSON(target), JSON(req), kind); err != nil {
		return nil, err
	}
	if err = enqueue(ctx, tx, "dispatch_external", "dispatch:"+op, Data{"operation_id": op}, 0); err != nil {
		return nil, err
	}
	if err = audit(ctx, tx, a, kind, "channels", id, op); err != nil {
		return nil, err
	}
	return Data{"id": op, "status": "accepted"}, nil
}

func larkTarget(ch, co Data) Data {
	return Data{"channel_id": Str(ch, "id"), "channel_version": Num(ch, "version"), "external_id": Str(ch, "external_id"), "connector_id": Str(co, "id"), "connector_version": Num(co, "version")}
}

var errLarkReplyOff = Fail(422, "lark_reply_disabled", "该群已关闭回复")

func requestedLarkReply(ch, b Data) (string, error) {
	id := larkReplyIdentity(ch)
	if id == "off" {
		return "", errLarkReplyOff
	}
	if _, ok := b["lark_reply_identity"]; ok {
		id = Str(b, "lark_reply_identity")
	} else if Str(b, "authorization_id") != "" {
		// Older clients confirmed a personal reply before Bot replies were available.
		id = "user"
	}
	if !contains([]string{"user", "bot"}, id) {
		return "", Fail(422, "validation", "请指定回复身份")
	}
	if id == "bot" && !Bool(ch, "enabled") {
		return "", Fail(422, "disabled", "该群已关闭 Bot 回复")
	}
	return id, nil
}

func personalReply(op Data) bool {
	return Str(op, "kind") == "lark_user_reply" || Str(op, "kind") == "reply_send" && len(Object(Object(op, "request"), "lark_user")) > 0
}

func (s *Service) larkReplyTarget(ctx context.Context, q DB, op Data) (Data, error) {
	target, req := Object(op, "target"), Object(op, "request")
	subject := Str(op, "subject_id")
	if Str(op, "kind") == "reply_send" {
		req = Object(req, "lark_user")
		subject = Str(req, "source_id")
	}
	ch, co, err := s.operationChannel(ctx, q, op)
	if err != nil {
		return nil, err
	}
	if larkReplyIdentity(ch) == "off" {
		return nil, errLarkReplyOff
	}
	if !larkGroup(ch) || !larkConnector(co) || Str(ch, "external_id") != Str(target, "external_id") || Num(ch, "version") != Num(target, "channel_version") || Str(co, "id") != Str(target, "connector_id") || Num(co, "version") != Num(target, "connector_version") {
		return nil, Conflict
	}
	row, err := one(ctx, q, `SELECT jsonb_build_object('message',m.external_id,'thread',m.platform_thread_id)
 FROM source_messages m JOIN principals p ON p.id=$1 AND p.active AND (p.role='admin' OR 'admin'=ANY(p.roles))
 WHERE m.id=$2 AND m.version=$3 AND NOT m.deleted AND m.external_id ~ '^om_[A-Za-z0-9_-]+$' AND m.channel_id=$4 AND m.connector_id=$5`,
		Str(req, "actor_id"), subject, Num(req, "message_version"), Str(ch, "id"), Str(co, "id"))
	if err != nil {
		return nil, err
	}
	if Str(op, "kind") == "lark_bot_reply" {
		if !Bool(ch, "enabled") {
			return nil, Forbidden
		}
		return row, nil
	}
	var profile string
	err = q.QueryRow(ctx, `SELECT id FROM lark_collector_auth WHERE connector_id=$1 AND actor_id=$2 AND purpose='reply' AND status='ready' AND app_id=$3`, Str(co, "id"), Str(req, "actor_id"), Str(co, "app_id")).Scan(&profile)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, Fail(422, "lark_reply_auth", "请在「设置 → lark-cli」授权个人回复")
	}
	if err != nil {
		return nil, err
	}
	if Hash([]byte(profile)) != Str(req, "authorization_id") {
		return nil, Conflict
	}
	row["profile"], row["app"] = profile, Str(co, "app_id")
	return row, nil
}

func (s *Service) dispatchBotArchiveReply(ctx context.Context, op Data) (Data, error) {
	row, err := s.larkReplyTarget(ctx, s.DB, op)
	if err != nil {
		return nil, err
	}
	target := Object(op, "target")
	bot, co, err := s.supportLark(ctx, s.DB, Str(target, "connector_id"))
	if err != nil {
		return nil, err
	}
	if Num(co, "version") != Num(target, "connector_version") {
		return nil, Conflict
	}
	// When the channel has been rebound, verify ownership before addressing an older message.
	var rebound bool
	if err = s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT FROM config_versions WHERE config_id=$1 AND data->>'external_id' IS DISTINCT FROM $2)`, Str(target, "channel_id"), Str(target, "external_id")).Scan(&rebound); err != nil {
		return nil, err
	}
	if rebound {
		items, e := bot.GetMessage(ctx, Str(row, "message"))
		if e != nil {
			return nil, e
		}
		if len(items) != 1 || items[0].ChatID != Str(target, "external_id") || items[0].MessageID != Str(row, "message") || items[0].Deleted {
			return nil, Conflict
		}
		if _, e = s.larkReplyTarget(ctx, s.DB, op); e != nil {
			return nil, e
		}
	}
	sent, err := bot.SendMessage(ctx, integration.SendMessageRequest{ReplyTo: Str(row, "message"), ReplyInThread: Str(row, "thread") != "", MessageType: "text", Content: JSON(Data{"text": Str(Object(op, "request"), "body")}), UUID: Str(op, "id")})
	if err != nil {
		return nil, err
	}
	return Data{"remote_id": sent.MessageID}, nil
}

func (s *Service) dispatchLarkReply(ctx context.Context, op Data) (result Data, err error) {
	s.cliUse.RLock()
	defer s.cliUse.RUnlock()
	row, err := s.larkReplyTarget(ctx, s.DB, op)
	if err != nil {
		return nil, err
	}
	profile, message := Str(row, "profile"), Str(row, "message")
	release, err := s.runtimeEvaluationLock(ctx, "lark-profile:"+profile)
	if err != nil {
		return nil, err
	}
	defer release()
	defer func() {
		var se *Error
		if errors.As(err, &se) && se.Code == "lark_auth" {
			if e := s.transaction(ctx, func(tx pgx.Tx) error { return expireLark(ctx, tx, profile, safeError(err)) }); e != nil {
				err = e
			}
		}
	}()
	call, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if _, err = s.larkUser(call, profile, Str(row, "app"), false, replyScopes); err != nil {
		return nil, err
	}
	// An archived message can predate a change of the channel's chat ID.
	var original struct {
		Identity string
		Data     struct{ Items []Data }
	}
	if err = s.larkCommand(call, profile, "", &original, "api", "GET", "/open-apis/im/v1/messages/"+message, "--as", "user", "--format", "json"); err != nil {
		return nil, err
	}
	chat := Str(Object(op, "target"), "external_id")
	items := original.Data.Items
	if original.Identity != "user" || len(items) != 1 || Str(items[0], "message_id") != message || Str(items[0], "chat_id") != chat || Bool(items[0], "deleted") {
		return nil, Conflict
	}
	if _, err = s.larkReplyTarget(ctx, s.DB, op); err != nil {
		return nil, err
	}
	if Str(op, "kind") == "reply_send" {
		if err = s.validateExternal(ctx, s.DB, op); err != nil {
			return nil, err
		}
	}
	args := []string{"im", "+messages-reply", "--as", "user", "--message-id", message, "--text", "-", "--idempotency-key", Str(op, "id"), "--format", "json"}
	if Str(row, "thread") != "" {
		args = append(args, "--reply-in-thread")
	}
	var sent Data
	err = s.larkCommand(call, profile, Str(Object(op, "request"), "body"), &sent, args...)
	if err != nil {
		var se *Error
		if errors.As(err, &se) && (se.Code == "lark_auth" || se.Code == "lark_permission") {
			return nil, err
		}
		return nil, errors.New("lark-cli reply outcome unknown")
	}
	data := Object(sent, "data")
	if Str(sent, "identity") != "user" || sent["ok"] == false || Str(data, "chat_id") != chat || !strings.HasPrefix(Str(data, "message_id"), "om_") {
		return nil, errors.New("lark-cli reply not confirmed")
	}
	return Data{"remote_id": Str(data, "message_id")}, nil
}
