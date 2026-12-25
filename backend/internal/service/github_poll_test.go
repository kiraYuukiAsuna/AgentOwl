package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func TestGitHubPollIntervalValidation(t *testing.T) {
	for _, tc := range []struct {
		value any
		valid bool
	}{{nil, true}, {0, true}, {1, true}, {1440, true}, {-1, false}, {1441, false}, {1.5, false}, {"5", false}, {true, false}} {
		_, err := channelPollInterval(Data{"poll_interval_minutes": tc.value})
		if (err == nil) != tc.valid {
			t.Errorf("value %v: %v", tc.value, err)
		}
	}
}

func TestGitHubPollSchedulingAndConfiguration(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()
	connector := supportConfig(t, s, "connectors", Data{"provider": "github", "owner": "owner", "repo": "repo"}, nil)
	channel := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "channels", "", Data{"name": "poll", "connector_id": connector, "external_id": "owner/repo", "enabled": true, "poll_interval_minutes": 5, "poll_cursor": "forged"})
	})
	id := Str(channel, "id")
	if Num(channel, "poll_interval_minutes") != 5 || Str(channel, "poll_cursor") == "" || Str(channel, "poll_cursor") == "forged" {
		t.Fatalf("invalid initial poll state: %v", channel)
	}
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); errs <- s.scheduleGitHubPolls(ctx) }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if n := supportCount(t, s, "SELECT count(*) FROM jobs WHERE kind='poll_github' AND payload->>'channel_id'=$1 AND status='pending'", id); n != 1 {
		t.Fatalf("scheduled %d jobs", n)
	}
	cursor := Str(channel, "poll_cursor")
	updated := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "channels", id, Data{"expected_version": Num(channel, "version"), "poll_interval_minutes": 7, "poll_cursor": "forged-again"})
	})
	if Str(updated, "poll_cursor") != cursor {
		t.Fatal("editing interval changed cursor or allowed a forged cursor")
	}
	if err := s.pollGitHubChannel(ctx, Data{"channel_id": id, "version": Num(channel, "version")}); err != nil {
		t.Fatal("stale scheduled job did not stop", err)
	}
	disabled := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "channels", id, Data{"expected_version": Num(updated, "version"), "poll_interval_minutes": 0})
	})
	if Num(disabled, "poll_interval_minutes") != 0 {
		t.Fatal("polling not disabled")
	}
}

func TestGitHubPollIncrementalAndFailure(t *testing.T) {
	s, _ := testService(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	started := now.Add(-30 * time.Minute)
	cursor := now.Add(-10 * time.Minute)
	var fail atomic.Bool
	var issueSince, commentSince atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != "GET" {
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(405)
			return
		}
		switch r.URL.Path {
		case "/repos/owner/repo/issues":
			issueSince.Store(r.URL.Query().Get("since"))
			_ = json.NewEncoder(w).Encode([]Data{
				{"id": 11, "number": 1, "title": "old issue", "body": "old body", "user": Data{"id": 101, "type": "User"}, "created_at": now.Add(-time.Hour), "updated_at": now.Add(-time.Minute)},
				{"id": 12, "number": 2, "title": "new issue", "body": "new body", "user": Data{"id": 102, "type": "User"}, "created_at": now.Add(-2 * time.Minute), "updated_at": now.Add(-2 * time.Minute)},
				{"id": 13, "number": 3, "title": "PR", "user": Data{"id": 103, "type": "User"}, "created_at": now.Add(-time.Minute), "updated_at": now.Add(-time.Minute), "pull_request": Data{"html_url": "https://example.test/pull/3"}},
			})
		case "/repos/owner/repo/issues/1/comments":
			commentSince.Store(r.URL.Query().Get("since"))
			if fail.Load() {
				w.WriteHeader(500)
				return
			}
			_ = json.NewEncoder(w).Encode([]Data{
				{"id": 21, "body": "old comment", "user": Data{"id": 101, "type": "User"}, "created_at": now.Add(-time.Hour), "updated_at": now.Add(-time.Hour)},
				{"id": 22, "body": "new comment", "user": Data{"id": 101, "type": "User"}, "created_at": now.Add(-time.Minute), "updated_at": now.Add(-time.Minute)},
			})
		case "/repos/owner/repo/issues/2/comments":
			_ = json.NewEncoder(w).Encode([]Data{})
		default:
			t.Errorf("unexpected URL %s", r.URL.String())
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	connector := supportConfig(t, s, "connectors", Data{"provider": "github", "owner": "owner", "repo": "repo", "base_url": server.URL, "sender_id": "102"}, nil)
	channel := supportConfig(t, s, "channels", Data{"connector_id": connector, "external_id": "owner/repo", "enabled": true, "reply_mode": "auto", "poll_interval_minutes": 5, "poll_started_at": started.Format(time.RFC3339Nano), "poll_cursor": cursor.Format(time.RFC3339Nano), "poll_repository": "owner/repo"}, nil)
	p := Data{"channel_id": channel, "version": 1}
	if err := s.pollGitHubChannel(ctx, p); err != nil {
		t.Fatal(err)
	}
	if got := issueSince.Load(); got != cursor.Add(-5*time.Minute).Format(time.RFC3339) {
		t.Fatalf("wrong issue since %v", got)
	}
	if got := commentSince.Load(); got != cursor.Add(-5*time.Minute).Format(time.RFC3339) {
		t.Fatalf("wrong comment since %v", got)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM ingest_events WHERE connector_id=$1", connector); n != 2 {
		t.Fatalf("expected new issue and new comment, got %d", n)
	}
	events, err := many(ctx, s.DB, "SELECT to_jsonb(i) FROM ingest_events i WHERE connector_id=$1 ORDER BY created_at,id", connector)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range events {
		if err = s.consumeSupportEvent(ctx, Str(ev, "id")); err != nil {
			t.Fatal(err)
		}
	}
	if n := supportCount(t, s, "SELECT count(*) FROM source_messages WHERE connector_id=$1 AND external_id IN ('issue:12','comment:22')", connector); n != 2 {
		t.Fatalf("live events not ingested (including sender's own issue): %d", n)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM cases WHERE reply_mode='auto' AND environment->>'historical'='false'"); n != 2 {
		t.Fatalf("poll events were not treated as live: %d", n)
	}
	if err = s.pollGitHubChannel(ctx, p); err != nil {
		t.Fatal(err)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM ingest_events WHERE connector_id=$1", connector); n != 2 {
		t.Fatalf("overlap duplicated events: %d", n)
	}
	var before string
	if err = s.DB.QueryRow(ctx, "SELECT data->>'poll_cursor' FROM configs WHERE id=$1", channel).Scan(&before); err != nil {
		t.Fatal(err)
	}
	fail.Store(true)
	if err = s.pollGitHubChannel(ctx, p); err == nil {
		t.Fatal("upstream failure was ignored")
	}
	var after string
	if err = s.DB.QueryRow(ctx, "SELECT data->>'poll_cursor' FROM configs WHERE id=$1", channel).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("failed poll advanced cursor")
	}
}

func TestGitHubPollDiscardsResultsAfterChannelChange(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()
	started := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	requested := make(chan struct{})
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/owner/repo/issues" {
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
			return
		}
		close(requested)
		<-release
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer server.Close()
	connector := supportConfig(t, s, "connectors", Data{"provider": "github", "owner": "owner", "repo": "repo", "base_url": server.URL}, nil)
	channel := supportConfig(t, s, "channels", Data{"name": "original", "connector_id": connector, "external_id": "owner/repo", "enabled": true, "reply_mode": "draft", "poll_interval_minutes": 5, "poll_started_at": started.Format(time.RFC3339), "poll_cursor": started.Format(time.RFC3339), "poll_repository": "owner/repo"}, nil)
	done := make(chan error, 1)
	go func() { done <- s.pollGitHubChannel(ctx, Data{"channel_id": channel, "version": 1}) }()
	<-requested
	mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "channels", channel, Data{"expected_version": 1, "name": "changed", "poll_interval_minutes": 0})
	})
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	var cursor string
	if err := s.DB.QueryRow(ctx, "SELECT data->>'poll_cursor' FROM configs WHERE id=$1", channel).Scan(&cursor); err != nil {
		t.Fatal(err)
	}
	if cursor != started.Format(time.RFC3339) {
		t.Fatal("disabled channel advanced an old poll")
	}
	if n := supportCount(t, s, "SELECT count(*) FROM ingest_events WHERE connector_id=$1", connector); n != 0 {
		t.Fatal("stale poll persisted events")
	}
}

func TestGitHubPollRejectsChangedRepository(t *testing.T) {
	s, _ := testService(t)
	ctx := context.Background()
	started := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
	connector := supportConfig(t, s, "connectors", Data{"provider": "github", "owner": "other", "repo": "repo"}, nil)
	channel := supportConfig(t, s, "channels", Data{"connector_id": connector, "external_id": "issue:1", "enabled": true, "poll_interval_minutes": 5, "poll_started_at": started, "poll_cursor": started, "poll_repository": "owner/repo"}, nil)
	err := s.pollGitHubChannel(ctx, Data{"channel_id": channel, "version": 1})
	var fault *Error
	if !errors.As(err, &fault) || fault.Code != "poll_repository_changed" {
		t.Fatalf("repository change not detected: %v", err)
	}
}

func TestGitHubModuleFilterAndPRSummaryNotification(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	started := now.Add(-15 * time.Minute)
	cursor := now.Add(-5 * time.Minute)
	var sheetCommentsCalled atomic.Bool

	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/owner/repo/issues":
			_ = json.NewEncoder(w).Encode([]Data{
				{"id": 100, "number": 10, "title": "sheets export bug", "body": "csv broken", "user": Data{"id": 1, "type": "User"}, "created_at": now.Add(-2 * time.Minute), "updated_at": now.Add(-2 * time.Minute)},
				{"id": 101, "number": 11, "title": "dpop token refresh fails", "body": "401 on refresh", "user": Data{"id": 2, "type": "User"}, "created_at": now.Add(-2 * time.Minute), "updated_at": now.Add(-2 * time.Minute)},
				{"id": 200, "number": 20, "title": "feat(sheets): formula", "body": "sheets only", "user": Data{"id": 3, "type": "User"}, "created_at": now.Add(-2 * time.Minute), "updated_at": now.Add(-2 * time.Minute), "pull_request": Data{"html_url": "https://github.com/owner/repo/pull/20"}},
				{"id": 201, "number": 21, "title": "feat(auth): DPoP signer", "body": "bind UAT with keypair", "user": Data{"id": 4, "type": "User"}, "created_at": now.Add(-2 * time.Minute), "updated_at": now.Add(-2 * time.Minute), "pull_request": Data{"html_url": "https://github.com/owner/repo/pull/21"}},
				{"id": 202, "number": 22, "title": "docs(auth): typo", "body": "readme typo", "user": Data{"id": 5, "type": "User"}, "created_at": now.Add(-2 * time.Minute), "updated_at": now.Add(-2 * time.Minute), "pull_request": Data{"html_url": "https://github.com/owner/repo/pull/22"}},
			})
		case "/repos/owner/repo/issues/10/comments":
			sheetCommentsCalled.Store(true)
			_ = json.NewEncoder(w).Encode([]Data{})
		case "/repos/owner/repo/issues/11/comments":
			_ = json.NewEncoder(w).Encode([]Data{})
		case "/repos/owner/repo/pulls/20":
			_ = json.NewEncoder(w).Encode(Data{"id": 200, "number": 20, "title": "feat(sheets): formula", "body": "sheets", "state": "open", "html_url": "https://github.com/owner/repo/pull/20", "user": Data{"id": 3, "login": "bob"}, "head": Data{"ref": "feat/sheets", "sha": "sha20"}, "base": Data{"ref": "main"}, "created_at": now.Add(-2 * time.Minute), "updated_at": now.Add(-2 * time.Minute)})
		case "/repos/owner/repo/pulls/20/files":
			_ = json.NewEncoder(w).Encode([]Data{{"filename": "internal/sheets/formula.go", "status": "modified", "additions": 10, "deletions": 2}})
		case "/repos/owner/repo/pulls/21":
			_ = json.NewEncoder(w).Encode(Data{"id": 201, "number": 21, "title": "feat(auth): DPoP signer", "body": "bind UAT with keypair " + sampleLogID, "state": "open", "html_url": "https://github.com/owner/repo/pull/21", "user": Data{"id": 4, "login": "alice"}, "head": Data{"ref": "feat/dpop", "sha": "sha21"}, "base": Data{"ref": "main"}, "created_at": now.Add(-2 * time.Minute), "updated_at": now.Add(-2 * time.Minute)})
		case "/repos/owner/repo/pulls/21/files":
			_ = json.NewEncoder(w).Encode([]Data{{"sha": "53f533d32f628f5eab84b64a735eb0e044c80532", "filename": "internal/auth/dpop.go", "status": "added", "additions": 45, "deletions": 0, "patch": "@@ -0,0 +1,5 @@\n+package auth\n+func SignDPoP() {}"}})
		case "/repos/owner/repo/git/blobs/53f533d32f628f5eab84b64a735eb0e044c80532":
			_ = json.NewEncoder(w).Encode(Data{"sha": "53f533d32f628f5eab84b64a735eb0e044c80532", "encoding": "base64", "size": 39, "content": "cGFja2FnZSBhdXRoCi8vIERQb1AgZnVsbCBmaWxlIGNvbnRleHQK"})
		case "/repos/owner/repo/pulls/22":
			_ = json.NewEncoder(w).Encode(Data{"id": 202, "number": 22, "title": "docs: formatting", "body": "whitespace", "state": "open", "html_url": "https://github.com/owner/repo/pull/22", "user": Data{"id": 5, "login": "carol"}, "head": Data{"ref": "chore/fmt", "sha": "sha22"}, "base": Data{"ref": "main"}, "created_at": now.Add(-2 * time.Minute), "updated_at": now.Add(-2 * time.Minute)})
		case "/repos/owner/repo/pulls/22/files":
			_ = json.NewEncoder(w).Encode([]Data{{"filename": "internal/auth/README.md", "status": "modified", "additions": 1, "deletions": 1, "patch": "@@ -1 +1 @@\n-a\n+b"}})
		default:
			t.Errorf("unexpected GitHub path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer ghServer.Close()

	var sawConfiguredScope atomic.Bool
	var sawPRKnowledgeAndRepo atomic.Bool
	var lastKnowledgeID string
	modelServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := json.Marshal(Data{})
		var req Data
		_ = json.NewDecoder(r.Body).Decode(&req)
		raw, _ = json.Marshal(req)
		text := string(raw)
		if strings.Contains(text, "citation_ids") && lastKnowledgeID != "" {
			supportModelResponse(w, Data{
				"disposition":  "answer",
				"text":         "根据 DPoP 方案文档与源码分析，刷新 401 系服务端时钟偏移未同步所致，升级 v2 存储后可自动校准。",
				"citation_ids": []string{lastKnowledgeID},
				"missing_info": []string{},
			})
			return
		}
		if strings.Contains(text, "support_classification") {
			if strings.Contains(text, "仅关注授权认证核心逻辑") {
				sawConfiguredScope.Store(true)
			}
			supportModelResponse(w, Data{
				"support_relevance": "in_scope",
				"type":              "bug",
				"module":            "auth",
				"title":             "DPoP 刷新令牌返回 401",
				"reason":            "DPoP 刷新令牌报错属于授权认证模块",
				"missing_info":      []string{},
				"needs_human":       false,
			})
			return
		}
		if strings.Contains(text, "SignDPoP") {
			if strings.Contains(text, "argos_diagnosis") {
				t.Error("PR summary unexpectedly received a log lookup")
			}
			if strings.Contains(text, "DPoP 令牌绑定技术方案") && strings.Contains(text, "DPoP full file context") {
				sawPRKnowledgeAndRepo.Store(true)
			}
			supportModelResponse(w, Data{
				"in_scope":   true,
				"module":     "auth",
				"summary":    "新增本地密钥签发 DPoP Proof 能力以保护 UAT。",
				"highlights": []string{"新增 internal/auth/dpop.go 签名实现"},
			})
			return
		}
		supportModelResponse(w, Data{
			"in_scope":   false,
			"module":     "docs",
			"summary":    "纯格式调整，不涉及核心授权逻辑",
			"highlights": []string{},
		})
	}))
	defer modelServer.Close()
	saveModelSettingTest(t, s, a, Data{"expected_version": 0, "enabled": true, "base_url": modelServer.URL, "allow_http": true, "model_name": "test"})

	larkCo := supportConfig(t, s, "connectors", Data{"provider": "feishu", "app_id": "cli_test"}, Data{"app_secret": "secret"})
	notifyCh := supportConfig(t, s, "channels", Data{"name": "Auth 飞书群", "connector_id": larkCo, "external_id": "oc_auth", "visibility": "internal", "enabled": true}, nil)
	ghCo := supportConfig(t, s, "connectors", Data{"provider": "github", "owner": "owner", "repo": "repo", "base_url": ghServer.URL}, nil)
	ghCh := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "channels", "", Data{
			"name":                  "GitHub Auth Watch",
			"connector_id":          ghCo,
			"external_id":           "owner/repo",
			"visibility":            "internal",
			"reply_mode":            "draft",
			"enabled":               true,
			"poll_interval_minutes": 5,
			"poll_scope":            "all",
			"watch_paths":           []string{"internal/auth"},
			"watch_keywords":        []string{"dpop"},
			"focus_scope":           "仅关注授权认证核心逻辑",
			"pr_action":             "notify_summary",
			"notify_issues":         true,
			"notify_channel_id":     notifyCh,
		})
	})
	if _, err := s.DB.Exec(ctx, `UPDATE configs SET data=data||$2::jsonb WHERE id=$1`, Str(ghCh, "id"), JSON(Data{"poll_started_at": started.Format(time.RFC3339Nano), "poll_cursor": cursor.Format(time.RFC3339Nano)})); err != nil {
		t.Fatal(err)
	}

	expectNoBytedCLI(t)
	kDocID := ID()
	lastKnowledgeID = kDocID
	if _, err := s.DB.Exec(ctx, `INSERT INTO knowledge(id,title,body,module,status,visibility,author_id) VALUES($1,'Lark CLI DPoP 令牌绑定技术方案','DPoP 刷新令牌遇到 clock skew 401 时需读取 DPoP-Nonce 与服务端时间头同步时钟。','auth','published','internal',$2)`, kDocID, a.ID); err != nil {
		t.Fatal(err)
	}

	if err := s.pollGitHubChannel(ctx, Data{"channel_id": Str(ghCh, "id"), "version": Num(ghCh, "version")}); err != nil {
		t.Fatal(err)
	}
	if sheetCommentsCalled.Load() {
		t.Fatal("out-of-filter issue #10 should not fetch comments")
	}
	// Only Issue #11 enters ingest_events; PR #20 failed Stage-1 path/keyword filter; PR #21 and #22 queued summarize_pr jobs.
	if n := supportCount(t, s, "SELECT count(*) FROM ingest_events WHERE connector_id=$1", ghCo); n != 1 {
		t.Fatalf("expected 1 filtered issue event, got %d", n)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM jobs WHERE kind='summarize_pr'"); n != 2 {
		t.Fatalf("expected 2 summarize_pr jobs (#21 and #22), got %d", n)
	}

	// Run summarize_pr jobs: #21 is in_scope -> notifies Feishu; #22 is out_of_scope -> silently skipped!
	if err := s.summarizeGitHubPR(ctx, Data{"channel_id": Str(ghCh, "id"), "pr_number": 21, "stage": "opened"}); err != nil {
		t.Fatal(err)
	}
	if err := s.summarizeGitHubPR(ctx, Data{"channel_id": Str(ghCh, "id"), "pr_number": 22, "stage": "opened"}); err != nil {
		t.Fatal(err)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM external_operations WHERE kind='notify' AND dedupe_key LIKE 'pr-notify:%'"); n != 1 {
		t.Fatalf("expected exactly 1 PR notification (for #21 only), got %d", n)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM pull_requests WHERE repository='owner/repo'"); n != 1 {
		t.Fatalf("expected 1 persisted pull_requests row (#21 only), got %d", n)
	}
	prList, err := s.List(ctx, Actor{ID: "admin", Roles: []string{"admin"}}, "pull-requests", map[string][]string{"state": {"open"}, "q": {"#21"}})
	if err != nil || prList["total"] != 1 {
		t.Fatalf("expected List pull-requests total=1, got %v err=%v", prList, err)
	}
	var prCardBody, prCardURL string
	if err := s.DB.QueryRow(ctx, "SELECT request->>'body', request->>'approval_url' FROM external_operations WHERE dedupe_key LIKE 'pr-notify:%'").Scan(&prCardBody, &prCardURL); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prCardBody, "owner/repo#21") || !strings.Contains(prCardBody, "新增本地密钥签发 DPoP Proof") || prCardURL != "https://github.com/owner/repo/pull/21" {
		t.Fatalf("unexpected PR notification card: body=%q url=%q", prCardBody, prCardURL)
	}

	if !sawPRKnowledgeAndRepo.Load() {
		t.Fatal("expected PR summarization to receive matched knowledge_docs and repo_files blob context")
	}

	// Process Issue #11 through ingest -> classify -> answer -> verify grounded issue notification!
	var evID string
	if err := s.DB.QueryRow(ctx, "SELECT id FROM ingest_events WHERE connector_id=$1", ghCo).Scan(&evID); err != nil {
		t.Fatal(err)
	}
	if err := s.consumeSupportEvent(ctx, evID); err != nil {
		t.Fatal(err)
	}
	var caseID string
	if err := s.DB.QueryRow(ctx, "SELECT id FROM cases WHERE channel_id=$1", Str(ghCh, "id")).Scan(&caseID); err != nil {
		t.Fatal(err)
	}
	if err := s.ProcessSupportJob(ctx, "classify", Data{"case_id": caseID}); err != nil {
		t.Fatal(err)
	}
	if !sawConfiguredScope.Load() {
		t.Fatal("classify did not receive configured_support_scope from channel focus_scope")
	}
	var replyID string
	if err := s.DB.QueryRow(ctx, "SELECT id FROM replies WHERE case_id=$1", caseID).Scan(&replyID); err != nil {
		t.Fatal(err)
	}
	if err := s.ProcessSupportJob(ctx, "answer", Data{"reply_id": replyID, "automatic": true}); err != nil {
		t.Fatal(err)
	}
	if n := supportCount(t, s, "SELECT count(*) FROM external_operations WHERE kind='notify' AND dedupe_key LIKE 'issue-notify:%'"); n != 1 {
		t.Fatalf("expected 1 issue notification to Feishu group, got %d", n)
	}
	var issueCardBody string
	if err := s.DB.QueryRow(ctx, "SELECT request->>'body' FROM external_operations WHERE dedupe_key LIKE 'issue-notify:%'").Scan(&issueCardBody); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(issueCardBody, "源码与方案研判：") || !strings.Contains(issueCardBody, "时钟偏移") || !strings.Contains(issueCardBody, "参考文档：Lark CLI DPoP 令牌绑定技术方案") {
		t.Fatalf("expected grounded analysis & doc title in issue card, got: %q", issueCardBody)
	}
	ghCases, err := s.List(ctx, Actor{ID: "admin", Roles: []string{"admin"}}, "cases", map[string][]string{"source": {"github"}})
	if err != nil || ghCases["total"] != 1 {
		t.Fatalf("expected 1 github case via source filter, got %v err=%v", ghCases, err)
	}
	fsCases, err := s.List(ctx, Actor{ID: "admin", Roles: []string{"admin"}}, "cases", map[string][]string{"source": {"feishu"}})
	if err != nil || fsCases["total"] != 0 {
		t.Fatalf("expected 0 feishu cases via source filter, got %v err=%v", fsCases, err)
	}
}

func TestGitHubIssueCommentsNeverSplitCaseAndBackfillRoot(t *testing.T) {
	s, a := testService(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	started := now.Add(-15 * time.Minute)
	cursor := now.Add(-5 * time.Minute)

	var phase atomic.Int32
	phase.Store(1)

	ghServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/owner/repo/issues":
			_ = json.NewEncoder(w).Encode([]Data{
				// Issue #2940: created BEFORE poll_started_at, updated recently due to comment(s)
				{
					"id":         294000,
					"number":     2940,
					"title":      "auth login device code timeout",
					"body":       "Original issue body about auth login",
					"html_url":   "https://github.com/owner/repo/issues/2940",
					"user":       Data{"id": 10, "type": "User"},
					"created_at": started.Add(-48 * time.Hour),
					"updated_at": now.Add(-1 * time.Minute),
				},
			})
		case "/repos/owner/repo/issues/2940/comments":
			comments := []Data{
				{
					"id":         7405756299,
					"body":       "Hi there, could you share a specific example?",
					"html_url":   "https://github.com/owner/repo/issues/2940#issuecomment-7405756299",
					"user":       Data{"id": 11, "type": "User"},
					"created_at": now.Add(-2 * time.Minute),
					"updated_at": now.Add(-2 * time.Minute),
				},
			}
			if phase.Load() >= 2 {
				comments = append(comments, Data{
					"id":         7405756300,
					"body":       "Sure, here is the reproduction output.",
					"html_url":   "https://github.com/owner/repo/issues/2940#issuecomment-7405756300",
					"user":       Data{"id": 10, "type": "User"},
					"created_at": now.Add(-1 * time.Minute),
					"updated_at": now.Add(-1 * time.Minute),
				})
			}
			_ = json.NewEncoder(w).Encode(comments)
		default:
			w.WriteHeader(404)
		}
	}))
	defer ghServer.Close()

	ghCo := supportConfig(t, s, "connectors", Data{"provider": "github", "owner": "owner", "repo": "repo", "base_url": ghServer.URL}, nil)
	ghCh := mutateTest(t, s, a, func(tx pgx.Tx) (Data, error) {
		return s.SaveConfig(ctx, tx, a, "channels", "", Data{
			"name":                  "GitHub Auth",
			"connector_id":          ghCo,
			"external_id":           "owner/repo",
			"visibility":            "internal",
			"reply_mode":            "draft",
			"enabled":               true,
			"poll_interval_minutes": 5,
			"poll_scope":            "issues",
			"watch_keywords":        []string{"auth"},
		})
	})
	if _, err := s.DB.Exec(ctx, `UPDATE configs SET data=data||$2::jsonb WHERE id=$1`, Str(ghCh, "id"), JSON(Data{"poll_started_at": started.Format(time.RFC3339Nano), "poll_cursor": cursor.Format(time.RFC3339Nano)})); err != nil {
		t.Fatal(err)
	}

	drainIngest := func() {
		t.Helper()
		rows, err := many(ctx, s.DB, "SELECT to_jsonb(ie) FROM ingest_events ie WHERE connector_id=$1 AND status<>'processed' ORDER BY created_at,id", ghCo)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if err := s.consumeSupportEvent(ctx, Str(r, "id")); err != nil {
				t.Fatal(err)
			}
		}
	}

	// Phase 1: Pre-started Issue #2940 receives its first post-started comment.
	// Must backfill root issue AND attach comment under ONE single case!
	if err := s.pollGitHubChannel(ctx, Data{"channel_id": Str(ghCh, "id"), "version": Num(ghCh, "version")}); err != nil {
		t.Fatal(err)
	}
	drainIngest()

	if n := supportCount(t, s, "SELECT count(*) FROM cases WHERE channel_id=$1", Str(ghCh, "id")); n != 1 {
		t.Fatalf("phase 1: expected 1 case for issue #2940, got %d", n)
	}
	c1, err := one(ctx, s.DB, "SELECT to_jsonb(c) FROM cases c WHERE channel_id=$1", Str(ghCh, "id"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(Str(c1, "description"), "Original issue body about auth login") || !strings.Contains(Str(c1, "description"), "Hi there, could you share a specific example?") {
		t.Fatalf("phase 1: expected root issue + reply comment in same case description, got: %q", Str(c1, "description"))
	}

	// Phase 2: Mark the case resolved/closed, then a second comment arrives on the SAME issue #2940.
	// Must attach to the SAME case (c1) rather than creating a second duplicate case!
	if _, err := s.DB.Exec(ctx, "UPDATE cases SET status='closed' WHERE id=$1", Str(c1, "id")); err != nil {
		t.Fatal(err)
	}
	phase.Store(2)
	if _, err := s.DB.Exec(ctx, `UPDATE configs SET data=data||$2::jsonb WHERE id=$1`, Str(ghCh, "id"), JSON(Data{"poll_cursor": cursor.Format(time.RFC3339Nano)})); err != nil {
		t.Fatal(err)
	}
	curCh, _, err := s.config(ctx, s.DB, Str(ghCh, "id"), "channels")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.pollGitHubChannel(ctx, Data{"channel_id": Str(ghCh, "id"), "version": Num(curCh, "version")}); err != nil {
		t.Fatal(err)
	}
	drainIngest()

	if n := supportCount(t, s, "SELECT count(*) FROM cases WHERE channel_id=$1", Str(ghCh, "id")); n != 1 {
		t.Fatalf("phase 2: expected comment on closed GitHub issue #2940 to stay in 1 case, got %d cases!", n)
	}
	if msgCount := supportCount(t, s, "SELECT count(*) FROM source_messages WHERE case_id=$1", Str(c1, "id")); msgCount != 3 {
		t.Fatalf("phase 2: expected all 3 messages (root + 2 comments) under same case, got %d", msgCount)
	}
}
