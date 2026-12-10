package repository

import (
	"fmt"

	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
)

// MihomoTrafficBucket 是 mihomo_traffic_minute 的一行（分钟桶）。
// UploadBytes / DownloadBytes 是**该分钟内的增量**，不是累计值——
// 理由见迁移文件 0078 的注释（累计值会被进程重启清零，画成折线是假象）。
type MihomoTrafficBucket struct {
	BucketStart     int64 `db:"bucket_start" json:"bucketStart"`
	OutboundProxyID int64 `db:"outbound_proxy_id" json:"outboundProxyId"`
	UploadBytes     int64 `db:"upload_bytes" json:"uploadBytes"`
	DownloadBytes   int64 `db:"download_bytes" json:"downloadBytes"`
	Samples         int64 `db:"samples" json:"samples"`
}

// MihomoTrafficRepo 读写受管 mihomo 的流量分钟采样。
type MihomoTrafficRepo struct {
	db *persistence.DB
}

// NewMihomoTrafficRepo 构造仓储。
func NewMihomoTrafficRepo(db *persistence.DB) *MihomoTrafficRepo {
	return &MihomoTrafficRepo{db: db}
}

// AddTraffic 把一批（已按桶聚合的）增量累加进对应分钟桶。
//
// 用 UPSERT 累加而不是覆盖：同一分钟内会有多次采样（见采样器间隔），
// 覆盖会丢掉先前那几次的增量。负增量在调用方已按 0 处理，这里再挡一次——
// 负数入库会让趋势图出现「倒吸流量」的诡异曲线。
func (r *MihomoTrafficRepo) AddTraffic(buckets []MihomoTrafficBucket) error {
	if len(buckets) == 0 {
		return nil
	}
	for _, b := range buckets {
		if b.OutboundProxyID <= 0 {
			return fmt.Errorf("流量增量缺少出站代理 ID")
		}
		if b.UploadBytes < 0 || b.DownloadBytes < 0 {
			return fmt.Errorf("流量增量不得为负：up=%d down=%d", b.UploadBytes, b.DownloadBytes)
		}
		if b.Samples <= 0 {
			return fmt.Errorf("流量增量采样数必须为正")
		}
	}
	tx, err := r.db.Beginx()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, b := range buckets {
		if _, err := tx.Exec(`INSERT INTO mihomo_traffic_minute
			(bucket_start, outbound_proxy_id, upload_bytes, download_bytes, samples)
			VALUES (?, ?, ?, ?, ?)
			ON CONFLICT(bucket_start, outbound_proxy_id) DO UPDATE SET
			upload_bytes = upload_bytes + excluded.upload_bytes,
			download_bytes = download_bytes + excluded.download_bytes,
			samples = samples + excluded.samples`,
			b.BucketStart, b.OutboundProxyID, b.UploadBytes, b.DownloadBytes, b.Samples); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ListTraffic 返回某代理在 [from, to) 内的分钟桶，按时间升序。
// from/to 为 Unix 秒；调用方负责把时间对齐到分钟边界。
func (r *MihomoTrafficRepo) ListTraffic(proxyID int64, from, to int64) ([]MihomoTrafficBucket, error) {
	var out []MihomoTrafficBucket
	if err := r.db.Select(&out, `SELECT bucket_start, outbound_proxy_id, upload_bytes, download_bytes, samples
		FROM mihomo_traffic_minute
		WHERE outbound_proxy_id = ? AND bucket_start >= ? AND bucket_start < ?
		ORDER BY bucket_start ASC`, proxyID, from, to); err != nil {
		return nil, err
	}
	return out, nil
}

// PurgeTrafficBefore 删除早于 cutoff 的采样行，返回删除行数。
// 由既有 storage-cleanup 作业调用，保留窗口与 upstream_health_minute 一致（30 天）。
//
// nil 接收器返回 0：与 PruneUpstreamHealth 等同类实现保持一致，
// 让「没装配该表」的部署不会因为一次误调用就 panic。
func (r *MihomoTrafficRepo) PurgeTrafficBefore(cutoff int64) (int64, error) {
	if r == nil {
		return 0, nil
	}
	res, err := r.db.Exec(`DELETE FROM mihomo_traffic_minute WHERE bucket_start < ?`, cutoff)
	if err != nil {
		// 带表名包装：清理作业的聚合日志里只有裸 SQL 错误时，看不出是哪张表失败的。
		return 0, fmt.Errorf("清理 mihomo_traffic_minute：%w", err)
	}
	return res.RowsAffected()
}
