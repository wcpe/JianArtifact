package domain

import (
	"testing"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// 本文件钉住 mihomo 流量分钟桶的保留策略：
//   - 保留 30 天，由 storage-cleanup 作业**顺带裁剪**（不新增作业）；
//   - 裁剪只针对 mihomo_traffic_minute，不波及 host_metric_minute 等同类分钟表。
//
// 走完整的 StorageCleanupService.Run 而不是单独调 PurgeTrafficBefore：
// 「顺带」本身就是需求，只测单表时装配漏接这一步也全绿。
func TestStorageCleanupPrunesMihomoTrafficOnly(t *testing.T) {
	fixture := newStorageCleanupFixture(t, StorageCleanupOptions{})
	trafficRepo := repository.NewMihomoTrafficRepo(fixture.db)
	fixture.clean.SetMihomoTrafficRepo(trafficRepo)

	// 桶起点按分钟对齐（仓储与端点都按分钟落盘）。
	align := func(d time.Duration) int64 { return fixture.now.Add(d).Unix() / 60 * 60 }
	expired := align(-31 * 24 * time.Hour)
	fresh := align(-29 * 24 * time.Hour)
	for _, bucket := range []int64{expired, fresh} {
		if err := trafficRepo.AddTraffic([]repository.MihomoTrafficBucket{{
			BucketStart: bucket, OutboundProxyID: 1, UploadBytes: 100, DownloadBytes: 200, Samples: 1,
		}}); err != nil {
			t.Fatalf("写入流量采样：%v", err)
		}
	}
	// 另造一行同样超期的 host_metric_minute：清理不得波及它。
	if _, err := fixture.db.Exec(`INSERT INTO host_metric_minute (bucket_start, host_state, network_state, process_state, readiness_state)
		VALUES (?, 'ok', 'ok', 'ok', 'ok')`, time.Unix(expired, 0).UTC().Format("2006-01-02 15:04:05")); err != nil {
		t.Fatalf("插入主机样本：%v", err)
	}

	result, err := fixture.clean.Run()
	if err != nil {
		t.Fatalf("执行清理：%v", err)
	}
	if result.MihomoTraffic != 1 {
		t.Fatalf("应清理 1 行超期流量采样，实际 %d", result.MihomoTraffic)
	}
	// 未超期的那一行必须还在，且增量未被改动。
	// ListTraffic 的区间是左闭右开（bucket_start >= from AND < to），故上界要跨过一个桶。
	remaining, err := trafficRepo.ListTraffic(1, fresh, fresh+60)
	if err != nil {
		t.Fatalf("清理后读取流量：%v", err)
	}
	if len(remaining) != 1 || remaining[0].UploadBytes != 100 || remaining[0].DownloadBytes != 200 {
		t.Fatalf("未超期的流量采样必须原样保留：%+v", remaining)
	}
	// 其它分钟表不得被误删。
	var hostRows int
	if err := fixture.db.QueryRow(`SELECT COUNT(*) FROM host_metric_minute`).Scan(&hostRows); err != nil {
		t.Fatalf("统计主机样本：%v", err)
	}
	if hostRows != 1 {
		t.Fatalf("清理不得误删 host_metric_minute，现存 %d 行", hostRows)
	}
	// 未接线清理入口时该步骤是空操作（不 panic、不报错）。
	unwired := NewStorageCleanupService(fixture.meta, fixture.svc, fixture.blobs, StorageCleanupOptions{})
	unwired.now = func() time.Time { return fixture.now }
	plain, err := unwired.Run()
	if err != nil {
		t.Fatalf("未接线流量清理时应无错误：%v", err)
	}
	if plain.MihomoTraffic != 0 {
		t.Fatalf("未接线时不应清理任何行，实际 %d", plain.MihomoTraffic)
	}
}
