package domain

import (
	"math"
	"testing"

	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

func TestHostNetworkCounterRange(t *testing.T) {
	t.Parallel()
	const max = math.MaxInt64
	raw := HostRawSample{
		NetworkState: repository.MetricStateOK,
		NetworkInterfaces: []HostNetworkInterface{
			{Name: "in", ReceiveBytes: max + 1, TransmitBytes: 10},
			{Name: "out", ReceiveBytes: max, TransmitBytes: math.MaxUint64},
			{Name: "ok", ReceiveBytes: 11, TransmitBytes: 12},
		},
	}
	raw.NetworkReceiveBytes, raw.NetworkTransmitBytes = sumNetworkInterfaces(raw.NetworkInterfaces)
	total := hostSampleFromRaw(raw)
	if total.NetworkReceiveBytesTotal != nil || total.NetworkTransmitBytesTotal != nil || total.NetworkState != repository.MetricStateUnavailable {
		t.Errorf("超出范围的聚合计数不应写成已知值")
	}
	prev := HostRawSample{NetworkState: repository.MetricStateOK, NetworkInterfaces: []HostNetworkInterface{{Name: "in"}, {Name: "out"}, {Name: "ok"}}}
	rows := hostInterfaceSamplesFromRaw("2026-01-01T00:00:00Z", raw, &prev, 10)
	if len(rows) != 3 {
		t.Fatalf("逐网卡行数错误 %d", len(rows))
	}
	if rows[0].ReceiveBytesTotal != nil || rows[0].ReceiveBytesPerSecond != nil || rows[0].State != repository.MetricStateUnavailable || rows[0].ErrorCode == "" {
		t.Error("超限的接收计数与速率应为空，并给出原因")
	}
	if rows[1].TransmitBytesTotal != nil || rows[1].TransmitBytesPerSecond != nil || rows[1].State != repository.MetricStateUnavailable {
		t.Error("超限的发送计数与速率应为空")
	}
	if rows[1].ReceiveBytesTotal == nil || *rows[1].ReceiveBytesTotal != max || rows[0].TransmitBytesPerSecond == nil || *rows[0].TransmitBytesPerSecond != 1 {
		t.Error("合法的另一方向和临界值应保留")
	}
	if rows[2].State != repository.MetricStateOK || rows[2].ReceiveBytesTotal == nil || *rows[2].ReceiveBytesTotal != 11 {
		t.Error("正常网卡不应受影响")
	}
	raw.NetworkReceiveBytes, raw.NetworkTransmitBytes = max, max+1
	total = hostSampleFromRaw(raw)
	if total.NetworkReceiveBytesTotal == nil || *total.NetworkReceiveBytesTotal != max || total.NetworkTransmitBytesTotal != nil {
		t.Error("聚合计数需要分方向检查")
	}
}
