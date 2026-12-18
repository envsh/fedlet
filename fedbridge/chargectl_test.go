package main

import (
	"testing"

	"github.com/envsh/fedlet/fbprotocols/chargectl"
)

func TestChargectlWindowSettings(t *testing.T) {
	t.Cleanup(func() { _ = chargectl.SetThresholds(chargectl.DefaultPauseAt, chargectl.DefaultResumeAt) })

	if snap := mscfgExtraSnapshot(nil); snap["chargectl-pause-at"] != "75" || snap["chargectl-resume-at"] != "30" {
		t.Fatalf("defaults: %v", snap)
	}

	// 非法:非整数 / 越界 / 回滞倒置 —— verify 必须拒绝且带提示。
	for _, in := range []map[string]string{
		{"chargectl-pause-at": "abc"},
		{"chargectl-pause-at": "0"},
		{"chargectl-pause-at": "150"},
		{"chargectl-resume-at": "-1"},
		{"chargectl-pause-at": "40", "chargectl-resume-at": "80"},
	} {
		if _, err := mscfgExtraVerify(in, mscfgExtraSnapshot(in)); err == nil {
			t.Errorf("%v: want rejection", in)
		}
	}

	// 合法:80/40 通过整体校验并热应用。
	upd := map[string]string{"chargectl-pause-at": "80", "chargectl-resume-at": "40"}
	if bad, err := mscfgExtraVerify(upd, mscfgExtraSnapshot(upd)); err != nil {
		t.Fatalf("valid window rejected (%s): %v", bad, err)
	}
	mscfgExtraApply(mscfgExtraSnapshot(upd))
	if p, r := chargectl.Thresholds(); p != 80 || r != 40 {
		t.Fatalf("Thresholds=%d/%d, want 80/40", p, r)
	}
}

func TestBatctlHotReload(t *testing.T) {
	called := 0
	registerFlagApply("test-hot", func(vals map[string]string) error { called++; return nil })
	applyLive(map[string]string{"test-hot": "1"})
	if called != 1 {
		t.Fatalf("hook called %d times, want 1", called)
	}
	if got := mscfgApplies("test-hot"); got != "hot" {
		t.Fatalf("applies = %q, want hot", got)
	}
}
