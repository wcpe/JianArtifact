// 管理员 Web 代签 MFA 认领票端到端：门禁链（认证/角色/近期强认证/自签发）→
// 目标校验（不存在/非 active）→ 签发结构 → 审计留痕 → 重签作废旧票 → 持票完成受控登记。
package httpserver_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/wcpe/jianartifact/apps/server/internal/api"
)

// claimTicketPath 拼装代签端点路径。
func claimTicketPath(id int64) string {
	return "/api/v1/users/" + itoa64(id) + "/mfa/claim-ticket"
}

func TestMfaClaimTicketIssueEndToEnd(t *testing.T) {
	e := newProtocolEnv(t)

	// 无票自举 + 自助登记完成首管理员装机：OTP 兑现的会话自带近期强认证水位。
	adminToken, adminSecret, _ := installAdmin(t, e, "admin", "admin-pass-123")
	var adminID int64
	if err := e.db.Get(&adminID, `SELECT id FROM user WHERE username='admin'`); err != nil {
		t.Fatalf("查管理员：%v", err)
	}
	reason := api.MfaClaimTicketIssueRequest{Reason: "认证器遗失，恢复重绑"}
	var bad api.Error

	// 非管理员会话：普通用户无强因子要求，口令直签会话。
	userRole := api.CreateUserRequestRoleUser
	var viewer api.User
	if code := e.jsonReq(t, http.MethodPost, "/api/v1/users", adminToken,
		api.CreateUserRequest{Username: "viewer", Password: "viewer-pass-123", Role: &userRole}, &viewer); code != http.StatusCreated {
		t.Fatalf("创建普通用户状态码 = %d，期望 201", code)
	}
	var viewerLogin api.LoginResponse
	if code := e.jsonReq(t, http.MethodPost, "/api/v1/auth/login", "",
		api.LoginRequest{Username: "viewer", Password: "viewer-pass-123"}, &viewerLogin); code != http.StatusOK || viewerLogin.Token == "" {
		t.Fatalf("普通用户登录状态码 = %d，期望 200 且签发会话", code)
	}

	// 代签目标：管理员角色（贴近真实恢复场景——已登记后认证器丢失需重绑）。
	adminRole := api.CreateUserRequestRoleAdmin
	var target api.User
	if code := e.jsonReq(t, http.MethodPost, "/api/v1/users", adminToken,
		api.CreateUserRequest{Username: "claim-target", Password: "target-pass-123", Role: &adminRole}, &target); code != http.StatusCreated {
		t.Fatalf("创建目标管理员状态码 = %d，期望 201", code)
	}

	// ── 门禁：未认证 401、非管理员 403、自签发 403。 ──
	if code := e.jsonReq(t, http.MethodPost, claimTicketPath(target.Id), "",
		reason, &bad); code != http.StatusUnauthorized {
		t.Fatalf("未认证代签状态码 = %d，期望 401", code)
	}
	if code := e.jsonReq(t, http.MethodPost, claimTicketPath(target.Id), viewerLogin.Token,
		reason, &bad); code != http.StatusForbidden {
		t.Fatalf("非管理员代签状态码 = %d，期望 403", code)
	}
	if code := e.jsonReq(t, http.MethodPost, claimTicketPath(adminID), adminToken,
		reason, &bad); code != http.StatusForbidden {
		t.Fatalf("自签发状态码 = %d，期望 403（防循环批准）", code)
	}

	// ── 无近期强认证水位：403 recent_mfa_required。 ──
	// 直接解析令牌 sid 锁定兑现会话：同账号另有 bootstrap 直签会话，
	// expires_at 秒级同值，按序查库选会话不确定。
	sessID := sessionIDFromToken(t, adminToken)
	if _, err := e.db.Exec(`UPDATE credential_session SET mfa_verified_at=NULL WHERE session_id=?`, sessID); err != nil {
		t.Fatalf("清水位：%v", err)
	}
	bad = api.Error{}
	if code := e.jsonReq(t, http.MethodPost, claimTicketPath(target.Id), adminToken,
		reason, &bad); code != http.StatusForbidden || bad.Error.Code != "recent_mfa_required" {
		t.Fatalf("无水位代签状态码 = %d 错误码 = %q，期望 403 recent_mfa_required", code, bad.Error.Code)
	}
	// step-up 恢复水位，供后续用例使用。
	var stepup api.MfaStepUpChallenge
	if code := e.jsonReq(t, http.MethodPost, "/api/v1/auth/mfa/step-up", adminToken, nil, &stepup); code != http.StatusOK {
		t.Fatalf("step-up 签发状态码 = %d，期望 200", code)
	}
	var verified api.MfaVerifiedResponse
	if code := e.jsonReq(t, http.MethodPost, "/api/v1/auth/mfa/step-up/verify", adminToken,
		api.MfaVerifyRequest{ChallengeToken: stepup.ChallengeToken, Otp: nextStepOtp(t, e, "admin", adminSecret)}, &verified); code != http.StatusOK {
		t.Fatalf("step-up 兑现状态码 = %d，期望 200", code)
	}

	// ── 目标校验：不存在 404；非 active 409；缺签发原因 400。 ──
	if code := e.jsonReq(t, http.MethodPost, claimTicketPath(99999), adminToken,
		reason, &bad); code != http.StatusNotFound {
		t.Fatalf("目标不存在状态码 = %d，期望 404", code)
	}
	disabled := api.UpdateUserRequestStatusDisabled
	if code := e.jsonReq(t, http.MethodPatch, "/api/v1/users/"+itoa64(target.Id), adminToken,
		api.UpdateUserRequest{Status: &disabled}, &bad); code != http.StatusOK {
		t.Fatalf("停用目标状态码 = %d，期望 200", code)
	}
	if code := e.jsonReq(t, http.MethodPost, claimTicketPath(target.Id), adminToken,
		reason, &bad); code != http.StatusConflict {
		t.Fatalf("目标非 active 状态码 = %d，期望 409", code)
	}
	active := api.UpdateUserRequestStatusActive
	if code := e.jsonReq(t, http.MethodPatch, "/api/v1/users/"+itoa64(target.Id), adminToken,
		api.UpdateUserRequest{Status: &active}, &bad); code != http.StatusOK {
		t.Fatalf("恢复目标状态码 = %d，期望 200", code)
	}
	if code := e.jsonReq(t, http.MethodPost, claimTicketPath(target.Id), adminToken,
		api.MfaClaimTicketIssueRequest{Reason: ""}, &bad); code != http.StatusBadRequest {
		t.Fatalf("缺签发原因状态码 = %d，期望 400", code)
	}

	// ── 成功签发：201，结构齐备，票明文 tk- 前缀且仅此一次返回。 ──
	var issued api.MfaClaimTicketIssued
	if code := e.jsonReq(t, http.MethodPost, claimTicketPath(target.Id), adminToken,
		reason, &issued); code != http.StatusCreated {
		t.Fatalf("签发状态码 = %d，期望 201", code)
	}
	if !strings.HasPrefix(issued.Ticket, "tk-") || !strings.HasPrefix(issued.TicketId, "tki-") {
		t.Fatalf("票号/明文前缀异常：ticketId=%q ticket=%q", issued.TicketId, issued.Ticket)
	}
	if issued.Username != "claim-target" {
		t.Fatalf("回显目标账号 = %q，期望 claim-target", issued.Username)
	}
	if delta := time.Until(issued.ExpiresAt); delta < 14*time.Minute || delta > 16*time.Minute {
		t.Fatalf("票有效期偏离 15 分钟：%v", delta)
	}
	// 服务端只存校验值：库内不得出现明文。
	var hashHit int
	if err := e.db.Get(&hashHit,
		`SELECT count(*) FROM security_claim_ticket WHERE token_hash=?`, issued.Ticket); err != nil {
		t.Fatalf("查票存储：%v", err)
	}
	if hashHit != 0 {
		t.Fatal("库内出现票明文，违反只存校验值的口径")
	}

	// ── 审计留痕：签发动作写入审计日志。 ──
	var auditRows int
	if err := e.db.Get(&auditRows,
		`SELECT count(*) FROM audit_log WHERE action='user.mfa_claim_ticket' AND entity_key='claim-target'`); err != nil {
		t.Fatalf("查审计日志：%v", err)
	}
	if auditRows == 0 {
		t.Fatal("签发未写审计日志")
	}

	// ── 重新签发即作废同账号同用途旧票。 ──
	var reissued api.MfaClaimTicketIssued
	if code := e.jsonReq(t, http.MethodPost, claimTicketPath(target.Id), adminToken,
		reason, &reissued); code != http.StatusCreated {
		t.Fatalf("重签状态码 = %d，期望 201", code)
	}
	var oldState string
	if err := e.db.Get(&oldState,
		`SELECT state FROM security_claim_ticket WHERE ticket_id=?`, issued.TicketId); err != nil {
		t.Fatalf("查旧票状态：%v", err)
	}
	if oldState != "cancelled" {
		t.Fatalf("旧票状态 = %q，期望 cancelled（重签作废）", oldState)
	}
	// 旧票明文不得再兑换。
	if code := e.jsonReq(t, http.MethodPost, "/api/v1/auth/mfa/claim", "",
		api.MfaClaimRequest{Username: "claim-target", Password: "target-pass-123", ClaimTicket: issued.Ticket}, &bad); code != http.StatusUnauthorized {
		t.Fatalf("旧票兑换状态码 = %d，期望 401", code)
	}

	// ── 持票完成受控重绑（恢复通道）：兑换 → OTP 确认 → 登录走标准 mfa_required 门。 ──
	// 目标未登记强因子：0.12.0 起 MFA 自助可选，登录直签会话（不再返回 claim_required）。
	var direct api.LoginResponse
	if code := e.jsonReq(t, http.MethodPost, "/api/v1/auth/login", "",
		api.LoginRequest{Username: "claim-target", Password: "target-pass-123"}, &direct); code != http.StatusOK || direct.Next != api.Authenticated || direct.Token == "" {
		t.Fatalf("目标登录状态码 = %d 裁决 = %q，期望 authenticated 且直签会话", code, direct.Next)
	}
	var claimEn api.MfaEnrollResponse
	if code := e.jsonReq(t, http.MethodPost, "/api/v1/auth/mfa/claim", "",
		api.MfaClaimRequest{Username: "claim-target", Password: "target-pass-123", ClaimTicket: reissued.Ticket}, &claimEn); code != http.StatusOK || claimEn.EnrollmentUri == "" {
		t.Fatalf("认领兑换状态码 = %d，期望 200 且返回登记 URI", code)
	}
	claimSecret := totpSecretFromURI(t, claimEn.EnrollmentUri)
	claimTicket := reissued.Ticket
	var claimCodes api.MfaRecoveryCodes
	if code := e.jsonReq(t, http.MethodPost, "/api/v1/auth/mfa/enroll/confirm", "",
		api.MfaConfirmRequest{ChallengeToken: claimEn.ChallengeToken, Otp: testTotp(t, claimSecret, time.Now()), ClaimTicket: &claimTicket}, &claimCodes); code != http.StatusOK || len(claimCodes.RecoveryCodes) != 10 {
		t.Fatalf("认领确认状态码 = %d，期望 200 且 10 枚恢复码", code)
	}
	// 登记完成后登录走标准 mfa_required 门，OTP 兑现签发会话。
	var cg api.LoginResponse
	if code := e.jsonReq(t, http.MethodPost, "/api/v1/auth/login", "",
		api.LoginRequest{Username: "claim-target", Password: "target-pass-123"}, &cg); code != http.StatusOK || cg.Next != api.MfaRequired {
		t.Fatalf("认领后登录状态码 = %d 裁决 = %q，期望 mfa_required", code, cg.Next)
	}
	var done api.LoginResponse
	if code := e.jsonReq(t, http.MethodPost, "/api/v1/auth/mfa/verify", "",
		api.MfaVerifyRequest{ChallengeToken: *cg.ChallengeToken, Otp: nextStepOtp(t, e, "claim-target", claimSecret)}, &done); code != http.StatusOK || done.Token == "" {
		t.Fatalf("认领后兑现状态码 = %d，期望 200 且签发会话", code)
	}
}
