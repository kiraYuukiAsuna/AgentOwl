package service

import (
	"agentowl/backend/internal/runner"
	"context"
)

func (s *Service) recordTaskInputReceipts(ctx context.Context, q DB, spec runner.RunSpec, remote runner.Run) error {
	if spec.TaskInputProtocol == 0 {
		return nil
	}
	if remote.RunID != spec.RunID || remote.SpecDigest == "" {
		return Fail(422, "invalid_receipt", "执行回执不匹配")
	}
	for _, receipt := range remote.Result.InputReceipts {
		found := false
		for _, in := range spec.TaskInputs {
			if in.ID == receipt.InputID && in.Digest == receipt.Digest {
				found = true
			}
		}
		if !found || !contains([]string{"delivered", "included"}, receipt.Phase) {
			return Fail(422, "invalid_receipt", "输入回执无效")
		}
		if receipt.Phase == "included" {
			if _, e := runner.TaskInputPage(spec.TaskInputs, receipt.InputID, receipt.PartID); e != nil {
				return e
			}
		} else if receipt.PartID != "all" {
			return Fail(422, "invalid_receipt", "送达回执无效")
		}
		if _, e := q.Exec(ctx, `INSERT INTO run_input_receipts(run_id,input_id,phase,content_digest,part_id) VALUES($1,$2,$3,$4,$5) ON CONFLICT DO NOTHING`, spec.RunID, receipt.InputID, receipt.Phase, receipt.Digest, receipt.PartID); e != nil {
			return e
		}
	}
	return nil
}
