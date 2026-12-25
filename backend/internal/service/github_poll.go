package service

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"agentowl/backend/internal/integration"
	"github.com/jackc/pgx/v5"
)

// Serialize scheduling across workers; queued/running jobs prevent overlap.
func (s *Service) scheduleGitHubPolls(ctx context.Context) error {
	return s.transaction(ctx, func(tx pgx.Tx) error {
		var acquired bool
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1)", githubPollLock).Scan(&acquired); err != nil || !acquired {
			return err
		}
		rows, err := many(ctx, tx, `SELECT to_jsonb(c) FROM configs c JOIN configs co ON co.id::text=c.data->>'connector_id' AND co.kind='connectors' WHERE c.kind='channels' AND c.data->>'enabled'='true' AND co.data->>'provider'='github' AND COALESCE(c.data->>'poll_interval_minutes','0') <> '0' ORDER BY COALESCE(c.data->>'poll_last_attempt_at',''),c.id LIMIT 1000 FOR UPDATE OF c`)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		for _, raw := range rows {
			c := configPublic(raw)
			interval, err := channelPollInterval(c)
			if err != nil || interval == 0 {
				continue
			}
			last, _ := time.Parse(time.RFC3339Nano, Str(c, "poll_last_attempt_at"))
			if !last.IsZero() && now.Before(last.Add(time.Duration(interval)*time.Minute)) {
				continue
			}
			var active bool
			if err = tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM jobs WHERE kind='poll_github' AND status IN ('pending','running') AND payload->>'channel_id'=$1)`, Str(c, "id")).Scan(&active); err != nil {
				return err
			}
			if active {
				continue
			}
			if err = enqueue(ctx, tx, "poll_github", "github-poll:"+Str(c, "id")+":"+ID(), Data{"channel_id": Str(c, "id"), "version": Num(c, "version")}, 0); err != nil {
				return err
			}
			if _, err = tx.Exec(ctx, `UPDATE configs SET data=data||$2::jsonb WHERE id=$1`, Str(c, "id"), JSON(Data{"poll_last_attempt_at": now.Format(time.RFC3339Nano)})); err != nil {
				return err
			}
		}
		return nil
	})
}

type githubPollItem struct {
	issue    integration.Event
	comments []integration.Event
}

type githubPRSummaryJob struct {
	number int
	stage  string
}

func matchGitHubLabelsOrKeywords(watchLabels, watchKeywords, labels []string, texts ...string) bool {
	for _, wl := range watchLabels {
		wl = strings.TrimSpace(wl)
		if wl == "" {
			continue
		}
		for _, l := range labels {
			if strings.EqualFold(wl, strings.TrimSpace(l)) {
				return true
			}
		}
	}
	if len(watchKeywords) > 0 {
		combined := strings.ToLower(strings.Join(texts, "\n"))
		for _, kw := range watchKeywords {
			kw = strings.ToLower(strings.TrimSpace(kw))
			if kw != "" && strings.Contains(combined, kw) {
				return true
			}
		}
	}
	return false
}

func listPRFilesUpTo(ctx context.Context, gh *integration.GitHubClient, number, maxPages int) ([]integration.GitHubPullRequestFile, error) {
	var all []integration.GitHubPullRequestFile
	for page := 1; page <= maxPages; page++ {
		items, err := gh.ListPullRequestFiles(ctx, number, page, 100)
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if len(items) < 100 {
			break
		}
	}
	return all, nil
}

func matchGitHubPRPaths(files []integration.GitHubPullRequestFile, watchPaths []string) bool {
	for _, f := range files {
		if f.Filename != "" && pathAllowed(f.Filename, watchPaths) {
			return true
		}
		if f.PreviousFilename != "" && pathAllowed(f.PreviousFilename, watchPaths) {
			return true
		}
	}
	return false
}

func (s *Service) githubChannelClient(ctx context.Context, q DB, ch, co, coSecrets Data) (*integration.GitHubClient, string, string, int64, []string, error) {
	secrets := Data{}
	for k, v := range coSecrets {
		secrets[k] = v
	}
	owner, repo := Str(co, "owner"), Str(co, "repo")
	repoVersion := int64(0)
	rid := fallback(Str(co, "repository_id"), Str(ch, "repository_id"))
	if rid != "" {
		r, repoSecrets, err := s.config(ctx, q, rid, "repositories")
		if err != nil {
			return nil, "", "", 0, nil, err
		}
		if !Bool(r, "enabled") {
			return nil, "", "", 0, nil, Fail(409, "repository_disabled", "仓库未启用")
		}
		if owner == "" || repo == "" || Str(co, "repository_id") != "" {
			owner, repo = Str(r, "owner"), Str(r, "repo")
		}
		if Str(co, "repository_id") != "" {
			repoVersion = Num(r, "version")
		}
		for k, v := range repoSecrets {
			secrets["repository_"+k] = v
			if k == "token" && Str(secrets, "token") == "" {
				secrets["token"] = v
			}
		}
	}
	knownSecrets := []string{}
	for _, value := range secrets {
		if v, ok := value.(string); ok && v != "" {
			knownSecrets = append(knownSecrets, v)
		}
	}
	cli, err := integration.NewGitHubClient(integration.GitHubConfig{
		BaseURL: Str(co, "base_url"),
		Token:   Str(secrets, "token"),
		Owner:   owner,
		Repo:    repo,
	})
	return cli, owner, repo, repoVersion, knownSecrets, err
}

func (s *Service) pollGitHubChannel(ctx context.Context, p Data) error {
	ch, _, err := s.config(ctx, s.DB, Str(p, "channel_id"), "channels")
	if err != nil {
		return err
	}
	if !Bool(ch, "enabled") || Num(ch, "poll_interval_minutes") <= 0 || Num(ch, "version") != Num(p, "version") {
		return nil
	}
	co, secret, err := s.config(ctx, s.DB, Str(ch, "connector_id"), "connectors")
	if err != nil {
		return err
	}
	if connectorDisabled(co) || Str(co, "provider") != "github" {
		return Fail(409, "poll_connector_disabled", "GitHub 平台账号已停用或不可用")
	}
	cursor, err := time.Parse(time.RFC3339Nano, Str(ch, "poll_cursor"))
	if err != nil {
		return Fail(409, "poll_cursor_missing", "轮询起点无效，请关闭后重新开启定时轮询")
	}
	started, err := time.Parse(time.RFC3339Nano, Str(ch, "poll_started_at"))
	if err != nil {
		return Fail(409, "poll_cursor_missing", "轮询起点无效，请关闭后重新开启定时轮询")
	}
	end := time.Now().UTC()
	since := cursor.Add(-5 * time.Minute)
	if since.Before(started) {
		since = started.Add(-time.Second)
	}
	ghClient, owner, repo, repoVersion, knownSecrets, err := s.githubChannelClient(ctx, s.DB, ch, co, secret)
	if err != nil {
		return err
	}
	adapter := integration.GitHubSource{Client: ghClient}
	repository := owner + "/" + repo
	if !strings.EqualFold(Str(ch, "poll_repository"), repository) {
		return Fail(409, "poll_repository_changed", "GitHub 仓库已更改，请关闭后重新开启定时轮询")
	}
	scope := Str(ch, "external_id")
	if strings.HasPrefix(scope, "issue:") || strings.HasPrefix(scope, "pull:") {
		rawNum := strings.SplitN(scope, ":", 2)[1]
		number, convErr := strconv.Atoi(rawNum)
		if convErr != nil || number < 1 {
			return Fail(422, "invalid_channel", "Issue / PR 渠道 ID 无效")
		}
	} else if !strings.EqualFold(scope, repository) {
		return Fail(422, "invalid_channel", "轮询渠道的仓库范围与平台账号不一致")
	}
	pollScope := fallback(Str(ch, "poll_scope"), "issues")
	prAction := fallback(Str(ch, "pr_action"), "case")
	watchPaths := Strings(ch, "watch_paths")
	watchLabels := Strings(ch, "watch_labels")
	watchKeywords := Strings(ch, "watch_keywords")

	issues := []integration.Event{}
	cursorPage := ""
	for page := 1; ; page++ {
		if page > 200 {
			return Fail(422, "poll_page_limit", "轮询超过分页上限，请缩小渠道范围")
		}
		result, e := adapter.ReadThread(ctx, integration.SourceRead{ChannelID: scope, Repository: repository, Cursor: cursorPage, Since: since, Scope: pollScope})
		if e != nil {
			return e
		}
		issues = append(issues, result.Events...)
		if result.NextCursor == "" {
			break
		}
		cursorPage = result.NextCursor
	}
	items := make([]githubPollItem, 0, len(issues))
	prSummaries := []githubPRSummaryJob{}
	for _, issue := range issues {
		var alreadyTracked bool
		if e := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM source_messages WHERE connector_id=$1 AND channel_id=$2 AND (external_id=$3 OR thread_id=$4) AND NOT deleted)`, Str(co, "id"), Str(ch, "id"), issue.MessageID, issue.ChannelID).Scan(&alreadyTracked); e != nil {
			return e
		}
		if issue.Kind == "github.pull_request" {
			var ownDevPR bool
			if issue.SourceURL != "" {
				if e := s.DB.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM dev_tasks WHERE pr_url=$1)`, issue.SourceURL).Scan(&ownDevPR); e != nil {
					return e
				}
			}
			if ownDevPR {
				continue
			}
			needDetail := prAction == "notify_summary" || prAction == "both" || (!alreadyTracked && (len(watchPaths) > 0 || len(watchLabels) > 0 || len(watchKeywords) > 0))
			var pr integration.GitHubPullRequest
			if needDetail {
				var prErr error
				pr, prErr = ghClient.GetPullRequest(ctx, issue.Number)
				if prErr != nil {
					return prErr
				}
			}
			if !alreadyTracked && (len(watchPaths) > 0 || len(watchLabels) > 0 || len(watchKeywords) > 0) {
				matched := matchGitHubLabelsOrKeywords(watchLabels, watchKeywords, issue.Labels, pr.Title, pr.Body, pr.Head.Ref)
				if !matched && len(watchPaths) > 0 {
					files, fileErr := listPRFilesUpTo(ctx, ghClient, issue.Number, 3)
					if fileErr != nil {
						return fileErr
					}
					matched = matchGitHubPRPaths(files, watchPaths)
				}
				if !matched {
					continue
				}
			}
			if prAction == "notify_summary" || prAction == "both" {
				stage := ""
				if pr.Merged && pr.MergedAt != nil && !pr.MergedAt.Before(started) && !pr.MergedAt.After(end) {
					stage = "merged:" + fallback(pr.MergeCommitSHA, strconv.FormatInt(pr.MergedAt.Unix(), 10))
				} else if !pr.Draft && pr.State == "open" && !pr.CreatedAt.Before(started) && !pr.CreatedAt.After(end) {
					stage = "opened"
				} else if pr.State == "closed" && pr.ClosedAt != nil && !pr.ClosedAt.Before(started) && !pr.ClosedAt.After(end) {
					stage = fmt.Sprintf("closed:%d", pr.ClosedAt.Unix())
				}
				if stage != "" {
					prSummaries = append(prSummaries, githubPRSummaryJob{number: issue.Number, stage: stage})
				}
			}
			if prAction == "notify_summary" {
				continue
			}
		} else if !alreadyTracked && (len(watchLabels) > 0 || len(watchKeywords) > 0) {
			if !matchGitHubLabelsOrKeywords(watchLabels, watchKeywords, issue.Labels, issue.Text) {
				continue
			}
		}

		item := githubPollItem{issue: issue}
		cursorPage = ""
		for page := 1; ; page++ {
			if page > 200 {
				return Fail(422, "poll_page_limit", "评论轮询超过分页上限")
			}
			result, e := adapter.ReadThread(ctx, integration.SourceRead{ThreadID: issue.ChannelID, Repository: repository, Cursor: cursorPage, Since: since})
			if e != nil {
				return e
			}
			for _, comment := range result.Events {
				when := sourceClock(comment.SourceRevision)
				if !when.Before(started) && !when.After(end) {
					item.comments = append(item.comments, comment)
				}
			}
			if result.NextCursor == "" {
				break
			}
			cursorPage = result.NextCursor
		}
		items = append(items, item)
	}
	return s.transaction(ctx, func(tx pgx.Tx) error {
		if err := lockExecutionSettings(ctx, tx); err != nil {
			return err
		}
		raw, e := locked(ctx, tx, "configs", Str(ch, "id"))
		if e != nil {
			return e
		}
		current := configPublic(raw)
		if Num(current, "version") != Num(ch, "version") || !Bool(current, "enabled") || Num(current, "poll_interval_minutes") <= 0 || Str(current, "poll_cursor") != Str(ch, "poll_cursor") {
			return nil
		}
		currentCoRaw, e := locked(ctx, tx, "configs", Str(co, "id"))
		if e != nil {
			return e
		}
		currentCo := configPublic(currentCoRaw)
		if Num(currentCo, "version") != Num(co, "version") || connectorDisabled(currentCo) {
			return Conflict
		}
		if rid := Str(co, "repository_id"); rid != "" {
			rawRepo, e := locked(ctx, tx, "configs", rid)
			if e != nil {
				return e
			}
			r := configPublic(rawRepo)
			if Num(r, "version") != repoVersion || !Bool(r, "enabled") {
				return Conflict
			}
		}
		for _, job := range prSummaries {
			key := fmt.Sprintf("pr-digest:%s:%d:%s", Str(ch, "id"), job.number, job.stage)
			if e = enqueue(ctx, tx, "summarize_pr", key, Data{"channel_id": Str(ch, "id"), "pr_number": job.number, "stage": job.stage}, 0); e != nil {
				return e
			}
		}
		for _, item := range items {
			issue := item.issue
			issueID := issue.MessageID
			text := integration.Redact(issue.Text, knownSecrets...)
			// A comment also updates the issue timestamp, so do not treat an unchanged old issue as new;
			// however, if an untracked pre-started issue receives new comments, backfill its root post first so comments attach to it.
			var existing string
			e = tx.QueryRow(ctx, `SELECT content FROM source_messages WHERE connector_id=$1 AND channel_id=$2 AND (external_id=$3 OR external_id=$4) AND NOT deleted ORDER BY created_at LIMIT 1`, Str(co, "id"), Str(ch, "id"), issueID, issue.ChannelID).Scan(&existing)
			if e != nil && !errors.Is(e, pgx.ErrNoRows) {
				return e
			}
			isNewPostStarted := errors.Is(e, pgx.ErrNoRows) && !issue.OccurredAt.Before(started) && !issue.OccurredAt.After(end)
			isEditedPostStarted := e == nil && existing != boundedText(text, 64000) && !sourceClock(issue.SourceRevision).Before(started) && !sourceClock(issue.SourceRevision).After(end)
			needsRootBackfill := errors.Is(e, pgx.ErrNoRows) && len(item.comments) > 0
			if isNewPostStarted || isEditedPostStarted {
				ev := issue
				ev.ID = "poll:" + strings.TrimPrefix(ev.ID, "history:")
				ev.Action = "updated"
				ev.Text = text

				target, routeErr := s.eventChannel(ctx, tx, Str(co, "id"), ev)
				if routeErr != nil && !errors.Is(routeErr, NotFound) {
					return routeErr
				}
				if routeErr != nil || Str(target, "id") != Str(current, "id") {
					continue
				}
				if _, _, e = s.persistEvent(ctx, tx, Str(co, "id"), current, ev); e != nil {
					return e
				}
			} else if needsRootBackfill {
				ev := issue
				ev.Text = text
				target, routeErr := s.eventChannel(ctx, tx, Str(co, "id"), ev)
				if routeErr != nil && !errors.Is(routeErr, NotFound) {
					return routeErr
				}
				if routeErr == nil && Str(target, "id") == Str(current, "id") {
					if _, e = s.archiveSourceEvent(ctx, tx, Str(co, "id"), current, ev, "", sourceThread(ev), nil); e != nil {
						return e
					}
				}
			}
			for _, comment := range item.comments {
				ev := comment
				ev.ID = "poll:" + strings.TrimPrefix(ev.ID, "history:")
				ev.Action = "created"
				ev.Text = integration.Redact(ev.Text, knownSecrets...)
				ev.Bot = ev.Bot || Str(co, "sender_id") == ev.ActorID
				if sourceClock(ev.SourceRevision).After(ev.OccurredAt) {
					ev.Action = "edited"
				}

				target, routeErr := s.eventChannel(ctx, tx, Str(co, "id"), ev)
				if routeErr != nil && !errors.Is(routeErr, NotFound) {
					return routeErr
				}
				if routeErr != nil || Str(target, "id") != Str(current, "id") {
					continue
				}
				if strings.HasPrefix(strings.TrimSpace(ev.Text), "/agentowl feedback") {
					feedbackTx, beginErr := tx.Begin(ctx)
					if beginErr != nil {
						return beginErr
					}
					_, handled, feedbackErr := s.ingestGitHubFeedback(ctx, feedbackTx, Str(co, "id"), current, ev)
					if feedbackErr != nil {
						if rollbackErr := feedbackTx.Rollback(ctx); rollbackErr != nil {
							return rollbackErr
						}
						var se *Error
						if !errors.As(feedbackErr, &se) || se.Status >= 500 {
							return feedbackErr
						}
					} else if commitErr := feedbackTx.Commit(ctx); commitErr != nil {
						return commitErr
					}
					if handled {
						continue
					}
				}
				if _, _, e = s.persistEvent(ctx, tx, Str(co, "id"), current, ev); e != nil {
					return e
				}
			}
		}
		_, e = tx.Exec(ctx, `UPDATE configs SET data=data||$2::jsonb,updated_at=now() WHERE id=$1`, Str(ch, "id"), JSON(Data{"poll_cursor": end.Format(time.RFC3339Nano), "last_polled_at": end.Format(time.RFC3339Nano), "poll_last_error": ""}))
		return e
	})
}

func (s *Service) summarizeGitHubPR(ctx context.Context, p Data) error {
	channelID := Str(p, "channel_id")
	prNumber := int(Num(p, "pr_number"))
	stage := Str(p, "stage")
	if channelID == "" || prNumber <= 0 || stage == "" {
		return nil
	}
	ch, _, err := s.config(ctx, s.DB, channelID, "channels")
	if errors.Is(err, NotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	notifyID := Str(ch, "notify_channel_id")
	skipNotify := Bool(p, "skip_notify")
	if !skipNotify && !Bool(ch, "enabled") {
		return nil
	}
	co, secret, err := s.config(ctx, s.DB, Str(ch, "connector_id"), "connectors")
	if errors.Is(err, NotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if connectorDisabled(co) || Str(co, "provider") != "github" {
		return nil
	}
	gh, owner, repo, _, knownSecrets, err := s.githubChannelClient(ctx, s.DB, ch, co, secret)
	if err != nil {
		return err
	}
	pr, err := gh.GetPullRequest(ctx, prNumber)
	if err != nil {
		return err
	}
	files, err := listPRFilesUpTo(ctx, gh, prNumber, 2)
	if err != nil {
		return err
	}
	type fileDigest struct {
		Filename  string `json:"filename"`
		Status    string `json:"status"`
		Additions int    `json:"additions"`
		Deletions int    `json:"deletions"`
		Patch     string `json:"patch,omitempty"`
	}
	totalAdd, totalDel, patchBytes := 0, 0, 0
	digests := make([]fileDigest, 0, len(files))
	for _, f := range files {
		totalAdd += f.Additions
		totalDel += f.Deletions
		patch := ""
		if f.Patch != "" && patchBytes < 16000 {
			patch = boundedText(integration.Redact(f.Patch, knownSecrets...), 16000-patchBytes)
			patchBytes += len(patch)
		}
		digests = append(digests, fileDigest{Filename: f.Filename, Status: f.Status, Additions: f.Additions, Deletions: f.Deletions, Patch: patch})
	}
	focusScope := Str(ch, "focus_scope")
	eventKind := "opened"
	if strings.HasPrefix(stage, "merged:") {
		eventKind = "merged"
	} else if strings.HasPrefix(stage, "closed:") {
		eventKind = "closed"
	} else if stage == "manual" {
		eventKind = "updated"
	}
	type repoFileContext struct {
		Filename string `json:"filename"`
		Excerpt  string `json:"excerpt"`
	}
	repoFiles := []repoFileContext{}
	fileNames := make([]string, 0, len(files))
	for _, f := range files {
		if f.Filename != "" {
			fileNames = append(fileNames, f.Filename)
		}
		if len(repoFiles) < 2 && f.SHA != "" && f.Status != "removed" && !strings.HasSuffix(f.Filename, "_test.go") {
			if rawBlob, blobErr := gh.GetBlob(ctx, f.SHA); blobErr == nil && len(rawBlob) > 0 && len(rawBlob) <= maxSupportCodeFileBytes && utf8.Valid(rawBlob) {
				repoFiles = append(repoFiles, repoFileContext{
					Filename: f.Filename,
					Excerpt:  boundedText(integration.Redact(string(rawBlob), knownSecrets...), 3500),
				})
			}
		}
	}
	// PR summaries only populate internal pull_requests and internal Feishu notify channels.
	knowledgeDocs := s.retrieveChannelKnowledgeExcerpts(ctx, s.DB, channelID, false, pr.Title+" "+pr.Body+" "+strings.Join(fileNames, " "), knownSecrets, 3)

	payload := Data{
		"repository":     owner + "/" + repo,
		"event":          eventKind,
		"focus_scope":    focusScope,
		"knowledge_docs": knowledgeDocs,
		"repo_files":     repoFiles,
		"pr": Data{
			"number": pr.Number,
			"title":  boundedText(integration.Redact(pr.Title, knownSecrets...), 500),
			"author": pr.User.Login,
			"state":  pr.State,
			"merged": pr.Merged,
			"head":   pr.Head.Ref,
			"base":   pr.Base.Ref,
			"body":   boundedText(integration.Redact(pr.Body, knownSecrets...), 6000),
		},
		"files": digests,
	}

	var summary integration.PullRequestSummary
	model, modelErr := s.CurrentModel(ctx)
	if modelErr != nil {
		if retry, retryErr := s.shouldRetryJobError(ctx, s.DB, modelErr); retryErr != nil {
			return retryErr
		} else if retry {
			return modelErr
		}
	}
	if model != nil {
		promptBytes := JSON(payload)
		limit := int64(len(promptBytes) + 4096)
		reservation, reserveErr := s.ReserveBudget(ctx, fmt.Sprintf("pr-summary:%s:%d", channelID, prNumber), limit)
		if reserveErr != nil {
			if retry, retryErr := s.shouldRetryJobError(ctx, s.DB, reserveErr); retryErr != nil {
				return retryErr
			} else if retry {
				return reserveErr
			}
			if focusScope != "" {
				return reserveErr
			}
		} else {
			var usage integration.Usage
			summary, usage, err = s.budgetedAgent(model, limit, Data{"channel_id": channelID}, "").SummarizePullRequest(ctx, string(promptBytes))
			if err != nil {
				_ = s.SettleBudget(ctx, reservation, usage.TotalTokens)
				if retry, retryErr := s.shouldRetryJobError(ctx, s.DB, err); retryErr != nil {
					return retryErr
				} else if retry {
					return err
				}
				if focusScope != "" {
					return err
				}
			} else if settleErr := s.SettleBudget(ctx, reservation, usage.TotalTokens); settleErr != nil {
				return settleErr
			} else if focusScope != "" && !summary.InScope && !skipNotify {
				return nil
			}
		}
	} else if focusScope != "" {
		return Fail(409, "model_unavailable", "已配置关注模块语义过滤，请先启用模型")
	}

	header := fmt.Sprintf("GitHub 新 PR · %s/%s#%d", owner, repo, pr.Number)
	if eventKind == "merged" {
		header = fmt.Sprintf("GitHub PR 已合并 · %s/%s#%d", owner, repo, pr.Number)
	}
	var b strings.Builder
	b.WriteString(header + "\n")
	b.WriteString("标题：" + strings.TrimSpace(pr.Title) + "\n")
	meta := fmt.Sprintf("作者：%s  分支：%s → %s", fallback(pr.User.Login, "unknown"), pr.Head.Ref, pr.Base.Ref)
	if m := strings.TrimSpace(summary.Module); m != "" {
		meta += "  模块：" + m
	}
	b.WriteString(meta + "\n")
	if text := strings.TrimSpace(summary.Summary); text != "" {
		b.WriteString("改动总结：" + text + "\n")
	}
	for _, h := range summary.Highlights {
		if h = strings.TrimSpace(h); h != "" {
			b.WriteString("• " + h + "\n")
		}
	}
	fmt.Fprintf(&b, "变更统计：%d 个文件（+%d / -%d）", len(files), totalAdd, totalDel)
	body := boundedText(integration.Redact(b.String(), knownSecrets...), 2500)

	prState := pr.State
	if pr.Merged {
		prState = "merged"
	}
	labelNames := make([]string, 0, len(pr.Labels))
	for _, l := range pr.Labels {
		if n := strings.TrimSpace(l.Name); n != "" {
			labelNames = append(labelNames, n)
		}
	}
	highlights := make([]string, 0, len(summary.Highlights))
	for _, h := range summary.Highlights {
		if h = strings.TrimSpace(h); h != "" {
			highlights = append(highlights, integration.Redact(h, knownSecrets...))
		}
	}
	repoID := fallback(Str(co, "repository_id"), Str(ch, "repository_id"))
	createdAt := pr.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	updatedAt := pr.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = createdAt
	}

	return s.transaction(ctx, func(tx pgx.Tx) error {
		_, e := tx.Exec(ctx, `INSERT INTO pull_requests (
			id, channel_id, repository_id, repository, number, title, body, state, author,
			head_ref, base_ref, module, summary, highlights, labels,
			files_changed, additions, deletions, html_url, merged_at, closed_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, $5, $6, $7, $8, $9,
			$10, $11, $12, $13, $14::jsonb, $15::jsonb,
			$16, $17, $18, $19, $20, $21, $22, $23
		) ON CONFLICT (repository, number) DO UPDATE SET
			channel_id = CASE WHEN EXCLUDED.channel_id <> '' THEN EXCLUDED.channel_id ELSE pull_requests.channel_id END,
			repository_id = CASE WHEN EXCLUDED.repository_id <> '' THEN EXCLUDED.repository_id ELSE pull_requests.repository_id END,
			title = EXCLUDED.title,
			body = EXCLUDED.body,
			state = EXCLUDED.state,
			author = EXCLUDED.author,
			head_ref = CASE WHEN EXCLUDED.head_ref <> '' THEN EXCLUDED.head_ref ELSE pull_requests.head_ref END,
			base_ref = CASE WHEN EXCLUDED.base_ref <> '' THEN EXCLUDED.base_ref ELSE pull_requests.base_ref END,
			module = CASE WHEN EXCLUDED.module <> '' THEN EXCLUDED.module ELSE pull_requests.module END,
			summary = CASE WHEN EXCLUDED.summary <> '' THEN EXCLUDED.summary ELSE pull_requests.summary END,
			highlights = CASE WHEN jsonb_array_length(EXCLUDED.highlights) > 0 THEN EXCLUDED.highlights ELSE pull_requests.highlights END,
			labels = CASE WHEN jsonb_array_length(EXCLUDED.labels) > 0 THEN EXCLUDED.labels ELSE pull_requests.labels END,
			files_changed = EXCLUDED.files_changed,
			additions = EXCLUDED.additions,
			deletions = EXCLUDED.deletions,
			html_url = CASE WHEN EXCLUDED.html_url <> '' THEN EXCLUDED.html_url ELSE pull_requests.html_url END,
			merged_at = COALESCE(EXCLUDED.merged_at, pull_requests.merged_at),
			closed_at = COALESCE(EXCLUDED.closed_at, pull_requests.closed_at),
			updated_at = GREATEST(EXCLUDED.updated_at, pull_requests.updated_at)`,
			ID(), channelID, repoID, owner+"/"+repo, pr.Number,
			boundedText(integration.Redact(strings.TrimSpace(pr.Title), knownSecrets...), 500),
			boundedText(integration.Redact(pr.Body, knownSecrets...), 64000),
			prState, pr.User.Login, pr.Head.Ref, pr.Base.Ref,
			strings.TrimSpace(summary.Module),
			boundedText(integration.Redact(strings.TrimSpace(summary.Summary), knownSecrets...), 4000),
			JSON(highlights), JSON(labelNames),
			len(files), totalAdd, totalDel, pr.HTMLURL, pr.MergedAt, pr.ClosedAt, createdAt, updatedAt,
		)
		if e != nil {
			return e
		}
		if skipNotify || notifyID == "" || (eventKind != "opened" && eventKind != "merged") {
			return nil
		}
		targetCh, _, e := s.config(ctx, tx, notifyID, "channels")
		if errors.Is(e, NotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		if !Bool(targetCh, "enabled") || Str(targetCh, "visibility") != "internal" {
			return nil
		}
		targetCo, _, e := s.config(ctx, tx, Str(targetCh, "connector_id"), "connectors")
		if e != nil {
			return e
		}
		if connectorDisabled(targetCo) {
			return nil
		}
		opID := ID()
		request := Data{"body": body, "card_nonce": Token(), "approval_url": pr.HTMLURL}
		target := Data{"channel_id": notifyID, "channel_version": Num(targetCh, "version"), "connector_id": Str(targetCo, "id"), "connector_version": Num(targetCo, "version"), "external_id": Str(targetCh, "external_id")}
		dedupe := fmt.Sprintf("pr-notify:%s:%d:%s", channelID, prNumber, stage)
		var inserted string
		e = tx.QueryRow(ctx, "INSERT INTO external_operations(id,kind,subject_id,dedupe_key,target,request) VALUES($1,'notify',$2,$3,$4,$5) ON CONFLICT(dedupe_key) DO NOTHING RETURNING id", opID, channelID, dedupe, JSON(target), JSON(request)).Scan(&inserted)
		if errors.Is(e, pgx.ErrNoRows) {
			return nil
		}
		if e != nil {
			return e
		}
		return enqueue(ctx, tx, "dispatch_external", "dispatch:"+opID, Data{"operation_id": opID}, 0)
	})
}

func (s *Service) retrieveChannelKnowledgeExcerpts(ctx context.Context, q DB, channelID string, external bool, searchText string, knownSecrets []string, limit int) []Data {
	if limit <= 0 {
		limit = 3
	}
	candidates, err := many(ctx, q, `SELECT to_jsonb(k) FROM knowledge k WHERE status='published' AND (valid_until IS NULL OR valid_until>now())
 AND (visibility='public' OR (NOT $1 AND (visibility='internal' OR (visibility='channel' AND $2=ANY(channel_ids)))))
 AND (source_id='' OR (permission_checked_at>now()-interval '24 hours' AND EXISTS(
 SELECT 1 FROM configs s WHERE s.id::text=k.source_id AND s.kind='knowledge-sources'
 AND s.data->>'status' IN ('synced','manual') AND COALESCE(s.data->>'enabled','true')='true'
 AND (NOT $1 OR s.data->>'visibility'='public')
 AND (COALESCE(s.data->'channel_ids','[]'::jsonb)='[]'::jsonb OR (s.data->'channel_ids') ? $2)
 AND (COALESCE(s.data->>'visibility','internal')<>'channel' OR (s.data->'channel_ids') ? $2)
 AND (s.data->>'kind'='manual' OR (s.data->>'kind'='lark' AND (s.data->'dependency_versions') ? (s.data->>'connector_id')) OR (s.data->>'kind'='repository' AND (s.data->'dependency_versions') ? (s.data->>'repository_id')))
 AND NOT EXISTS(SELECT 1 FROM jsonb_each_text(COALESCE(s.data->'dependency_versions','{}'::jsonb)) d LEFT JOIN configs dep ON dep.id::text=d.key
 WHERE dep.id IS NULL OR dep.version::text<>d.value OR (dep.kind='repositories' AND COALESCE(dep.data->>'enabled','false')<>'true') OR (dep.kind='connectors' AND (COALESCE(dep.data->>'enabled','true')<>'true' OR dep.data->>'status' IN ('disabled','revoked')))))))
 ORDER BY similarity(title||' '||left(body,4000),$3) DESC,updated_at DESC LIMIT $4`, external, channelID, boundedText(searchText, 4000), limit)
	if err != nil || len(candidates) == 0 {
		return nil
	}
	out := make([]Data, 0, len(candidates))
	for _, k := range candidates {
		out = append(out, Data{
			"title":   boundedText(integration.Redact(Str(k, "title"), knownSecrets...), 200),
			"excerpt": boundedText(integration.Redact(Str(k, "body"), knownSecrets...), 2500),
		})
	}
	return out
}

func (s *Service) queueChannelIssueNotification(ctx context.Context, tx pgx.Tx, c Data, cls integration.Classification, groundedAnalysis string, codeUsed, knowledgeUsed []Data) error {
	srcCh, _, err := s.config(ctx, tx, Str(c, "channel_id"), "channels")
	if errors.Is(err, NotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	notifyID := Str(srcCh, "notify_channel_id")
	if !Bool(srcCh, "enabled") || !Bool(srcCh, "notify_issues") || notifyID == "" {
		return nil
	}
	srcCo, _, err := s.config(ctx, tx, Str(srcCh, "connector_id"), "connectors")
	if err != nil || Str(srcCo, "provider") != "github" {
		return nil
	}
	targetCh, _, err := s.config(ctx, tx, notifyID, "channels")
	if errors.Is(err, NotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !Bool(targetCh, "enabled") || Str(targetCh, "visibility") != "internal" {
		return nil
	}
	targetCo, _, err := s.config(ctx, tx, Str(targetCh, "connector_id"), "connectors")
	if err != nil || connectorDisabled(targetCo) {
		return err
	}
	var sourceURL, externalID string
	_ = tx.QueryRow(ctx, `SELECT source_url,external_id FROM source_messages WHERE case_id=$1 AND NOT deleted ORDER BY created_at,id LIMIT 1`, Str(c, "id")).Scan(&sourceURL, &externalID)
	if strings.HasPrefix(externalID, "pull:") {
		return nil
	}
	num := Num(Object(c, "environment"), "source_number")
	header := "GitHub 新 Issue"
	if repo := Str(srcCh, "poll_repository"); repo != "" && num > 0 {
		header = fmt.Sprintf("GitHub 新 Issue · %s#%d", repo, num)
	} else if num > 0 {
		header = fmt.Sprintf("GitHub 新 Issue · #%d", num)
	}
	var b strings.Builder
	b.WriteString(header + "\n")
	b.WriteString("标题：" + strings.TrimSpace(Str(c, "title")) + "\n")
	b.WriteString(fmt.Sprintf("模块：%s  类型：%s\n", fallback(Str(c, "module"), "general"), fallback(cls.Type, fallback(Str(c, "category"), "question"))))
	if reason := strings.TrimSpace(fallback(cls.Reason, Str(c, "summary"))); reason != "" {
		b.WriteString("摘要：" + reason + "\n")
	}
	if analysis := strings.TrimSpace(groundedAnalysis); analysis != "" {
		b.WriteString("源码与方案研判：" + boundedText(analysis, 650) + "\n")
	}
	if len(codeUsed) > 0 {
		refs := make([]string, 0, len(codeUsed))
		for _, code := range codeUsed {
			if len(refs) >= 4 {
				break
			}
			if Str(code, "kind") == "pull_request" {
				refs = append(refs, fmt.Sprintf("%s#%d", Str(code, "repository_name"), Num(code, "pr_number")))
			} else if p := strings.TrimSpace(Str(code, "path")); p != "" {
				refs = append(refs, p)
			}
		}
		if len(refs) > 0 {
			b.WriteString("关联代码：" + strings.Join(refs, "、") + "\n")
		}
	}
	if Str(targetCh, "visibility") == "internal" && len(knowledgeUsed) > 0 {
		titles := make([]string, 0, len(knowledgeUsed))
		for _, k := range knowledgeUsed {
			if len(titles) >= 3 {
				break
			}
			if t := strings.TrimSpace(Str(k, "title")); t != "" {
				titles = append(titles, t)
			}
		}
		if len(titles) > 0 {
			b.WriteString("参考文档：" + strings.Join(titles, "；") + "\n")
		}
	}
	link := sourceURL
	if !safeReferenceURL(link) {
		link = strings.TrimRight(s.Config.PublicURL, "/") + "/cases/" + Str(c, "id")
	}
	opID := ID()
	request := Data{"body": boundedText(strings.TrimSpace(integration.Redact(b.String())), 2500), "card_nonce": Token(), "approval_url": link}
	target := Data{"channel_id": notifyID, "channel_version": Num(targetCh, "version"), "connector_id": Str(targetCo, "id"), "connector_version": Num(targetCo, "version"), "external_id": Str(targetCh, "external_id")}
	dedupe := fmt.Sprintf("issue-notify:%s:%s", Str(srcCh, "id"), Str(c, "id"))
	var inserted string
	err = tx.QueryRow(ctx, "INSERT INTO external_operations(id,kind,subject_id,dedupe_key,target,request) VALUES($1,'notify',$2,$3,$4,$5) ON CONFLICT(dedupe_key) DO NOTHING RETURNING id", opID, Str(c, "id"), dedupe, JSON(target), JSON(request)).Scan(&inserted)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return enqueue(ctx, tx, "dispatch_external", "dispatch:"+opID, Data{"operation_id": opID}, 0)
}

func (s *Service) SchedulePullRequestSummary(ctx context.Context, tx pgx.Tx, a Actor, id string, _ Data) (Data, error) {
	if !a.Has("admin", "developer", "oncall") {
		return nil, Forbidden
	}
	pr, e := s.Get(ctx, tx, a, "pull-requests", id)
	if e != nil {
		return nil, e
	}
	channelID := Str(pr, "channel_id")
	if channelID == "" {
		_ = tx.QueryRow(ctx, `SELECT c.id::text FROM configs c JOIN configs co ON co.id::text=c.data->>'connector_id' AND co.kind='connectors' WHERE c.kind='channels' AND co.data->>'provider'='github' AND LOWER(COALESCE(c.data->>'poll_repository', c.data->>'external_id'))=LOWER($1) ORDER BY (c.data->>'enabled'='true') DESC, c.created_at LIMIT 1`, Str(pr, "repository")).Scan(&channelID)
	}
	if channelID == "" {
		return nil, Fail(409, "channel_missing", "未找到关联的 GitHub 渠道")
	}
	num := int(Num(pr, "number"))
	key := fmt.Sprintf("pr-manual:%s:%d:%s", channelID, num, ID())
	if e := enqueue(ctx, tx, "summarize_pr", key, Data{"channel_id": channelID, "pr_number": num, "stage": "manual", "skip_notify": true}, 0); e != nil {
		return nil, e
	}
	return Data{"status": "queued", "id": id}, nil
}
