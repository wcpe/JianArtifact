package domain_test

import (
	"testing"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// 验证配额读取拒绝非正值，写入保留审计变更且不参与节点复制。
func TestAdmissionPendingCount仅在本节点保存正整数(t *testing.T) {
	t.Parallel()
	settings := repository.NewSettingRepo(newTestDB(t))
	svc := domain.NewSettingService(settings)
	rec := &recordingRecorder{}
	svc.SetChangeRecorder(rec)
	for _, item := range []struct {
		key string
		get func() (int64, bool)
	}{
		{domain.SettingKeyAdmissionRepoPendingCount, svc.AdmissionRepoPendingCount},
		{domain.SettingKeyAdmissionTotalPendingCount, svc.AdmissionTotalPendingCount},
	} {
		if _, ok := item.get(); ok {
			t.Fatalf("缺失的 %s 不应生效", item.key)
		}
		// 表中已有的异常大值也必须受设置页上限约束。
		if err := settings.Set(item.key, "1000001"); err != nil {
			t.Fatal(err)
		}
		if n, ok := item.get(); !ok || n != 1_000_000 {
			t.Fatalf("%s 超限值读取为 %d/%v，期望夹到 1000000", item.key, n, ok)
		}
		for _, raw := range []string{"abc", "-1", "0"} {
			if err := settings.Set(item.key, raw); err != nil {
				t.Fatal(err)
			}
			if _, ok := item.get(); ok {
				t.Fatalf("非法值 %s=%q 不应生效", item.key, raw)
			}
		}
	}
	repo, total := int64(8), int64(64)
	changes, err := svc.UpdateSettingsWithChanges(domain.SettingsUpdate{
		AdmissionRepoPendingCount: &repo, AdmissionTotalPendingCount: &total,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(changes) != 2 || changes[0] != (domain.SettingChange{Key: "admission_repo_pending_count", Old: "0", New: "8"}) ||
		changes[1] != (domain.SettingChange{Key: "admission_total_pending_count", Old: "0", New: "64"}) {
		t.Fatalf("配额审计变更不符：%+v", changes)
	}
	if len(rec.records) != 0 {
		t.Fatalf("节点本地配额不应产生复制记录：%+v", rec.records)
	}
}

// 零值服务也要能从默认快照一次性完成首次更新，不能反复重试。
func TestAdmissionPendingCount零值服务首次更新返回(t *testing.T) {
	var svc domain.AdmissionService
	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.SetPendingCountLimits(7, 8)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("零值服务首次更新配额应正常返回")
	}
}

func TestOriginTokenGuardRoundTrip(t *testing.T) {
	t.Parallel()
	db := newTestDB(t)
	svc := domain.NewSettingService(repository.NewSettingRepo(db))

	enabled, header, value := svc.OriginTokenGuard()
	if enabled || header != "" || value != "" {
		t.Fatalf("初始应为空：%v/%q/%q", enabled, header, value)
	}

	if err := svc.SetOriginTokenGuard(true, "X-Jian-Origin-Token", "tok-0123456789abcdef"); err != nil {
		t.Fatalf("写入：%v", err)
	}
	enabled, header, value = svc.OriginTokenGuard()
	if !enabled || header != "X-Jian-Origin-Token" || value != "tok-0123456789abcdef" {
		t.Fatalf("回读不符：%v/%q/%q", enabled, header, value)
	}

	if err := svc.SetOriginTokenGuard(false, "", ""); err != nil {
		t.Fatalf("关闭：%v", err)
	}
	enabled, _, _ = svc.OriginTokenGuard()
	if enabled {
		t.Fatal("关闭后应为 false")
	}
}
