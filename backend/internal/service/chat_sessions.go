package service

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"time"

	"github.com/jackc/pgx/v5"
)

func (s *Service) Chats(ctx context.Context, a Actor, cursor string) (Data, error) {
	if !a.Has("developer") {
		return nil, Forbidden
	}
	args := []any{a.ID}
	where := caseWhere("c", a, &args)
	after := ""
	if cursor != "" {
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		var key []string
		if err != nil || json.Unmarshal(raw, &key) != nil || len(key) != 2 || !validID(key[1]) {
			return nil, Fail(422, "invalid_cursor", "对话分页位置无效")
		}
		stamp, err := time.Parse(time.RFC3339Nano, key[0])
		if err != nil {
			return nil, Fail(422, "invalid_cursor", "对话分页位置无效")
		}
		after = " WHERE (updated_at,id)<(" + param(&args, stamp) + "::timestamptz," + param(&args, key[1]) + "::uuid)"
	}
	rows, err := many(ctx, s.DB, `SELECT jsonb_strip_nulls(to_jsonb(ch)) FROM (
		SELECT id,NULL::uuid AS case_id,title,updated_at FROM chat_sessions WHERE principal_id=$1
		UNION ALL
		SELECT c.id,c.id,c.title,max(t.created_at) FROM case_chat_turns t JOIN cases c ON c.id=t.case_id
		WHERE t.principal_id=$1 AND `+where+` GROUP BY c.id
	) ch`+after+` ORDER BY updated_at DESC,id DESC LIMIT 31`, args...)
	if err != nil {
		return nil, err
	}
	var next string
	if len(rows) > 30 {
		rows = rows[:30]
		last := rows[len(rows)-1]
		next = base64.RawURLEncoding.EncodeToString(JSON([]string{Str(last, "updated_at"), Str(last, "id")}))
	}
	return Data{"items": rows, "next_cursor": next}, nil
}

func (s *Service) Chat(ctx context.Context, a Actor, id string) (Data, error) {
	if !a.Has("developer") {
		return nil, Forbidden
	}
	if !validID(id) {
		return nil, NotFound
	}
	session, err := one(ctx, s.DB, `SELECT jsonb_build_object('title',title) FROM chat_sessions WHERE id=$1 AND principal_id=$2`, id, a.ID)
	if err != nil {
		return nil, err
	}
	return s.chatTurns(ctx, a, "", id, Str(session, "title"))
}

func (s *Service) AskChat(ctx context.Context, tx pgx.Tx, a Actor, id string, b Data) (Data, error) {
	if !a.Has("developer") {
		return nil, Forbidden
	}
	if id != "" {
		if !validID(id) {
			return nil, NotFound
		}
		tag, err := tx.Exec(ctx, `UPDATE chat_sessions SET updated_at=clock_timestamp() WHERE id=$1 AND principal_id=$2`, id, a.ID)
		if err != nil {
			return nil, err
		}
		if tag.RowsAffected() == 0 {
			return nil, NotFound
		}
	}
	return queueChatTurn(ctx, tx, a, "", id, b)
}
