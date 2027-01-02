-- 仅保存实际仓库路径与摘要决定。待核准内容不能通过该表读取。
CREATE TABLE content_pin (
    repository_id INTEGER NOT NULL REFERENCES repository(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    digest TEXT NOT NULL CHECK(length(digest)=64),
    size INTEGER NOT NULL CHECK(size>=0),
    PRIMARY KEY(repository_id,path)
);
CREATE TABLE pending_pin (
    repository_id INTEGER NOT NULL REFERENCES repository(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    digest TEXT NOT NULL CHECK(length(digest)=64),
    size INTEGER NOT NULL CHECK(size>=0),
    approved INTEGER NOT NULL DEFAULT 0 CHECK(approved IN (0,1)),
    observed INTEGER NOT NULL,
    PRIMARY KEY(repository_id,path)
);