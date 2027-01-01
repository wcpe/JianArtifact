package acceptance

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"
)

// 无需外部实例也能验证抽查客户端的挑战流程，不能把临时挑战当成完整会话。
func TestLoginChallenge(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /prefix/api/v1/auth/login", func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewEncoder(w).Encode(object{"next": "mfa_required", "challengeToken": "challenge"}); err != nil {
			t.Error(err)
		}
	})
	mux.HandleFunc("POST /prefix/api/v1/auth/mfa/verify", func(w http.ResponseWriter, r *http.Request) {
		var input struct{ ChallengeToken, OTP string }
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.ChallengeToken != "challenge" || input.OTP != "sample" || r.Header.Get("Authorization") != "" {
			t.Error("挑战未正确转交")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if err := json.NewEncoder(w).Encode(object{"next": "authenticated", "token": "session"}); err != nil {
			t.Error(err)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	if newClient(t, server.URL+"/prefix/").login(t, "operator", "fixture", "sample") != "session" {
		t.Fatal("未完成二次验证")
	}
}

// 真实空库的置顶列表为空。用非空且非排序的集合补测原样回写，避免清空或重排也能通过。
func TestPinnedRoundTrip(t *testing.T) {
	original := []int64{8, 2, 15}
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != api+"/settings/pinned-repositories" || r.Header.Get("Authorization") != "Bearer session" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if r.Method == "PUT" {
			var request struct {
				IDs []int64 `json:"repositoryIds"`
			}
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				t.Error(err)
				return
			}
			switch writes.Add(1) {
			case 1:
				if request.IDs != nil {
					t.Error("首个请求应省略字段")
				}
				w.WriteHeader(400)
				return
			case 2:
				if !slices.Equal(request.IDs, original) {
					t.Error("原置顶集合或顺序丢失")
				}
			case 3:
				if len(request.IDs) != 201 {
					t.Error("未覆盖上限边界")
				}
				w.WriteHeader(400)
				return
			default:
				t.Error("出现额外写入")
			}
		}
		if err := json.NewEncoder(w).Encode(object{"repositoryIds": original}); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	newClient(t, server.URL).pins(t, "session")
	if writes.Load() != 3 {
		t.Fatal("置顶断言不完整")
	}
}
