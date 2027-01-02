package api

import (
	"io"
	"io/fs"
	"mime"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/gin-gonic/gin"

	"github.com/wcpe/jianartifact/apps/server/internal/auditctx"
	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/domain"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

type webRawPublisher interface {
	PutWeb(*gin.Context, *repository.Repository, string)
}

// SetWebTransfers 在装配阶段注入已配置配额、准入与审计的 Raw 发布链和下载计量。
func (h *Handlers) SetWebTransfers(publisher webRawPublisher, downloads *domain.AssetDownloadService) {
	h.webPublisher = publisher
	h.webDownloads = downloads
}

// 管理端传输必须由可用的交互会话发起，不接受匿名或原生协议 Token。
func (h *Handlers) webTransferRepo(c *gin.Context, name, assetPath string) (*repository.Repository, *auth.Principal) {
	c.Header("Cache-Control", "private, no-store")
	p, ok := requirePrincipal(c)
	if !ok {
		return nil, nil
	}
	if p.Kind != auth.KindSession || p.AuthSource != auth.AuthSourceWebJWT || p.Protocol {
		auth.WriteError(c, http.StatusForbidden, "credential_channel_denied", "需要网页登录会话")
		return nil, nil
	}
	if len(c.QueryArray("path")) != 1 || c.Query("path") != assetPath || assetPath == "." || !fs.ValidPath(assetPath) || strings.Contains(assetPath, "\\") || strings.IndexFunc(assetPath, unicode.IsControl) >= 0 {
		auth.WriteError(c, http.StatusBadRequest, "invalid_path", "请提供单个有效相对文件路径")
		return nil, nil
	}
	repo, err := h.repos.Get(name)
	if err != nil {
		writeDomainErr(c, err)
		return nil, nil
	}
	if !slices.Contains(h.repos.EnabledFormats(), repo.Format) {
		auth.WriteError(c, http.StatusNotFound, "not_found", "资源不存在")
		return nil, nil
	}
	// 全局入口按请求名裁决，此处同时覆盖仓库重命名后的别名。
	if h.incident != nil {
		restricted, err := h.incident.BusinessReadVerdict(c.Request.Context(), repo.Name, assetPath)
		if err != nil {
			auth.WriteError(c, http.StatusServiceUnavailable, "incident_unavailable", "暂时无法确认仓库状态")
			return nil, nil
		}
		if restricted {
			auth.WriteError(c, http.StatusForbidden, "incident_restricted", "目标受事故限制约束")
			return nil, nil
		}
	}
	return repo, p
}

func (h *Handlers) UploadWebRawArtifact(c *gin.Context, name RepoNameParam, params UploadWebRawArtifactParams) {
	repo, _ := h.webTransferRepo(c, name, params.Path)
	if repo == nil {
		return
	}
	if repo.Format != "raw" || repo.Type != "hosted" {
		auth.WriteError(c, http.StatusConflict, "not_raw_hosted", "仅 Raw 托管仓支持此上传方式")
		return
	}
	if h.webPublisher == nil {
		auth.WriteError(c, http.StatusServiceUnavailable, "unavailable", "发布服务未就绪")
		return
	}
	h.webPublisher.PutWeb(c, repo, params.Path)
}

func (h *Handlers) DownloadWebArtifact(c *gin.Context, name RepoNameParam, params DownloadWebArtifactParams) {
	repo, p := h.webTransferRepo(c, name, params.Path)
	if repo == nil {
		return
	}
	if !p.IsAdmin() {
		subject, err := h.subjectOf(p)
		if err != nil {
			writeDomainErr(c, err)
			return
		}
		allowed, err := h.repos.CanAccessResolved(repo, subject, repository.ActionRead)
		if err != nil {
			writeDomainErr(c, err)
			return
		}
		if !allowed {
			auth.WriteError(c, http.StatusForbidden, "forbidden", "无权读取该仓库")
			return
		}
	}
	asset, rc, err := h.assets.OpenStored(repo, params.Path)
	if err != nil {
		writeDomainErr(c, err)
		return
	}
	defer func() { _ = rc.Close() }()
	// 任何制品（包括 HTML 和 SVG）都必须作为附件下载，不能作为管理站点的活动文档解释。
	c.Header("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": path.Base(asset.Path)}))
	c.Header("Content-Type", "application/octet-stream")
	c.Header("Content-Security-Policy", "default-src 'none'; sandbox")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("ETag", "\""+asset.BlobHash+"\"")
	if rs, ok := rc.(io.ReadSeeker); ok {
		http.ServeContent(c.Writer, c.Request, "", time.Time{}, rs)
	} else {
		c.Header("Content-Length", strconv.FormatInt(asset.Size, 10))
		if _, err = io.Copy(c.Writer, rc); err != nil {
			return
		}
	}
	if h.webDownloads != nil && c.Writer.Status() == http.StatusOK && int64(c.Writer.Size()) == asset.Size {
		h.webDownloads.RecordDownload(http.MethodGet, http.StatusOK, "/repository/"+repo.Name+"/"+url.PathEscape(asset.Path), auditctx.ClientIP(c.Request.Context()), c.Request.UserAgent(), time.Now())
	}
}
