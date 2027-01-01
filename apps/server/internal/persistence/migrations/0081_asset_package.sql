-- 资产为真源。投影只存不可变的坐标字段，时间、大小、摘要从同一快照读取。
CREATE TABLE asset_package (
    asset_id INTEGER PRIMARY KEY REFERENCES asset(id) ON DELETE CASCADE,
    repo_id INTEGER NOT NULL,
    kind TEXT NOT NULL,
    coordinate TEXT NOT NULL,
    version TEXT NOT NULL
);
CREATE INDEX asset_package_key ON asset_package(kind, coordinate, repo_id, version);
CREATE INDEX asset_package_repo ON asset_package(repo_id, kind, coordinate, version);

-- 首页读取按仓库聚合的包头，包成员和包头总在同一写事务内变更。
CREATE TABLE asset_package_head (
    repo_id INTEGER NOT NULL REFERENCES repository(id) ON DELETE CASCADE,
    kind TEXT NOT NULL,
    coordinate TEXT NOT NULL,
    files INTEGER NOT NULL,
    versions INTEGER NOT NULL,
    latest TEXT NOT NULL,
    PRIMARY KEY(repo_id,kind,coordinate)
) WITHOUT ROWID;
CREATE INDEX asset_package_recent ON asset_package_head(latest DESC,coordinate,kind,repo_id);
CREATE INDEX asset_package_name ON asset_package_head(coordinate,kind,repo_id);

-- 复用可恢复的回填水位；升级事务只建空表，不在启动时同步扫描制品。
UPDATE search_index_state SET completed_at=NULL, last_id=0, total_rows=0, updated_at=datetime('now') WHERE id=1;
