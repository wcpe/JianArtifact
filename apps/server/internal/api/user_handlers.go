package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

// ListUsers 用户列表（分页），仅管理员可见。
func (h *Handlers) ListUsers(c *gin.Context, params ListUsersParams) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	limit, offset := pageOffset(params.Page, params.PageSize)
	rows, total, err := h.users.List(limit, offset)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	items := make([]User, 0, len(rows))
	for i := range rows {
		items = append(items, toAPIUser(&rows[i]))
	}
	c.JSON(http.StatusOK, UserList{Items: items, Total: total})
}

// CreateUser 创建用户，仅管理员。
func (h *Handlers) CreateUser(c *gin.Context) {
	if _, ok := requireAdmin(c); !ok {
		return
	}
	var req CreateUserRequest
	if !bindJSON(c, &req) {
		return
	}
	if req.Username == "" || req.Password == "" {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "用户名与口令不能为空")
		return
	}
	role := ""
	if req.Role != nil {
		role = string(*req.Role)
	}
	user, err := h.users.Create(req.Username, req.Password, role)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	h.AuditLog(c, "user.create", "user", user.Username, "", "role="+role, "ok")
	c.JSON(http.StatusCreated, toAPIUser(user))
}

// UpdateUser 更新用户角色 / 状态，仅管理员。
func (h *Handlers) UpdateUser(c *gin.Context, id UserIdParam) {
	p, ok := requireAdmin(c)
	if !ok {
		return
	}
	// 角色授予 / 账号状态处置属敏感交互：要求窗口内强认证水位。
	if !h.requireRecentMfa(c, p) {
		return
	}
	var req UpdateUserRequest
	if !bindJSON(c, &req) {
		return
	}
	role, status := "", ""
	if req.Role != nil {
		role = string(*req.Role)
	}
	if req.Status != nil {
		status = string(*req.Status)
	}
	if (req.Role != nil && role == "") || (req.Status != nil && status == "") {
		auth.WriteError(c, http.StatusBadRequest, "validation_error", "账号角色或状态不能为空")
		return
	}
	user, err := h.users.UpdateForPrincipal(c.Request.Context(), p, id, role, status, req.WebLoginDisabled)
	if err != nil {
		if errors.Is(err, domain.ErrCredentialVersionConflict) {
			auth.WriteError(c, http.StatusConflict, "credential_version_conflict", "账号或口令状态已变更")
		} else {
			writeDomainErr(c, err)
		}
		return
	}
	h.AuditLog(c, "user.update", "user", user.Username, "", "role="+role+" status="+status, "ok")
	c.JSON(http.StatusOK, toAPIUser(user))
}

// DeleteUser 删除用户，仅管理员。
func (h *Handlers) DeleteUser(c *gin.Context, id UserIdParam) {
	p, ok := requireAdmin(c)
	if !ok {
		return
	}
	if !h.requireRecentMfa(c, p) {
		return
	}
	if err := h.users.Delete(id); err != nil {
		writeDomainErr(c, err)
		return
	}
	h.AuditLog(c, "user.delete", "user", strconv.FormatInt(id, 10), "", "", "ok")
	c.Status(http.StatusNoContent)
}

// ChangePassword 修改 / 重置用户口令：管理员可改任意用户，普通用户仅可改自己。
func (h *Handlers) ChangePassword(c *gin.Context, id UserIdParam) {
	p, ok := requirePrincipal(c)
	if !ok {
		return
	}
	if !p.IsAdmin() && p.UserID != id {
		auth.WriteError(c, http.StatusForbidden, "forbidden", "只能修改自己的口令")
		return
	}
	// 跨账户改密属敏感交互：要求窗口内强认证水位。
	if p.UserID != id && !h.requireRecentMfa(c, p) {
		return
	}
	var req PasswordChangeRequest
	if !bindJSON(c, &req) {
		return
	}
	if req.Password == "" {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "口令不能为空")
		return
	}
	if err := h.users.ChangePasswordForPrincipal(c.Request.Context(), p, id, req.Password); err != nil {
		if errors.Is(err, domain.ErrCredentialVersionConflict) {
			auth.WriteError(c, http.StatusConflict, "credential_version_conflict", "账号或口令状态已变更")
		} else {
			writeDomainErr(c, err)
		}
		return
	}
	h.AuditLog(c, "user.password", "user", strconv.FormatInt(id, 10), "", "", "ok")
	c.Status(http.StatusNoContent)
}

// IssueMfaClaimTicket 管理员 Web 代签一次性 claim_admin 认领票：本机 CLI `admin mfa-claim`
// 的 Web 等价物，但走会话门禁——要求窗口内近期强认证水位，且不得为本人签发（防循环批准）。
// 票绑定目标账号当前代次（15 分钟 / 5 次尝试），明文仅此一次返回，用于目标用户
// 经 /api/v1/auth/mfa/claim 进入受控因子登记。
func (h *Handlers) IssueMfaClaimTicket(c *gin.Context, id UserIdParam) {
	p, ok := requireAdmin(c)
	if !ok {
		return
	}
	// 代签属敏感交互：要求窗口内强认证水位。
	if !h.requireRecentMfa(c, p) {
		return
	}
	if p.UserID == id {
		// 防循环批准：本人不能为自己的账号出具认领票——否则单个被盗会话
		// 即可闭环完成「签发→认领→重绑」全链，水位门禁形同虚设。
		auth.WriteError(c, http.StatusForbidden, "forbidden", "不得为本人签发认领票")
		return
	}
	if h.mfa == nil {
		writeDomainErr(c, domain.ErrMfaFactorUnavailable)
		return
	}
	var req MfaClaimTicketIssueRequest
	if !bindJSON(c, &req) {
		return
	}
	if strings.TrimSpace(req.Reason) == "" {
		auth.WriteError(c, http.StatusBadRequest, "bad_request", "签发原因不能为空")
		return
	}
	target, err := h.users.Get(id)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	if target.Username == domain.AnonymousUsername {
		auth.WriteError(c, http.StatusBadRequest, "validation_error", "内置账号不可签发认领票")
		return
	}
	if target.Status != "active" {
		auth.WriteError(c, http.StatusConflict, "conflict", "目标账号当前状态不允许签发认领票")
		return
	}
	// issuedBy 记「web:签发者」，与本机 CLI 的 "cli" 区分签发通道，供事后审计溯源。
	ticket, err := h.mfa.IssueClaimTicket(c.Request.Context(), target.Username,
		repository.ClaimPurposeAdmin, "web:"+p.Username, req.Reason)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	h.AuditLog(c, "user.mfa_claim_ticket", "user", target.Username, "", "reason="+req.Reason, "ok")
	c.JSON(http.StatusCreated, MfaClaimTicketIssued{
		TicketId:  ticket.TicketID,
		Ticket:    ticket.Ticket,
		Username:  ticket.Username,
		ExpiresAt: ticket.ExpiresAt,
	})
}
