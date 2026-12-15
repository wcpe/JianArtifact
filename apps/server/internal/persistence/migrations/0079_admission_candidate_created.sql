-- 登记时间用于判定同一次启动中未收尾的接收。旧版固定保留七天，按原期限反推。
ALTER TABLE private_admission_candidate ADD COLUMN created_unix INTEGER NOT NULL DEFAULT 0;
-- 私有副本只有在新流程确认发布后才能清扫。旧发布回执不保证含有真实资产号，
-- 统一留空供离线核对。新行用 0 表示尚未清扫，清扫成功后才置 1。
ALTER TABLE private_admission_candidate ADD COLUMN bytes_swept INTEGER DEFAULT 0 CHECK (bytes_swept IN (0, 1));
UPDATE private_admission_candidate
SET created_unix = expires_unix - 604800,
    bytes_swept = CASE WHEN state = 'published' THEN NULL ELSE 0 END;

-- 配额统计与周期回收只需扫描尚未收尾的候选，避免历史记录拖慢每次上传。
CREATE INDEX idx_admission_pending ON private_admission_candidate(repository_id, size_bytes)
    WHERE state IN ('receiving','staged','awaiting_review');
CREATE INDEX idx_admission_receiving ON private_admission_candidate(created_unix)
    WHERE state='receiving';
CREATE INDEX idx_admission_sweep ON private_admission_candidate(created_unix, operation_id)
    WHERE state='published' AND bytes_swept=0 AND published_asset_id>0;
