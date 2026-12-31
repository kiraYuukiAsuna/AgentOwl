package service

import (
	"context"
	"time"
)

// newSession mints a binding-less session so tests can exercise Authenticate without
// driving the Lark OAuth flow. Production sessions are only created by LarkLoginFinish.
func (s *Service) newSession(ctx context.Context, id string) (Data, string, error) {
	ttls, e := s.readAuthTokenTTLs(ctx, s.DB)
	if e != nil {
		return nil, "", e
	}
	token, csrf := Token(), Token()
	_, e = s.DB.Exec(ctx, "INSERT INTO sessions(id_hash,principal_id,csrf,expires_at) VALUES($1,$2,$3,$4)", Hash([]byte(token)), id, csrf, time.Now().Add(ttls.Access))
	if e != nil {
		return nil, "", e
	}
	m, e := one(ctx, s.DB, "SELECT to_jsonb(p) FROM principals p WHERE id=$1", id)
	if e != nil {
		return nil, "", e
	}
	m["csrf_token"] = csrf
	return m, token, nil
}
