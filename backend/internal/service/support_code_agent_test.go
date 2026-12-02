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
