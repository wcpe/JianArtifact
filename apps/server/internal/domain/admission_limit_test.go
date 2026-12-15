package domain_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/domain"
)

// TestAdmissionLimitErrorWording 钉住超限错误的两件事：
// 一是必须说清是「条数」还是「字节」、是单仓还是全实例，并带上当前值与上限——
// 线上曾因为只报「私有暂存容量已满」，把排查带向「文件太大」和「权限不足」两个错误方向；
// 二是 errors.Is 对归类哨兵 ErrAdmissionLimit 继续成立，既有归类调用点无需改动。
func TestAdmissionLimitErrorWording(t *testing.T) {
	t.Parallel()

	countRepo := &domain.AdmissionLimitError{
		Dimension: "count", Scope: "repo", Current: 256, Limit: 256, IsCount: true,
	}
	msg := countRepo.Error()
	for _, want := range []string{"条数", "单仓库", "256"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("条数超限文案缺少 %q：%s", want, msg)
		}
	}
	if strings.Contains(msg, "字节") {
		t.Fatalf("条数超限文案不应提字节：%s", msg)
	}

	bytesTotal := &domain.AdmissionLimitError{
		Dimension: "bytes", Scope: "total", Current: 33 << 30, Limit: 32 << 30,
	}
	msg = bytesTotal.Error()
	for _, want := range []string{"字节", "全实例", "GiB"} {
		if !strings.Contains(msg, want) {
			t.Fatalf("字节超限文案缺少 %q：%s", want, msg)
		}
	}

	// errors.Is 兼容：详细错误必须仍被归类为 ErrAdmissionLimit。
	if !errors.Is(countRepo, domain.ErrAdmissionLimit) {
		t.Fatal("AdmissionLimitError 应被 errors.Is 归类为 ErrAdmissionLimit")
	}
	if !errors.Is(bytesTotal, domain.ErrAdmissionLimit) {
		t.Fatal("字节超限同样应归类为 ErrAdmissionLimit")
	}
	// 包一层后仍应成立（协议层是 errors.Is 直接判定）。
	if !errors.Is(errors.Join(errors.New("wrap"), countRepo), domain.ErrAdmissionLimit) {
		t.Fatal("包装后的超限错误应仍可归类")
	}
}
