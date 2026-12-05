package integration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

type LarkOAuthToken struct {
	AccessToken      string
	ExpiresIn        int64
	RefreshToken     string
	RefreshExpiresIn int64
	Scope            string
}

type LarkIdentity struct {
	OpenID          string         `json:"open_id"`
	UnionID         string         `json:"union_id"`
	Name            string         `json:"name"`
	Email           string         `json:"email"`
	EnterpriseEmail string         `json:"enterprise_email"`
	TenantKey       string         `json:"tenant_key"`
	Token           LarkOAuthToken `json:"-"`
}

type larkOAuthTokenResponse struct {
	Code                  int    `json:"code"`
	Error                 string `json:"error"`
	AccessToken           string `json:"access_token"`
	ExpiresIn             int64  `json:"expires_in"`
	RefreshToken          string `json:"refresh_token"`
	RefreshTokenExpiresIn int64  `json:"refresh_token_expires_in"`
	RefreshExpiresIn      int64  `json:"refresh_expires_in"`
	Scope                 string `json:"scope"`
}

func parseLarkOAuthToken(body []byte) (LarkOAuthToken, bool) {
	var token larkOAuthTokenResponse
	if json.Unmarshal(body, &token) != nil || token.Code != 0 || token.Error != "" || token.AccessToken == "" {
		return LarkOAuthToken{}, false
	}
	refreshExpires := token.RefreshTokenExpiresIn
	if refreshExpires <= 0 {
		refreshExpires = token.RefreshExpiresIn
	}
	return LarkOAuthToken{
		AccessToken:      token.AccessToken,
		ExpiresIn:        token.ExpiresIn,
		RefreshToken:     token.RefreshToken,
		RefreshExpiresIn: refreshExpires,
		Scope:            token.Scope,
	}, true
}

// LoginIdentity exchanges the OAuth authorization code and fetches the user's Feishu identity.
func (l *LarkClient) LoginIdentity(ctx context.Context, code, redirectURI, verifier string) (LarkIdentity, error) {
	invalid := &APIError{Provider: "lark", Operation: "login", Code: "invalid_identity"}
	if code == "" || len(code) > 4096 || redirectURI == "" || verifier == "" {
		return LarkIdentity{}, ErrInvalidInput
	}
	body, _, err := l.client.request(ctx, http.MethodPost, "/open-apis/authen/v2/oauth/token", nil, nil, map[string]string{
		"grant_type": "authorization_code", "client_id": l.config.AppID, "client_secret": l.config.AppSecret,
		"code": code, "redirect_uri": redirectURI, "code_verifier": verifier,
	})
	if err != nil {
		return LarkIdentity{}, invalid
	}
	tok, ok := parseLarkOAuthToken(body)
	if !ok {
		return LarkIdentity{}, invalid
	}
	body, _, err = l.client.request(ctx, http.MethodGet, "/open-apis/authen/v1/user_info", nil, http.Header{"Authorization": {"Bearer " + tok.AccessToken}}, nil)
	if err != nil {
		return LarkIdentity{}, invalid
	}
	var result struct {
		Code *int         `json:"code"`
		Data LarkIdentity `json:"data"`
	}
	if json.Unmarshal(body, &result) != nil || result.Code == nil || *result.Code != 0 || result.Data.OpenID == "" || len(result.Data.OpenID) > 200 || len(result.Data.Name) > 800 {
		return LarkIdentity{}, invalid
	}
	result.Data.Token = tok
	return result.Data, nil
}

// RefreshUserToken rotates a Feishu/Lark OAuth refresh_token into a fresh access_token + refresh_token pair.
// Permanent OAuth rejections (HTTP 400/401/403 or non-zero OAuth error payload) wrap ErrOAuthTokenInvalid;
// transient network / 5xx / 429 failures do not, so callers preserve the existing refresh_token.
func (l *LarkClient) RefreshUserToken(ctx context.Context, refreshToken string) (LarkOAuthToken, error) {
	if refreshToken == "" || len(refreshToken) > 8192 {
		return LarkOAuthToken{}, ErrOAuthTokenInvalid
	}
	body, _, err := l.client.request(ctx, http.MethodPost, "/open-apis/authen/v2/oauth/token", nil, nil, map[string]string{
		"grant_type":    "refresh_token",
		"client_id":     l.config.AppID,
		"client_secret": l.config.AppSecret,
		"refresh_token": refreshToken,
	})
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode >= 400 && apiErr.StatusCode < 500 && apiErr.StatusCode != http.StatusTooManyRequests && apiErr.StatusCode != http.StatusRequestTimeout {
			return LarkOAuthToken{}, fmt.Errorf("%w: %v", ErrOAuthTokenInvalid, apiErr)
		}
		return LarkOAuthToken{}, err
	}
	tok, ok := parseLarkOAuthToken(body)
	if !ok {
		return LarkOAuthToken{}, ErrOAuthTokenInvalid
	}
	return tok, nil
}
