package service

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func gitBlobHash(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	_, _ = h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

func TestSupportCodeAgentAnswersFromBoundRepositoryAndEnforcesPolicyAndInvalidation(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()

	codeBody := []byte("package auth\n\n// LoginCommand runs `agentowl auth login --sso`.\nfunc LoginCommand() string {\n\treturn \"agentowl auth login --sso\"\n}\n")
	blobSHA := gitBlobHash(codeBody)
	commitSHA := strings.Repeat("c", 40)
	treeSHA := strings.Repeat("d", 40)
	var blobReads atomic.Int32

	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/owner/repo/git/ref/heads/main":
			_ = json.NewEncoder(w).Encode(Data{"ref": "refs/heads/main", "object": Data{"sha": commitSHA}})
		case "/repos/owner/repo/git/commits/" + commitSHA:
			_ = json.NewEncoder(w).Encode(Data{"sha": commitSHA, "tree": Data{"sha": treeSHA}})
		case "/repos/owner/repo/git/trees/" + treeSHA:
			_ = json.NewEncoder(w).Encode(Data{
				"sha":       treeSHA,
				"truncated": false,
				"tree": []Data{
					{"path": "internal/auth/login.go", "type": "blob", "mode": "100644", "sha": blobSHA, "size": len(codeBody)},
					{"path": "internal/auth/secret.go", "type": "blob", "mode": "100644", "sha": blobSHA, "size": len(codeBody)},
				},
			})
		case "/repos/owner/repo/git/blobs/" + blobSHA:
			blobReads.Add(1)
			_ = json.NewEncoder(w).Encode(Data{
				"sha":      blobSHA,
				"encoding": "base64",
				"size":     len(codeBody),
				"content":  base64.StdEncoding.EncodeToString(codeBody),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ghServer.Close()

	repo := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "repositories", "", Data{
			"name":        "Auth Repository",
			"owner":       "owner",
			"repo":        "repo",
			"base_branch": "main",
			"enabled":     true,
			"token":       "ghp_secret_repo_token_value",
			"config":      Data{"base_url": ghServer.URL},
		})
	})

	connector, _ := supportLarkFixture(t, s)
	channel := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "channels", "", Data{
			"name":          "Public Support Group",
			"connector_id":  connector,
			"external_id":   "oc_public_code",
			"visibility":    "public",
			"reply_mode":    "auto",
			"repository_id": Str(repo, "id"),
			"enabled":       true,
		})
	})

	// Repository cannot be deleted while referenced by a channel.
	if _, _, err := s.Mutate(ctx, a, ID(), ID(), func(tx pgx.Tx) (Data, int, error) {
		res, e := s.DeleteConfig(ctx, tx, a, "repositories", Str(repo, "id"), Data{"expected_version": Num(repo, "version")})
		return res, 200, e
	}); err == nil {
		t.Fatal("expected deleting channel-bound repository to fail")
	}

	// Mark channel as having observed a successful send so auto reply_send policy can fire.
	opID := ID()
	if _, err := s.DB.Exec(ctx, `INSERT INTO external_operations(id,kind,subject_id,dedupe_key,target,request,status) VALUES($1,'notify','seed',$2,$3,$4,'succeeded')`,
		opID, "seed:"+opID, JSON(Data{"channel_id": Str(channel, "id")}), JSON(Data{"channel_version": Num(channel, "version"), "connector_version": 1})); err != nil {
		t.Fatal(err)
	}
	mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "policies", "", Data{
			"name":        "Auto reply with code evidence",
			"kind":        "reply_send",
			"mode":        "auto",
			"enabled":     true,
			"max_tokens":  20000,
			"max_files":   10,
			"max_seconds": 300,
		})
	})

	var citeUnread atomic.Bool
	var modelTurn atomic.Int32
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		raw, _ := io.ReadAll(r.Body)
		var payload struct {
			Messages []struct {
				Role    string `json:"role"`
				Content any    `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(raw, &payload)

		if citeUnread.Load() {
			supportModelResponse(w, Data{
				"disposition":  "answer",
				"text":         "Fabricated citation without reading.",
				"citation_ids": []string{"code:internal/auth/secret.go"},
				"missing_info": []string{},
			})
			return
		}

		// Multi-turn Eino ReAct flow: search_files -> read_file -> final JSON answer.
		toolMsgs := 0
		for _, m := range payload.Messages {
			if m.Role == "tool" {
				toolMsgs++
			}
		}
		modelTurn.Add(1)
		switch toolMsgs {
		case 0:
			_ = json.NewEncoder(w).Encode(Data{
				"id": "turn-1", "model": "test",
				"choices": []any{Data{
					"index":         0,
					"finish_reason": "tool_calls",
					"message": Data{
						"role": "assistant",
						"tool_calls": []any{Data{
							"id":   "call_search",
							"type": "function",
							"function": Data{
								"name":      "search_files",
								"arguments": `{"query":"login"}`,
							},
						}},
					},
				}},
				"usage": Data{"prompt_tokens": 80, "completion_tokens": 20, "total_tokens": 100},
			})
		case 1:
			_ = json.NewEncoder(w).Encode(Data{
				"id": "turn-2", "model": "test",
				"choices": []any{Data{
					"index":         0,
					"finish_reason": "tool_calls",
					"message": Data{
						"role": "assistant",
						"tool_calls": []any{Data{
							"id":   "call_read",
							"type": "function",
							"function": Data{
								"name":      "read_file",
								"arguments": `{"path":"internal/auth/login.go","start_line":1,"end_line":20}`,
							},
						}},
					},
				}},
				"usage": Data{"prompt_tokens": 120, "completion_tokens": 30, "total_tokens": 150},
			})
		default:
			if !strings.Contains(string(raw), "agentowl auth login --sso") {
				t.Errorf("read_file output was not passed back to model: %s", string(raw))
			}
			supportModelResponse(w, Data{
				"disposition":  "answer",
				"text":         "Run `agentowl auth login --sso` to sign in.",
				"citation_ids": []string{"code:internal/auth/login.go"},
				"missing_info": []string{},
			})
		}
	}))
	defer modelServer.Close()

	saveModelSettingTest(t, s, a, Data{"expected_version": 0, "enabled": true, "base_url": modelServer.URL, "allow_http": true, "model_name": "test"})

	c := supportCase(t, s, a, Str(channel, "id"))
	if _, err := s.DB.Exec(ctx, "UPDATE cases SET reply_mode='auto' WHERE id=$1", Str(c, "id")); err != nil {
		t.Fatal(err)
	}
	replyID := supportReply(t, s, c)
	if err := s.ProcessSupportJob(ctx, "answer", Data{"reply_id": replyID, "automatic": true}); err != nil {
		t.Fatal(err)
	}
	if blobReads.Load() != 1 || modelTurn.Load() != 3 {
		t.Fatalf("unexpected tool/model turns: blobs=%d turns=%d", blobReads.Load(), modelTurn.Load())
	}

	replyRow, err := one(ctx, s.DB, "SELECT to_jsonb(r) FROM replies r WHERE id=$1", replyID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(Str(replyRow, "body"), "代码参考：owner/repo:internal/auth/login.go https://github.com/owner/repo/blob/"+commitSHA+"/internal/auth/login.go") {
		t.Fatalf("missing code reference in reply body: %s", Str(replyRow, "body"))
	}
	if n := supportCount(t, s, "SELECT count(*) FROM replies WHERE id=$1 AND jsonb_array_length(code_evidence)=1", replyID); n != 1 {
		t.Fatalf("expected 1 code_evidence entry, got %d", n)
	}
	ap, err := one(ctx, s.DB, "SELECT to_jsonb(ap) FROM approvals ap WHERE id=$1", Str(replyRow, "approval_id"))
	if err != nil {
		t.Fatal(err)
	}
	if Str(ap, "status") != "approved" {
		t.Fatalf("expected auto-approved reply_send from code evidence, got status=%s", Str(ap, "status"))
	}

	// Disabling the repository must invalidate approval execution for code-backed replies.
	mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "repositories", Str(repo, "id"), Data{"expected_version": Num(repo, "version"), "enabled": false})
	})
	if err := s.validateApproval(ctx, s.DB, ap, true); err == nil {
		t.Fatal("expected validateApproval to reject reply after bound repository was disabled")
	}

	// Re-enable repository via a GitHub connector fallback channel and verify unread file citations are rejected.
	repoEnabled := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "repositories", Str(repo, "id"), Data{"expected_version": Num(repo, "version") + 1, "enabled": true})
	})
	ghConnector := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "connectors", "", Data{
			"name":          "GitHub Issues Connector",
			"provider":      "github",
			"repository_id": Str(repoEnabled, "id"),
		})
	})
	ghChannel := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "channels", "", Data{
			"name":         "GitHub Issues Channel",
			"connector_id": Str(ghConnector, "id"),
			"external_id":  "owner/repo",
			"kind":         "issue",
			"visibility":   "public",
			"reply_mode":   "draft",
			"enabled":      true,
		})
	})
	citeUnread.Store(true)
	ghCase := supportCase(t, s, a, Str(ghChannel, "id"))
	badReply := supportReply(t, s, ghCase)
	if err := s.ProcessSupportJob(ctx, "answer", Data{"reply_id": badReply}); err == nil {
		t.Fatal("expected unread code citation to be rejected on initial attempt")
	}
	if _, err := s.DB.Exec(ctx, "DELETE FROM jobs WHERE status='pending'"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(ctx, "INSERT INTO jobs(id,kind,dedupe_key,payload,attempts) VALUES($1,'answer',$2,$3,99)", ID(), "answer:"+badReply, JSON(Data{"reply_id": badReply})); err != nil {
		t.Fatal(err)
	}
	if worked, err := s.WorkOnce(ctx); err != nil || !worked {
		t.Fatalf("expected final attempt via WorkOnce to escalate cleanly: worked=%v err=%v", worked, err)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM replies WHERE id=$1 AND status='failed'", badReply); n != 1 {
		t.Fatal("expected unread code citation to fail validation and escalate to human after retries")
	}
}

func TestSupportCodeAgentPullRequestAndDiffRetrieval(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()

	const commitSHA = "1111111111111111111111111111111111111111"
	const treeSHA = "2222222222222222222222222222222222222222"
	const blobSHA = "3333333333333333333333333333333333333333"
	now := time.Now().UTC().Truncate(time.Second)

	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/owner/repo/git/ref/heads/main":
			_ = json.NewEncoder(w).Encode(Data{"ref": "refs/heads/main", "object": Data{"sha": commitSHA, "type": "commit"}})
		case "/repos/owner/repo/git/commits/" + commitSHA:
			_ = json.NewEncoder(w).Encode(Data{"sha": commitSHA, "tree": Data{"sha": treeSHA}})
		case "/repos/owner/repo/git/trees/" + treeSHA:
			_ = json.NewEncoder(w).Encode(Data{"sha": treeSHA, "truncated": false, "tree": []Data{{"path": "README.md", "mode": "100644", "type": "blob", "size": 12, "sha": blobSHA}}})
		case "/repos/owner/repo/pulls":
			_ = json.NewEncoder(w).Encode([]Data{{
				"id": 9001, "number": 2919, "title": "feat(auth): OAuth DPoP-bound AccessToken", "body": "Bind UAT/TAT with local keysigner",
				"state": "closed", "merged": true, "merged_at": now, "html_url": "https://github.com/owner/repo/pull/2919",
				"user": Data{"id": 7, "login": "alice"}, "head": Data{"ref": "feat/dpop", "sha": "deadbeef2919"}, "base": Data{"ref": "main", "sha": commitSHA},
				"created_at": now.Add(-time.Hour), "updated_at": now,
			}})
		case "/repos/owner/repo/pulls/2919":
			_ = json.NewEncoder(w).Encode(Data{
				"id": 9001, "number": 2919, "title": "feat(auth): OAuth DPoP-bound AccessToken", "body": "Bind UAT/TAT with local keysigner",
				"state": "closed", "merged": true, "merged_at": now, "html_url": "https://github.com/owner/repo/pull/2919",
				"user": Data{"id": 7, "login": "alice"}, "head": Data{"ref": "feat/dpop", "sha": "deadbeef2919"}, "base": Data{"ref": "main", "sha": commitSHA},
				"created_at": now.Add(-time.Hour), "updated_at": now,
			})
		case "/repos/owner/repo/pulls/2919/files":
			_ = json.NewEncoder(w).Encode([]Data{{
				"sha": "f1", "filename": "internal/auth/dpop.go", "status": "added", "additions": 32, "deletions": 0,
				"patch": "@@ -0,0 +1,4 @@\n+package auth\n+// VerifyDPoPClockSkew handles clock skew fallback",
			}})
		default:
			t.Errorf("unexpected GitHub request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer ghServer.Close()

	repo := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "repositories", "", Data{
			"name": "cli", "owner": "owner", "repo": "repo", "base_branch": "main", "enabled": true,
			"token": "ghp_secret_for_pr_test", "config": Data{"base_url": ghServer.URL},
		})
	})
	larkConnectorID, _ := supportLarkFixture(t, s)
	channel := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "channels", "", Data{
			"name": "Lark Group", "connector_id": larkConnectorID, "external_id": "oc_pr_qa",
			"repository_id": Str(repo, "id"), "visibility": "internal", "reply_mode": "draft", "enabled": true,
		})
	})

	var turn atomic.Int32
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch turn.Add(1) {
		case 1:
			_ = json.NewEncoder(w).Encode(Data{
				"choices": []any{Data{"finish_reason": "tool_calls", "message": Data{"role": "assistant", "tool_calls": []any{Data{
					"id": "call_list_prs", "type": "function",
					"function": Data{"name": "list_pull_requests", "arguments": `{"state":"all","query":"dpop"}`},
				}}}}},
				"usage": Data{"prompt_tokens": 80, "completion_tokens": 20, "total_tokens": 100},
			})
		case 2:
			if !strings.Contains(string(raw), "#2919 [merged]") {
				t.Errorf("expected #2919 in list_pull_requests output, got %s", string(raw))
			}
			_ = json.NewEncoder(w).Encode(Data{
				"choices": []any{Data{"finish_reason": "tool_calls", "message": Data{"role": "assistant", "tool_calls": []any{Data{
					"id": "call_pr_diff", "type": "function",
					"function": Data{"name": "read_pull_request_diff", "arguments": `{"number":2919,"path":"internal/auth"}`},
				}}}}},
				"usage": Data{"prompt_tokens": 100, "completion_tokens": 25, "total_tokens": 125},
			})
		default:
			if !strings.Contains(string(raw), "VerifyDPoPClockSkew") {
				t.Errorf("expected PR diff content in tool output, got %s", string(raw))
			}
			supportModelResponse(w, Data{
				"disposition":  "answer",
				"text":         "PR #2919 已合并，在 `internal/auth/dpop.go` 中实现了 DPoP 签名与时钟偏差处理。",
				"citation_ids": []string{"pr:2919"},
				"missing_info": []string{},
			})
		}
	}))
	defer modelServer.Close()
	saveModelSettingTest(t, s, a, Data{"expected_version": 0, "enabled": true, "base_url": modelServer.URL, "allow_http": true, "model_name": "test"})

	c := supportCase(t, s, a, Str(channel, "id"))
	replyID := supportReply(t, s, c)
	if err := s.ProcessSupportJob(ctx, "answer", Data{"reply_id": replyID}); err != nil {
		t.Fatal(err)
	}
	replyRow, err := one(ctx, s.DB, "SELECT to_jsonb(r) FROM replies r WHERE id=$1", replyID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(Str(replyRow, "body"), "owner/repo#2919 feat(auth): OAuth DPoP-bound AccessToken https://github.com/owner/repo/pull/2919") {
		t.Fatalf("missing PR reference link in reply body: %s", Str(replyRow, "body"))
	}
	if n := supportCount(t, s, "SELECT count(*) FROM replies WHERE id=$1 AND code_evidence->0->>'kind'='pull_request' AND (code_evidence->0->>'pr_number')::int=2919", replyID); n != 1 {
		t.Fatal("expected PR evidence metadata persisted on reply")
	}
}
