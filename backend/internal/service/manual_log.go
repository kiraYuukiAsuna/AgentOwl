package service

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const argosCaseQuestion = "排查问题描述中的 LogID"
const manualLogHandoff = "本次未读取实时日志。如需查日志，请在 [Argos](https://cloud.bytedance.net/argos) 使用本人获准的身份查询，再将脱敏后的错误片段贴到对话里。"

var argosID = regexp.MustCompile(`\b(?:20[0-9]{12}[a-fA-F0-9]{16,50}|02[0-9]{10}[a-zA-Z0-9]{18,80})\b`)

func argosLogID(question, description string) (string, error) {
	text := question
	if question == argosCaseQuestion {
		text = description
	}
	first := ""
	for _, match := range argosID.FindAllString(text, -1) {
		if strings.HasPrefix(match, "20") {
			if _, err := time.Parse("20060102150405", match[:14]); err != nil {
				continue
			}
		}
		if first != "" && first != match {
			return "", Fail(422, "argos_logid", "有多个 LogID，请单独发送要排查的一个")
		}
		first = match
	}
	if first == "" && question == argosCaseQuestion {
		return "", Fail(422, "argos_logid", "问题描述中没有可识别的 LogID，请直接粘贴原始 LogID")
	}
	return first, nil
}

func (s *Service) manualCaseLinks(ctx context.Context, a Actor, logID string) (string, error) {
	args := []any{logID}
	filter := caseWhere("c", a, &args)
	matches, err := many(ctx, s.DB, `SELECT jsonb_build_object('id',c.id) FROM cases c WHERE `+filter+`
		AND (c.title||' '||c.description||' '||c.summary) COLLATE "C" ~ ('\m'||$1::text||'\M')
		ORDER BY c.updated_at DESC,c.id DESC LIMIT 5`, args...)
	if err != nil {
		return "", err
	}
	if len(matches) == 0 {
		return "没有在你可查看的问题中找到这个 LogID；这不代表日志不存在。\n\n" + manualLogHandoff, nil
	}
	links := make([]string, 0, len(matches))
	for index, c := range matches {
		links = append(links, fmt.Sprintf("[关联问题 %d](%s/cases/%s)", index+1, strings.TrimRight(s.Config.PublicURL, "/"), Str(c, "id")))
	}
	return "以下可见问题提到了这个 LogID：" + strings.Join(links, "、") + "。可打开问题继续分析。\n\n" + manualLogHandoff, nil
}

func rejectLegacyLogEvidence(ref Data) error {
	if len(ref) != 0 {
		return Fail(409, "argos_scope_changed", "旧的自动日志证据已停用，请重新生成后再执行")
	}
	return nil
}
