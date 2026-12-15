package main

import (
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/scheduler"
)

// 不启动请求处理器，直接触发应用装配的回收作业，避开上传和状态查询的顺带回收。
func TestAdmissionReapJobRetriesWithoutTraffic(t *testing.T) {
	_, app := newSourceTestApplication(t, "maven")
	synctest.Test(t, func(t *testing.T) {
		now := time.Now().Unix()
		_, err := app.db.Exec(`INSERT INTO private_admission_candidate
			(operation_id,object_key,boot_id,repository_id,actor_user_id,session_id,auth_method,account_epoch,
			 origin_request_id,client_ip,proxy_trust,source_trust_version,canonical_path,content_type,state,
			 target_version,created_unix,expires_unix,manifest_version,manifest_digest,blob_hash,size_bytes,staged_event_id)
			VALUES ('upload',?,'previous',1,1,'session','token',1,'request-1','127.0.0.1','direct','1','a.jar',
			        'application/java-archive','receiving',1,?,?,NULL,NULL,NULL,NULL,NULL),
			       ('review',?,'previous',1,1,'session','token',1,'request-2','127.0.0.1','direct','1','b.jar',
			        'application/java-archive','awaiting_review',3,?,?,1,?,?,4096,'sealed')`,
			strings.Repeat("a", 32), now-30, now+3600, strings.Repeat("b", 32), now-604801, now-1,
			"sha256:"+strings.Repeat("c", 64), strings.Repeat("d", 64))
		if err != nil {
			t.Fatal(err)
		}
		assertCandidate := func(op, wantState string, wantVersion int) {
			t.Helper()
			var state string
			var version int
			if err := app.db.QueryRow(`SELECT state,target_version FROM private_admission_candidate WHERE operation_id=?`, op).Scan(&state, &version); err != nil {
				t.Fatalf("读取候选 %s 失败：%v", op, err)
			}
			if state != wantState || version != wantVersion {
				t.Fatalf("候选 %s 为 %s 第 %d 版，期望 %s 第 %d 版", op, state, version, wantState, wantVersion)
			}
		}
		run := func(round int64) scheduler.JobStatus {
			t.Helper()
			if err := app.scheduler.Run("admission-reap"); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			for _, job := range app.scheduler.Status() {
				if job.Name == "admission-reap" {
					if job.Interval != time.Minute || job.Running || job.Runs != round {
						t.Fatalf("第 %d 轮回收的调度状态异常：%+v", round, job)
					}
					return job
				}
			}
			t.Fatal("未找到候选回收作业")
			return scheduler.JobStatus{}
		}

		// 第二条状态更新失败时，前一条也必须回滚，且调度器需记录本轮失败。
		if _, err := app.db.Exec(`CREATE TRIGGER fail_reap BEFORE UPDATE OF state ON private_admission_candidate
			WHEN OLD.operation_id='review' BEGIN SELECT RAISE(ABORT,'reap interrupted'); END`); err != nil {
			t.Fatal(err)
		}
		failed := run(1)
		if failed.Failures != 1 || !strings.Contains(failed.LastError, "reap interrupted") {
			t.Fatalf("未记录注入的回收错误：%+v", failed)
		}
		assertCandidate("upload", "receiving", 1)
		assertCandidate("review", "awaiting_review", 3)

		// 虚拟时钟跨过实际调度间隔，让同一服务实例在没有新上传的情况下重试。
		if _, err := app.db.Exec(`DROP TRIGGER fail_reap`); err != nil {
			t.Fatal(err)
		}
		time.Sleep(failed.Interval)
		retried := run(2)
		if retried.Failures != 1 || retried.LastError != "" {
			t.Fatalf("下一轮回收未恢复：%+v", retried)
		}
		assertCandidate("upload", "rejected", 2)
		assertCandidate("review", "expired", 4)
	})
}
