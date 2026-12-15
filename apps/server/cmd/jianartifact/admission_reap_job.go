package main

import (
	"context"
	"log"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/scheduler"
)

// registerAdmissionReapJob 在没有新上传时也推进中断和过期的候选。
// 首轮在一个间隔后执行，与上传入口共用回收节流。
func registerAdmissionReapJob(sched *scheduler.Scheduler, interval time.Duration, reap func(ctx context.Context) (int, error)) {
	if interval <= 0 || reap == nil {
		return
	}
	sched.Register("admission-reap", interval, func(ctx context.Context) error {
		n, err := reap(ctx)
		if err != nil {
			return err
		}
		if n > 0 {
			log.Printf("私有候选回收完成：推进 %d 条僵尸候选到终态，配额已归还\n", n)
		}
		return nil
	})
}
