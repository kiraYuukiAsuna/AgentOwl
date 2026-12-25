package service

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const sampleLogID = "202612230944572ACFE1395A12345678"
const sampleV2ID = "02179799840123456789000000000000000000ffff00000000"

func mockBytedCLI(t *testing.T, script string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bytedcli"), []byte("#!/bin/sh\n"+script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
}

func expectNoBytedCLI(t *testing.T) {
	t.Helper()
	marker := filepath.Join(t.TempDir(), "called")
	mockBytedCLI(t, `echo called > "`+marker+`"; exit 1`)
	t.Cleanup(func() {
		if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
			t.Error("background operation or LogID chat invoked bytedcli", err)
		}
	})
}

func TestArgosLogID(t *testing.T) {
	for _, sample := range []struct{ question, description, want string }{
		{sampleLogID, "", sampleLogID},
		{"查这个 LogID：" + sampleV2ID + "。", "", sampleV2ID},
		{argosCaseQuestion, "报错：" + sampleLogID + "\n" + sampleLogID, sampleLogID},
		{"继续分析", sampleLogID, ""},
		{"4bf92f3577b34da6a3ce929d0e0e4736", "", ""},
		{"202699990944572ACFE1395A12345678", "", ""},
		{"550e8400-e29b-41d4-a716-446655440000", "", ""},
		{"prefix" + sampleLogID, "", ""},
	} {
		if got, err := argosLogID(sample.question, sample.description); err != nil || got != sample.want {
			t.Fatalf("%s: %q, %v", sample.question, got, err)
		}
	}
	for _, question := range []string{argosCaseQuestion, sampleLogID + "," + sampleV2ID} {
		if _, err := argosLogID(question, ""); err == nil {
			t.Fatalf("expected a single-ID hint for %q", question)
		}
	}
}

func TestManualLogCaseVisibility(t *testing.T) {
	s, admin := testService(t)
	channel := ID()
	dev := Actor{ID: ID(), Role: "developer", ChannelIDs: []string{channel}}
	add := func(owner, source, description string) string {
		t.Helper()
		id := ID()
		_, err := s.DB.Exec(t.Context(), `INSERT INTO cases(id,canonical_case_id,title,created_by,channel_id,description)
			VALUES($1,$1,'private-title',$2,$3,$4)`, id, owner, source, description)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	lookup := func(id string) string {
		t.Helper()
		answer, err := s.manualCaseLinks(t.Context(), dev, id)
		if err != nil || !strings.Contains(answer, manualLogHandoff) || strings.Contains(answer, "private-title") {
			t.Fatal(answer, err)
		}
		return answer
	}
	own := add(dev.ID, "", sampleLogID)
	group := add(admin.ID, channel, "错误"+sampleLogID+"发生")
	hidden := add(admin.ID, "", sampleLogID)
	partial := add(dev.ID, "", sampleLogID+"A")
	answer := lookup(sampleLogID)
	for _, id := range []string{own, group} {
		if !strings.Contains(answer, s.Config.PublicURL+"/cases/"+id) {
			t.Fatal("missing accessible case", answer)
		}
	}
	if strings.Contains(answer, hidden) || strings.Contains(answer, partial) || strings.Contains(lookup(sampleV2ID), "/cases/") {
		t.Fatal("matched an inaccessible case or an incomplete ID")
	}
	for range 6 {
		add(dev.ID, "", sampleLogID)
	}
	if strings.Count(lookup(sampleLogID), "/cases/") != 5 {
		t.Fatal("unbounded results")
	}
}

func TestRetiredLogEvidence(t *testing.T) {
	if rejectLegacyLogEvidence(nil) != nil || rejectLegacyLogEvidence(Data{}) != nil {
		t.Fatal("blocked an operation without a legacy reference")
	}
	if err := rejectLegacyLogEvidence(Data{"scope": "old"}); !strings.Contains(safeError(err), "argos_scope_changed") {
		t.Fatal("accepted retired evidence", err)
	}
}

func TestPendingNotificationWithRetiredLogEvidence(t *testing.T) {
	s, _ := testService(t)
	id := ID()
	if _, err := s.DB.Exec(t.Context(), `INSERT INTO external_operations(id,kind,subject_id,dedupe_key,target,request)
		VALUES($1::uuid,'notify','case',$1::text,'{}','{"argos_ref":{"scope":"old"}}')`, id); err != nil {
		t.Fatal(err)
	}
	if err := s.dispatchExternal(t.Context(), id); !strings.Contains(safeError(err), "argos_scope_changed") {
		t.Fatal("retired notification not rejected", err)
	}
	if supportCount(t, s, "SELECT count(*) FROM external_operations WHERE status='pending'") != 1 {
		t.Fatal("notification was dispatched")
	}
}
