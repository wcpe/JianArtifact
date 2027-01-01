package recovery

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/jmoiron/sqlx"
)

// Snapshot 在同一只读事务内计算安全相关状态摘要，覆盖尚未接入水位递增的写路径。
// 仅输出摘要，不把凭据和因子材料写入挑战文件。
func Snapshot(path string) (Ticket, error) {
	var t Ticket
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() {
		return t, ErrProof
	}
	file := filepath.ToSlash(path)
	if !strings.HasPrefix(file, "/") {
		file = "/" + file
	}
	dsn := url.URL{Scheme: "file", Path: file, RawQuery: "mode=ro"}
	db, err := sqlx.Open("sqlite", dsn.String())
	if err != nil {
		return t, err
	}
	defer db.Close()
	tx, err := db.BeginTxx(context.Background(), nil)
	if err != nil {
		return t, err
	}
	defer func() { _ = tx.Rollback() }()
	if err = tx.Get(&t.Watermark, "SELECT version FROM security_state_watermark WHERE row_id=1"); err != nil {
		return t, err
	}
	if err = tx.Get(&t.Epoch, "SELECT security_epoch FROM recovery_gate WHERE row_id=1 AND state='normal'"); err != nil {
		return t, err
	}
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, table := range []string{"user", "api_token", "acl", "user_group", "user_group_member", "repository", "repository_alias", "publish_policy", "security_totp_factor", "security_recovery_code", "security_qq_binding", "incident_restriction", "evidence_hold", "security_state_watermark"} {
		// 表名由固定集合给出。以列序号排序，兼容复合主键和无 rowid 的表。
		var count int
		if err = tx.Get(&count, "SELECT count(*) FROM pragma_table_info(?)", table); err != nil || count == 0 {
			return t, ErrProof
		}
		order := make([]string, count)
		for i := range order {
			order[i] = fmt.Sprint(i + 1)
		}
		rows, e := tx.Queryx("SELECT * FROM " + table + " ORDER BY " + strings.Join(order, ","))
		if e != nil {
			return t, e
		}
		if e = enc.Encode(table); e != nil {
			_ = rows.Close()
			return t, e
		}
		for rows.Next() {
			row, rerr := rows.SliceScan()
			if rerr != nil {
				_ = rows.Close()
				return t, rerr
			}
			if e = enc.Encode(row); e != nil {
				_ = rows.Close()
				return t, e
			}
		}
		if e = rows.Err(); e != nil {
			return t, e
		}
		if e = rows.Close(); e != nil {
			return t, e
		}
	}
	t.StateSHA256 = hex.EncodeToString(h.Sum(nil))
	return t, tx.Commit()
}
