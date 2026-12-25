package service

import (
	"context"
	"strings"
	"time"

	"agentowl/backend/internal/integration"
	"github.com/jackc/pgx/v5"
)

func (s *Service) ensureLarkBotOpenID(ctx context.Context, connectorID string, cli *integration.LarkClient) string {
	if connectorID == "" || cli == nil {
		return ""
	}
	co, _, err := s.config(ctx, s.DB, connectorID, "connectors")
	if err != nil || connectorDisabled(co) {
		return ""
	}
	if existing := Str(co, "bot_open_id"); existing != "" {
		return existing
	}
	botCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	info, err := cli.BotInfo(botCtx)
	if err != nil || info.OpenID == "" {
		return ""
	}
	_, _ = s.DB.Exec(ctx, `UPDATE configs SET data=jsonb_set(data,'{bot_open_id}',to_jsonb($2::text)),updated_at=now() WHERE id=$1 AND kind='connectors' AND COALESCE(data->>'bot_open_id','')=''`, connectorID, info.OpenID)
	return info.OpenID
}

func (s *Service) discoverJoinedLarkGroups(ctx context.Context, connectorID string, cli *integration.LarkClient) {
	if connectorID == "" || cli == nil {
		return
	}
	co, _, err := s.config(ctx, s.DB, connectorID, "connectors")
	if err != nil || connectorDisabled(co) || !Bool(co, "auto_join_groups") {
		return
	}
	listCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	chats, _ := cli.JoinedChats(listCtx)
	cancel()
	if len(chats) == 0 {
		return
	}
	_ = s.transaction(ctx, func(tx pgx.Tx) error {
		if err := lockExecutionSettings(ctx, tx); err != nil {
			return err
		}
		raw, err := locked(ctx, tx, "configs", connectorID)
		if err != nil {
			return err
		}
		current := configPublic(raw)
		if connectorDisabled(current) || !Bool(current, "auto_join_groups") {
			return nil
		}
		for _, chat := range chats {
			if _, _, err := s.ensureAutoJoinedLarkChannel(ctx, tx, current, chat.ChatID, chat.Name, true); err != nil && err != NotFound {
				return err
			}
		}
		return nil
	})
}

func (s *Service) ensureAutoJoinedLarkChannel(ctx context.Context, tx pgx.Tx, connector Data, chatID, chatName string, reenableRemoved bool) (Data, bool, error) {
	chatID = strings.TrimSpace(chatID)
	chatName = strings.TrimSpace(chatName)
	connectorID := Str(connector, "id")
	if chatID == "" || connectorID == "" {
		return nil, false, NotFound
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "auto_channel:"+connectorID+":"+chatID); err != nil {
		return nil, false, err
	}
	rows, err := many(ctx, tx, `SELECT to_jsonb(c) FROM configs c WHERE kind='channels' AND data->>'connector_id'=$1 AND data->>'external_id'=$2 ORDER BY (data->>'enabled'='true') DESC,id FOR UPDATE`, connectorID, chatID)
	if err != nil {
		return nil, false, err
	}
	actorID := "system:connector:" + connectorID
	if len(rows) > 0 {
		row := rows[0]
		existing := configPublic(row)
		id := Str(existing, "id")
		if Bool(existing, "enabled") {
			if chatName != "" && Str(existing, "name") == "飞书群 "+chatID && chatName != Str(existing, "name") {
				bounded := boundedText(chatName, 200)
				if _, err := tx.Exec(ctx, `UPDATE configs SET name=$2,data=jsonb_set(data,'{name}',to_jsonb($2::text)),updated_at=now() WHERE id=$1`, id, bounded); err != nil {
					return nil, false, err
				}
				existing["name"] = bounded
			}
			return existing, false, nil
		}
		if !reenableRemoved || !Bool(existing, "auto_joined") || !Bool(existing, "bot_removed") {
			return nil, false, NotFound
		}
		updated := Object(row, "data")
		updated["lark_cli_enabled"] = cliEnabled(updated)
		updated["enabled"] = true
		delete(updated, "bot_removed")
		if chatName != "" {
			updated["name"] = boundedText(chatName, 200)
		}
		version := Num(row, "version") + 1
		if _, err := tx.Exec(ctx, "UPDATE configs SET name=$2,data=$3,version=$4,updated_at=now() WHERE id=$1", id, Str(updated, "name"), JSON(updated), version); err != nil {
			return nil, false, err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO config_versions(config_id,version,data,actor_id) VALUES($1,$2,$3,$4)", id, version, JSON(updated), actorID); err != nil {
			return nil, false, err
		}
		if err := audit(ctx, tx, Actor{ID: actorID}, "auto_rejoin_channel", "channels", id, Str(updated, "name")); err != nil {
			return nil, false, err
		}
		reloaded, err := one(ctx, tx, "SELECT to_jsonb(c) FROM configs c WHERE id=$1", id)
		if err != nil {
			return nil, false, err
		}
		return configPublic(reloaded), true, nil
	}
	id := ID()
	name := boundedText(chatName, 200)
	if name == "" {
		name = boundedText("飞书群 "+chatID, 200)
	}
	data := Data{
		"name":                  name,
		"connector_id":          connectorID,
		"external_id":           chatID,
		"kind":                  "chat",
		"reply_mode":            "mentions",
		"visibility":            "internal",
		"enabled":               true,
		"auto_joined":           true,
		"lark_cli_enabled":      true,
		"poll_interval_minutes": 0,
	}
	if repoID := s.defaultSingleEnabledRepositoryID(ctx, tx); repoID != "" {
		data["repository_id"] = repoID
	}
	if _, err := tx.Exec(ctx, "INSERT INTO configs(id,kind,name,data,secrets) VALUES($1,'channels',$2,$3,'')", id, name, JSON(data)); err != nil {
		return nil, false, err
	}
	if _, err := tx.Exec(ctx, "INSERT INTO config_versions(config_id,version,data,actor_id) VALUES($1,1,$2,$3)", id, JSON(data), actorID); err != nil {
		return nil, false, err
	}
	if err := audit(ctx, tx, Actor{ID: actorID}, "auto_join_channel", "channels", id, name); err != nil {
		return nil, false, err
	}
	reloaded, err := one(ctx, tx, "SELECT to_jsonb(c) FROM configs c WHERE id=$1", id)
	if err != nil {
		return nil, false, err
	}
	return configPublic(reloaded), true, nil
}

func (s *Service) refreshLarkChannelName(ctx context.Context, channelID, chatID string, cli *integration.LarkClient) {
	if channelID == "" || chatID == "" || cli == nil {
		return
	}
	infoCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	info, err := cli.ChatInfo(infoCtx, chatID)
	cancel()
	if err != nil || strings.TrimSpace(info.Name) == "" {
		return
	}
	name := boundedText(strings.TrimSpace(info.Name), 200)
	_, _ = s.DB.Exec(ctx, `UPDATE configs SET name=$2,data=jsonb_set(data,'{name}',to_jsonb($2::text)),updated_at=now() WHERE id=$1 AND kind='channels' AND name=$3`, channelID, name, "飞书群 "+chatID)
}

func (s *Service) disableAutoJoinedLarkChannel(ctx context.Context, tx pgx.Tx, connectorID, chatID string) error {
	chatID = strings.TrimSpace(chatID)
	if chatID == "" || connectorID == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1,0))", "auto_channel:"+connectorID+":"+chatID); err != nil {
		return err
	}
	rows, err := many(ctx, tx, `SELECT to_jsonb(c) FROM configs c WHERE kind='channels' AND data->>'connector_id'=$1 AND data->>'external_id'=$2 AND data->>'enabled'='true' AND data->>'auto_joined'='true' FOR UPDATE`, connectorID, chatID)
	if err != nil {
		return err
	}
	actorID := "system:connector:" + connectorID
	for _, row := range rows {
		id := Str(row, "id")
		updated := Object(row, "data")
		updated["lark_cli_enabled"] = cliEnabled(updated)
		updated["enabled"] = false
		updated["bot_removed"] = true
		version := Num(row, "version") + 1
		if _, err := tx.Exec(ctx, "UPDATE configs SET data=$2,version=$3,updated_at=now() WHERE id=$1", id, JSON(updated), version); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "INSERT INTO config_versions(config_id,version,data,actor_id) VALUES($1,$2,$3,$4)", id, version, JSON(updated), actorID); err != nil {
			return err
		}
		if err := audit(ctx, tx, Actor{ID: actorID}, "auto_leave_channel", "channels", id, Str(updated, "name")); err != nil {
			return err
		}
		if err := s.revalidateTaskAuthorities(ctx, tx, id); err != nil {
			return err
		}
	}
	return nil
}
