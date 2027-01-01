package persistence

import (
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
	"strings"
)

// OfflineInventory 在服务停机且已取得独占锁后读取，不创建数据库或执行迁移。
func OfflineInventory(dbPath string) (map[string]int64, int64, error) {
	p := filepath.ToSlash(dbPath)
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	dsn := url.URL{Scheme: "file", Path: p, RawQuery: "mode=ro"}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, 0, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	var epoch int64
	var state string
	var pending int
	if err = db.QueryRow(`SELECT state,security_epoch,
 (SELECT COUNT(*) FROM asset_mutation WHERE status NOT IN ('completed','rolled_back'))
 FROM recovery_gate WHERE row_id=1`).Scan(&state, &epoch, &pending); err != nil {
		return nil, 0, err
	}
	if state != "normal" || pending != 0 {
		return nil, 0, errors.New("恢复隔离或资产变更尚未完成，请先完成恢复")
	}
	rows, err := db.Query(`SELECT blob_hash,size FROM asset UNION ALL
 SELECT blob_hash,size FROM asset_trash WHERE status='staged' UNION ALL
 SELECT CASE WHEN digest LIKE 'sha256:%' THEN substr(digest,8) ELSE digest END, size_bytes
 FROM evidence_hold WHERE state='active' AND byte_state='present'`)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	refs := map[string]int64{}
	for rows.Next() {
		var h string
		var size int64
		if err = rows.Scan(&h, &size); err != nil {
			return nil, 0, err
		}
		if old, ok := refs[h]; size < 0 || ok && old != size {
			return nil, 0, errors.New("引用的制品大小无效或相互冲突")
		}
		refs[h] = size
	}
	return refs, epoch, rows.Err()
}
