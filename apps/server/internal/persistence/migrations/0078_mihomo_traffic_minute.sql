-- 0078：受管 mihomo 出站代理的流量分钟采样表 mihomo_traffic_minute
-- 引入版本：未开窗
-- 影响：新增表 mihomo_traffic_minute 与索引 idx_mihomo_traffic_proxy_bucket；不改动任何既有表
-- 数据处理：无历史回填——新表从本迁移生效时刻起才开始积累，不伪造历史
-- 回滚：不支持 down migration；DROP TABLE mihomo_traffic_minute 与
--       DROP INDEX idx_mihomo_traffic_proxy_bucket 即回到迁移前结构，
--       不影响任何既有功能（本表只承载新增的观测数据）
-- 相关：全局出站代理池（设计说明见 docs/ARCHITECTURE.md 的「出站代理池」一节）、
--       storage-cleanup 周期作业（本表保留 30 天）
--
-- 背景：受管 mihomo 的 /connections 只给出**自进程启动以来**的累计字节数。
-- 进程重启就归零、且没有时间维度，无法回答「过去一小时这个节点走了多少流量」
-- 「哪个时段最忙」。本表把累计值的**增量**按分钟落盘，形成可回看的时间序列。
--
-- 为什么存增量而不存累计值：
--   累计值会被进程重启清零，序列上出现断崖，画成折线是「掉到 0 又爬升」的假象。
--   增量在采样时用「本次累计 - 上次累计」算好再落库，重启后差值自然从 0 重新累计，
--   曲线语义保持「这一分钟走了多少流量」，不因重启而失真。
--   代价是两次采样之间发生重启会丢失该间隔的增量（差额为负时按 0 处理），
--   这是可接受的：它只会让那一个桶偏小，不会造出不存在的流量。
--
-- 列口径：
--   - upload_bytes / download_bytes 是该分钟桶内的**增量**（不是累计）。
--   - samples 是该桶内的采样次数，用于判断数据是否稀疏（例如进程只运行了 10 秒）。
--   - 只对 kind='mihomo' 的代理采样：http/socks5 代理不提供管理 API，无从取数。
--     这一点由服务端在采样入口保证，不靠本表约束（表只存事实）。
CREATE TABLE IF NOT EXISTS mihomo_traffic_minute (
    bucket_start   INTEGER NOT NULL,           -- 分钟桶起点（Unix 秒，整除 60）
    outbound_proxy_id INTEGER NOT NULL,        -- 出站代理 ID；代理删除后本行随清理滞回
    upload_bytes   INTEGER NOT NULL DEFAULT 0, -- 本桶上传增量
    download_bytes INTEGER NOT NULL DEFAULT 0, -- 本桶下载增量
    samples        INTEGER NOT NULL DEFAULT 0, -- 本桶采样次数
    PRIMARY KEY (bucket_start, outbound_proxy_id)
);

CREATE INDEX IF NOT EXISTS idx_mihomo_traffic_proxy_bucket
    ON mihomo_traffic_minute (outbound_proxy_id, bucket_start);
