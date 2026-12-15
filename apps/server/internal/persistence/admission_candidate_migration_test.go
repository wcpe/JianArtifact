package persistence

import (
	"fmt"
	"testing"
)

// 从真实旧表升级，保留各状态的操作号、封存清单、裁决和关联扫描记录。
func TestAdmissionCandidateMigrationFrom0078(t *testing.T) {
	db := openTestDB(t)
	if err := db.ensureMigrationTable(); err != nil {
		t.Fatal(err)
	}
	files, err := migrationFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		version := migrationVersion(file)
		if version > "0078" {
			break
		}
		if err := db.applyMigration(file, version); err != nil {
			t.Fatal(err)
		}
	}
	if version, err := db.CurrentVersion(); err != nil || version != "0078" {
		t.Fatalf("旧库版本 = %q，期望 0078，错误 %v", version, err)
	}

	read := func(op string) map[string]any {
		t.Helper()
		row := make(map[string]any)
		if err := db.QueryRowx(`SELECT * FROM private_admission_candidate WHERE operation_id=?`, op).MapScan(row); err != nil {
			t.Fatalf("读取候选 %s 失败：%v", op, err)
		}
		return row
	}
	want := make(map[string]map[string]any)
	for i, c := range []struct {
		op, state string
		version   int
		assetID   any
	}{
		{"upload", "receiving", 1, nil},
		{"sealed", "staged", 2, nil},
		{"review", "awaiting_review", 3, nil},
		{"published", "published", 4, 73},
		{"legacy-zero", "published", 3, 0},
		{"denied", "rejected", 4, nil},
		{"expired", "expired", 3, nil},
	} {
		created := int64(1_700_000_000 + i*3600)
		insertMigrationCandidate(t, db, c.op, c.state, c.version, c.assetID, created)
		row := read(c.op)
		row["created_unix"] = created
		row["bytes_swept"] = int64(0)
		if c.state == "published" {
			// 无论旧回执有没有真实资产号，都不能据此删除私有副本。
			row["bytes_swept"] = nil
		}
		want[c.op] = row
	}
	if _, err := db.Exec(`INSERT INTO admission_scan_job
		(job_id,operation_id,manifest_version,engine,engine_version,rules_version,parser_profile_version,
		 state,next_run_at_unix,verdict,created_unix,updated_unix)
		VALUES ('scan','published',1,'static','1','1','1','completed',0,'approved',1700010801,1700010802)`); err != nil {
		t.Fatal(err)
	}

	migrateAndCheck := func() {
		t.Helper()
		if err := db.Migrate(); err != nil {
			t.Fatal(err)
		}
		if applied, err := db.appliedVersions(); err != nil || !applied["0079"] {
			t.Fatalf("未登记 0079 迁移，错误 %v", err)
		}
		var count int
		if err := db.Get(&count, `SELECT COUNT(*) FROM private_admission_candidate`); err != nil || count != len(want) {
			t.Fatalf("候选数 = %d，期望 %d，错误 %v", count, len(want), err)
		}
		for op, expected := range want {
			got := read(op)
			for column, value := range expected {
				if actual, ok := got[column]; !ok || actual != value {
					t.Errorf("候选 %s 的 %s = %v，列存在 %t，期望 %v", op, column, actual, ok, value)
				}
			}
		}
		if err := db.Get(&count, `SELECT COUNT(*) FROM admission_scan_job WHERE job_id='scan'
			AND operation_id='published' AND state='completed' AND verdict='approved'`); err != nil || count != 1 {
			t.Fatalf("旧发布记录的扫描结果丢失，错误 %v", err)
		}
	}
	migrateAndCheck()

	// 新发布默认可清扫。重复启动不得重置清扫进度，也不得按旧寿命覆盖已记录的创建时间。
	insertMigrationCandidate(t, db, "new", "published", 3, 74, 1_800_000_000)
	if swept := read("new")["bytes_swept"]; swept != int64(0) {
		t.Fatalf("新发布的默认清扫标记 = %v，期望 0", swept)
	}
	if _, err := db.Exec(`UPDATE private_admission_candidate SET created_unix=1800000123, bytes_swept=1 WHERE operation_id='new'`); err != nil {
		t.Fatal(err)
	}
	want["new"] = read("new")
	migrateAndCheck()
}

// 只写旧表已有的字段，接收中尚无清单，封存后的记录具备完整摘要和事件号。
func insertMigrationCandidate(t *testing.T, db *DB, op, state string, version int, assetID any, created int64) {
	t.Helper()
	var manifest, digest, hash, size, event any
	if state != "receiving" {
		manifest, digest, hash = 1, fmt.Sprintf("sha256:%064x", created), fmt.Sprintf("%064x", created)
		size, event = 4096, "sealed-"+op
	}
	code := ""
	if state == "rejected" {
		code = "manual_reject"
	}
	_, err := db.Exec(`INSERT INTO private_admission_candidate
		(operation_id,object_key,boot_id,repository_id,actor_user_id,session_id,auth_method,account_epoch,
		 origin_request_id,client_ip,proxy_trust,source_trust_version,canonical_path,content_type,state,target_version,
		 manifest_version,manifest_digest,blob_hash,size_bytes,staged_event_id,error_code,expires_unix,published_asset_id)
		VALUES (?,?,'previous',2,3,'session','token',1,?,'127.0.0.1','direct','1',?,'application/java-archive',?,?,?,?,?,?,?,?,?,?)`,
		op, fmt.Sprintf("%032x", created), "request-"+op, "org/example/"+op+".jar", state, version,
		manifest, digest, hash, size, event, code, created+7*24*60*60, assetID)
	if err != nil {
		t.Fatalf("登记 %s 候选失败：%v", op, err)
	}
}
