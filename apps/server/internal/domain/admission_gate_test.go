package domain

import (
	"context"
	"testing"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/config"
)

// 默认容量按多模块 SNAPSHOT 发布的并发洪峰（实测 20~30 个并发 PUT）校准，
// 不再是会把整条构建打成 503 的个位数；满闸默认先等而不是立即失败。
func TestAdmissionGateDefaults(t *testing.T) {
	svc, _, _ := newAdmissionReapHarness(t)
	if got := cap(svc.intake); got != config.DefaultAdmissionIntakeConcurrency {
		t.Fatalf("接收闸门容量=%d，期望=%d", got, config.DefaultAdmissionIntakeConcurrency)
	}
	if got := cap(svc.verification); got != config.DefaultAdmissionVerificationConcurrency {
		t.Fatalf("核验闸门容量=%d，期望=%d", got, config.DefaultAdmissionVerificationConcurrency)
	}
	want := time.Duration(config.DefaultAdmissionWaitMaxMS) * time.Millisecond
	if got := time.Duration(svc.gateWaitMaxNS.Load()); got != want {
		t.Fatalf("默认等待上限=%s，期望=%s", got, want)
	}
}

func TestSetGateLimits(t *testing.T) {
	svc, _, _ := newAdmissionReapHarness(t)
	svc.SetGateLimits(3, 1, 250*time.Millisecond)
	if cap(svc.intake) != 3 || cap(svc.verification) != 1 {
		t.Fatalf("容量未生效：intake=%d verification=%d", cap(svc.intake), cap(svc.verification))
	}
	if got := time.Duration(svc.gateWaitMaxNS.Load()); got != 250*time.Millisecond {
		t.Fatalf("等待上限=%s，期望=250ms", got)
	}
	// 非正容量与负等待保持当前值，避免把闸门改成「谁也进不来」。
	svc.SetGateLimits(0, -1, -time.Second)
	if cap(svc.intake) != 3 || cap(svc.verification) != 1 {
		t.Fatalf("非正容量不应改写：intake=%d verification=%d", cap(svc.intake), cap(svc.verification))
	}
	if got := time.Duration(svc.gateWaitMaxNS.Load()); got != 250*time.Millisecond {
		t.Fatalf("负等待不应改写：%s", got)
	}
	// 等待 0 是「不等、立即失败」的有效取值。
	svc.SetGateLimits(0, 0, 0)
	if got := svc.gateWaitMaxNS.Load(); got != 0 {
		t.Fatalf("等待 0 应生效，实际=%d", got)
	}
}

func TestAcquireGate(t *testing.T) {
	gate := func(wait time.Duration) *AdmissionService {
		svc := &AdmissionService{}
		svc.gateWaitMaxNS.Store(int64(wait))
		return svc
	}
	t.Run("有空位立即取得", func(t *testing.T) {
		slots := make(chan struct{}, 2)
		if !gate(time.Second).acquireGate(context.Background(), slots) {
			t.Fatal("有空位应立即取得")
		}
		if len(slots) != 1 {
			t.Fatalf("应占用一个名额，实际占用=%d", len(slots))
		}
	})
	t.Run("满闸等待后取得", func(t *testing.T) {
		slots := make(chan struct{}, 1)
		slots <- struct{}{}
		go func() {
			time.Sleep(50 * time.Millisecond)
			<-slots
		}()
		if !gate(3*time.Second).acquireGate(context.Background(), slots) {
			t.Fatal("名额释放后应取得")
		}
	})
	t.Run("等待预算用尽返回失败", func(t *testing.T) {
		slots := make(chan struct{}, 1)
		slots <- struct{}{}
		start := time.Now()
		if gate(40*time.Millisecond).acquireGate(context.Background(), slots) {
			t.Fatal("预算用尽应返回失败")
		}
		if elapsed := time.Since(start); elapsed < 40*time.Millisecond {
			t.Fatalf("应等满预算，实际只等了 %s", elapsed)
		}
	})
	t.Run("零等待立即失败", func(t *testing.T) {
		slots := make(chan struct{}, 1)
		slots <- struct{}{}
		start := time.Now()
		if gate(0).acquireGate(context.Background(), slots) {
			t.Fatal("零等待不应取得名额")
		}
		if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
			t.Fatalf("零等待应立即返回，实际耗时 %s", elapsed)
		}
	})
	t.Run("调用方取消返回失败", func(t *testing.T) {
		slots := make(chan struct{}, 1)
		slots <- struct{}{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		start := time.Now()
		if gate(5*time.Second).acquireGate(ctx, slots) {
			t.Fatal("取消后不应取得名额")
		}
		if elapsed := time.Since(start); elapsed > time.Second {
			t.Fatalf("取消应尽快返回，实际耗时 %s", elapsed)
		}
	})
}
