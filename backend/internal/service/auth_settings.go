package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	defaultAccessTokenTTLMinutes  int64 = 7 * 24 * 60
	defaultRefreshTokenTTLMinutes int64 = 30 * 24 * 60
	minAuthTokenTTLMinutes        int64 = 5
	maxAccessTokenTTLMinutes      int64 = 90 * 24 * 60
	maxRefreshTokenTTLMinutes     int64 = 180 * 24 * 60
)

type authTokenTTLs struct {
	Access  time.Duration
	Refresh time.Duration
}

func defaultAuthSettings() Data {
	return Data{
		"access_token_ttl_minutes":  defaultAccessTokenTTLMinutes,
		"refresh_token_ttl_minutes": defaultRefreshTokenTTLMinutes,
		"version":                   int64(0),
		"updated_at":                nil,
		"updated_by":                nil,
	}
}

func authTokenTTLsFromData(data Data) authTokenTTLs {
	accessMin := defaultAccessTokenTTLMinutes
	if n, ok := settingInteger(data["access_token_ttl_minutes"]); ok && n >= minAuthTokenTTLMinutes && n <= maxAccessTokenTTLMinutes {
		accessMin = n
	}
	refreshMin := defaultRefreshTokenTTLMinutes
	if n, ok := settingInteger(data["refresh_token_ttl_minutes"]); ok && n >= minAuthTokenTTLMinutes && n <= maxRefreshTokenTTLMinutes {
		refreshMin = n
	}
	if refreshMin < accessMin {
		refreshMin = accessMin
	}
	return authTokenTTLs{
		Access:  time.Duration(accessMin) * time.Minute,
		Refresh: time.Duration(refreshMin) * time.Minute,
	}
}

func readAuthSettings(ctx context.Context, q DB) (Data, error) {
	var raw []byte
	var version int64
	var updated time.Time
	var actor *string
	err := q.QueryRow(ctx, "SELECT data,version,updated_at,updated_by::text FROM system_settings WHERE name='auth'").Scan(&raw, &version, &updated, &actor)
	if errors.Is(err, pgx.ErrNoRows) {
		return defaultAuthSettings(), nil
	}
	if err != nil {
		return nil, err
	}
	stored := Data{}
	if err = json.Unmarshal(raw, &stored); err != nil {
		return nil, err
	}
	m := defaultAuthSettings()
	for _, key := range []string{"access_token_ttl_minutes", "refresh_token_ttl_minutes"} {
		if value, ok := stored[key]; ok {
			m[key] = value
		}
	}
	m["version"], m["updated_at"], m["updated_by"] = version, updated, actor
	return m, nil
}

func (s *Service) readAuthTokenTTLs(ctx context.Context, q DB) (authTokenTTLs, error) {
	m, err := readAuthSettings(ctx, q)
	if err != nil {
		return authTokenTTLs{}, err
	}
	return authTokenTTLsFromData(m), nil
}

func (s *Service) GetAuthSettings(ctx context.Context, a Actor) (Data, error) {
	if a.ID == "" {
		return nil, Forbidden
	}
	return readAuthSettings(ctx, s.DB)
}

func validateAuthSettings(data Data) error {
	access, ok := settingInteger(data["access_token_ttl_minutes"])
	if !ok || access < minAuthTokenTTLMinutes || access > maxAccessTokenTTLMinutes {
		return Fail(422, "validation", "Access Token 有效期必须为 5 到 129600 分钟（90 天）之间的整数")
	}
	refresh, ok := settingInteger(data["refresh_token_ttl_minutes"])
	if !ok || refresh < minAuthTokenTTLMinutes || refresh > maxRefreshTokenTTLMinutes {
		return Fail(422, "validation", "Refresh Token 有效期必须为 5 到 259200 分钟（180 天）之间的整数")
	}
	if refresh < access {
		return Fail(422, "validation", "Refresh Token 有效期不能小于 Access Token 有效期")
	}
	return nil
}

func (s *Service) SaveAuthSettings(ctx context.Context, tx pgx.Tx, a Actor, b Data) (Data, error) {
	if !a.Has("admin") {
		return nil, Forbidden
	}
	expected, ok := settingInteger(b["expected_version"])
	if !ok {
		return nil, Fail(422, "validation", "请提供配置版本后重试")
	}
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('system_settings:auth',0))"); err != nil {
		return nil, err
	}
	old, err := readAuthSettings(ctx, tx)
	if err != nil {
		return nil, err
	}
	if Num(old, "version") != expected {
		return nil, Conflict
	}
	data := Data{
		"access_token_ttl_minutes":  Num(old, "access_token_ttl_minutes"),
		"refresh_token_ttl_minutes": Num(old, "refresh_token_ttl_minutes"),
	}
	for key, value := range b {
		switch key {
		case "expected_version":
		case "access_token_ttl_minutes", "refresh_token_ttl_minutes":
			n, ok := settingInteger(value)
			if !ok {
				return nil, Fail(422, "validation", "有效期必须为整数分钟")
			}
			data[key] = n
		default:
			return nil, Fail(422, "validation", "包含不支持的认证配置字段")
		}
	}
	if err = validateAuthSettings(data); err != nil {
		return nil, err
	}
	if _, err = tx.Exec(ctx, "INSERT INTO system_settings(name,data,updated_by) VALUES('auth',$1,$2) ON CONFLICT(name) DO UPDATE SET data=EXCLUDED.data,version=system_settings.version+1,updated_at=now(),updated_by=EXCLUDED.updated_by", JSON(data), a.ID); err != nil {
		return nil, err
	}
	result, err := readAuthSettings(ctx, tx)
	if err != nil {
		return nil, err
	}
	if err = audit(ctx, tx, a, "save", "system_settings", "auth", string(JSON(Data{"settings": data, "version": result["version"]}))); err != nil {
		return nil, err
	}
	return result, nil
}
