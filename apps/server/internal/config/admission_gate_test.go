package config

import "testing"

// 准入闸门并发与等待：并发非正或非法回落默认、超上限夹取；等待 0 = 不等立即失败。
func TestAdmissionGateConcurrency(t *testing.T) {
	t.Run("缺省取默认值", func(t *testing.T) {
		t.Setenv(EnvAdmissionIntakeConcurrency, "")
		t.Setenv(EnvAdmissionVerificationConcurrency, "")
		if got := admissionIntakeConcurrency(); got != DefaultAdmissionIntakeConcurrency {
			t.Fatalf("接收并发缺省=%d，期望=%d", got, DefaultAdmissionIntakeConcurrency)
		}
		if got := admissionVerificationConcurrency(); got != DefaultAdmissionVerificationConcurrency {
			t.Fatalf("核验并发缺省=%d，期望=%d", got, DefaultAdmissionVerificationConcurrency)
		}
	})
	t.Run("显式取值生效", func(t *testing.T) {
		t.Setenv(EnvAdmissionIntakeConcurrency, "32")
		t.Setenv(EnvAdmissionVerificationConcurrency, "12")
		if got := admissionIntakeConcurrency(); got != 32 {
			t.Fatalf("接收并发=%d，期望=32", got)
		}
		if got := admissionVerificationConcurrency(); got != 12 {
			t.Fatalf("核验并发=%d，期望=12", got)
		}
	})
	t.Run("非正与非法回落默认", func(t *testing.T) {
		for _, raw := range []string{"0", "-3", "abc", "1.5"} {
			t.Setenv(EnvAdmissionIntakeConcurrency, raw)
			if got := admissionIntakeConcurrency(); got != DefaultAdmissionIntakeConcurrency {
				t.Fatalf("%s=%q 应回落默认，实际=%d", EnvAdmissionIntakeConcurrency, raw, got)
			}
		}
	})
	t.Run("超上限按上限", func(t *testing.T) {
		t.Setenv(EnvAdmissionVerificationConcurrency, "100000")
		if got := admissionVerificationConcurrency(); got != int(maxAdmissionGateConcurrency) {
			t.Fatalf("超上限应夹取到 %d，实际=%d", maxAdmissionGateConcurrency, got)
		}
	})
}

func TestAdmissionWaitMaxMS(t *testing.T) {
	t.Run("缺省取默认值", func(t *testing.T) {
		t.Setenv(EnvAdmissionWaitMaxMS, "")
		if got := admissionWaitMaxMS(); got != DefaultAdmissionWaitMaxMS {
			t.Fatalf("等待上限缺省=%d，期望=%d", got, DefaultAdmissionWaitMaxMS)
		}
	})
	t.Run("零表示不等立即失败", func(t *testing.T) {
		t.Setenv(EnvAdmissionWaitMaxMS, "0")
		if got := admissionWaitMaxMS(); got != 0 {
			t.Fatalf("%s=0 应为不等待，实际=%d", EnvAdmissionWaitMaxMS, got)
		}
	})
	t.Run("显式取值生效", func(t *testing.T) {
		t.Setenv(EnvAdmissionWaitMaxMS, "2500")
		if got := admissionWaitMaxMS(); got != 2500 {
			t.Fatalf("等待上限=%d，期望=2500", got)
		}
	})
	t.Run("负值与非法回落默认", func(t *testing.T) {
		for _, raw := range []string{"-1", "abc", "1.5"} {
			t.Setenv(EnvAdmissionWaitMaxMS, raw)
			if got := admissionWaitMaxMS(); got != DefaultAdmissionWaitMaxMS {
				t.Fatalf("%s=%q 应回落默认，实际=%d", EnvAdmissionWaitMaxMS, raw, got)
			}
		}
	})
	t.Run("超上限按上限", func(t *testing.T) {
		t.Setenv(EnvAdmissionWaitMaxMS, "600000")
		if got := admissionWaitMaxMS(); got != maxAdmissionWaitMaxMS {
			t.Fatalf("超上限应夹取到 %d，实际=%d", maxAdmissionWaitMaxMS, got)
		}
	})
}
