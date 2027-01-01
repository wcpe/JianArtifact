package domain

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/wcpe/jianartifact/apps/server/internal/auditctx"
	"github.com/wcpe/jianartifact/apps/server/internal/auth"
	"github.com/wcpe/jianartifact/apps/server/internal/blobstore"
	"github.com/wcpe/jianartifact/apps/server/internal/config"
	"github.com/wcpe/jianartifact/apps/server/internal/contentscan"
	"github.com/wcpe/jianartifact/apps/server/internal/persistence"
	"github.com/wcpe/jianartifact/apps/server/internal/repository"
)

const (
	admissionMaxBytes        int64 = 64 << 20
	admissionLifetime              = 7 * 24 * time.Hour
	admissionIntegrityFailed       = "admission_integrity_failed"
	// 安全治理 私有暂存容量上限（拟议预算）：超上限返回 admission_limit。
	admissionMaxRepoPendingBytes  int64 = 4 << 30
	admissionMaxTotalPendingBytes int64 = 32 << 30
	// 安全治理 扫描任务：内置完整性检测版本号与租约。
	admissionScanEngine        = "builtin-integrity"
	admissionScanEngineVersion = "3"
	admissionScanRulesVersion  = "3"
	admissionScanParserProfile = "generic-archive/3"
	admissionScanLease         = 60 * time.Second
)

var (
	ErrAdmissionUnauthenticated = errors.New("候选请求没有有效身份")
	ErrAdmissionForbidden       = errors.New("候选仅允许交互会话")
	ErrAdmissionUnavailable     = errors.New("候选状态暂不可确认")
	// ErrAdmissionLimit 私有暂存超出容量或条数上限；映射 413 admission_limit。
	// 具体维度由 AdmissionLimitError 承载，ErrAdmissionLimit 仅作归类哨兵，
	// errors.Is(err, ErrAdmissionLimit) 对详细错误继续成立。
	ErrAdmissionLimit = errors.New("私有暂存容量已满")
	// ErrConfirmationStale 确认令牌伪造、过期、重放或绑定漂移。
	ErrConfirmationStale = errors.New("确认令牌无效或已失效")
)

// AdmissionLimitError 描述私有暂存超限的具体维度，供协议层输出可操作文案。
//
// 条数与字节是两套独立配额：条数先满时磁盘可能还很空，而 413 若只报「容量已满」，
// 使用者会往「文件太大」「权限不足」两个错误方向排查（线上已发生）。
type AdmissionLimitError struct {
	Dimension string // count（条数）或 bytes（字节）
	Scope     string // repo（单仓库）或 total（全实例）
	Current   int64  // 判定时的既有占用（不含本次请求）
	Limit     int64  // 该维度的上限
	IsCount   bool   // true 表示条数超限，false 表示字节超限
}

// Error 输出可直接展示的中文描述，含当前占用与上限。
func (e *AdmissionLimitError) Error() string {
	scope := "单仓库"
	if e.Scope == "total" {
		scope = "全实例"
	}
	if e.IsCount {
		return fmt.Sprintf("私有暂存%s待审条数已达上限（当前 %d 条，上限 %d 条）", scope, e.Current, e.Limit)
	}
	return fmt.Sprintf("私有暂存%s待审字节已达上限（当前 %s，上限 %s）", scope, humanBytes(e.Current), humanBytes(e.Limit))
}

// Is 让 errors.Is(err, ErrAdmissionLimit) 对详细错误继续成立，
// 既有按哨兵归类的调用点无需改动。
func (e *AdmissionLimitError) Is(target error) bool { return target == ErrAdmissionLimit }

// humanBytes 把字节数渲染为便于阅读的单位，仅用于错误文案。
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// AdmissionStatus 是公开状态适配器可使用的脱敏投影，不含内部文件键、源 IP 或路径。
type AdmissionStatus struct {
	OperationID      string
	RepositoryID     int64
	State            string
	TargetVersion    int64
	ManifestVersion  *int64
	ManifestDigest   *string
	ExpiresAt        time.Time
	ErrorCode        string
	PublishedAssetID *int64
}

// admissionStatus 只投影白名单字段。

// admissionPendingCountLimits 是两项条数配额的一份不可变快照。
// 登记时一次读取整份快照，避免混读两次保存之间不同批次的配额。
type admissionPendingCountLimits struct {
	repoLimit  int64
	totalLimit int64
}

func (l *admissionPendingCountLimits) effective() admissionPendingCountLimits {
	if l != nil {
		return *l
	}
	return admissionPendingCountLimits{
		repoLimit:  config.DefaultAdmissionRepoPendingCount,
		totalLimit: config.DefaultAdmissionTotalPendingCount,
	}
}

// AdmissionService 登记和追踪私有候选；批准后把字节提升为公开资产。
type AdmissionService struct {
	scanner      contentscan.Runner
	rows         *repository.AdmissionCandidateRepo
	jobs         *repository.AdmissionScanJobRepo
	confirmKey   []byte
	repos        *repository.RepoRepo
	users        *repository.UserRepo
	events       *repository.SecurityEventRepo
	blobs        *blobstore.Store
	freeze       *FreezeController
	assets       *AssetService
	bootID       string
	receiving    sync.Map
	intake       chan struct{}
	verification chan struct{}
	// gateWaitMaxNS 是两级闸门满时的有界等待上限（纳秒）：0 = 不等、立即失败。
	// 原子值让请求路径读取与启动期 SetGateLimits 写入并发安全。
	gateWaitMaxNS atomic.Int64
	// lastReapUnix 记录上次僵尸候选回收的 Unix 秒，把回收节流到每分钟最多一次，
	// 使回收挂在写入热路径上也不会每次都做全表清理。
	lastReapUnix atomic.Int64
	// 设置页可在候选登记期间成对更新条数上限，以不可变快照保证并发读写一致。
	pendingCountLimits atomic.Pointer[admissionPendingCountLimits]
	// 同 boot 候选卡住多久（秒）视为不可能再推进并回收；构造时取缺省值，
	// 可经 SetStuckTimeout 覆盖。正常上传全程以秒计，默认 1 小时已极宽裕。
	stuckTimeoutSeconds int64
}

// SetScanRunner 在装配期指定子进程执行器，未指定时使用系统硬隔离。
func (s *AdmissionService) SetScanRunner(run contentscan.Runner) { s.scanner = run }

// SetAssetService 注入提升发布所需的资产服务（在首个请求前调用）。
func (s *AdmissionService) SetAssetService(assets *AssetService) { s.assets = assets }

func NewAdmissionService(db *persistence.DB, blobs *blobstore.Store, users *repository.UserRepo, repos *repository.RepoRepo, freeze *FreezeController) *AdmissionService {
	ck := make([]byte, 32)
	if _, err := rand.Read(ck); err != nil {
		panic(err)
	}
	svc := &AdmissionService{
		scanner: contentscan.RunIsolated,
		rows:    repository.NewAdmissionCandidateRepo(db), jobs: repository.NewAdmissionScanJobRepo(),
		confirmKey: ck, users: users, repos: repos, events: repository.NewSecurityEventRepo(db),
		blobs: blobs, freeze: freeze, bootID: rand.Text(),
		intake:              make(chan struct{}, config.DefaultAdmissionIntakeConcurrency),
		verification:        make(chan struct{}, config.DefaultAdmissionVerificationConcurrency),
		stuckTimeoutSeconds: admissionDefaultStuckTimeoutSeconds,
	}
	svc.pendingCountLimits.Store(&admissionPendingCountLimits{
		repoLimit:  config.DefaultAdmissionRepoPendingCount,
		totalLimit: config.DefaultAdmissionTotalPendingCount,
	})
	svc.gateWaitMaxNS.Store(int64(time.Duration(config.DefaultAdmissionWaitMaxMS) * time.Millisecond))
	return svc
}

// SetStuckTimeout 注入同 boot 卡死候选的回收超时秒数（在首个请求前调用）。
// 非正数保持当前值——0 会把刚登记还在推进的候选也收掉，不是有意义的配置。
func (s *AdmissionService) SetStuckTimeout(seconds int64) {
	if seconds > 0 {
		s.stuckTimeoutSeconds = seconds
	}
}

// SetGateLimits 设置两级闸门的并发容量与满闸后的有界等待上限（在首个请求前调用）。
// 并发容量非正保持当前值；等待上限为负保持当前值，0 表示不等、立即失败。
func (s *AdmissionService) SetGateLimits(intakeConcurrency, verificationConcurrency int, waitMax time.Duration) {
	if intakeConcurrency > 0 && intakeConcurrency != cap(s.intake) {
		s.intake = make(chan struct{}, intakeConcurrency)
	}
	if verificationConcurrency > 0 && verificationConcurrency != cap(s.verification) {
		s.verification = make(chan struct{}, verificationConcurrency)
	}
	if waitMax >= 0 {
		s.gateWaitMaxNS.Store(int64(waitMax))
	}
}

// acquireGate 取得闸门名额：有空位立即返回，满闸则按 gateWaitMaxNS 有界等待。
// 返回 false 表示等待预算用尽或调用方已取消，由调用方决定回滚与错误。
// 旧实现一满即失败，把一次多模块发布的并发洪峰直接变成 503；先等再拒，
// 让瞬时排队被吸收掉，只有真正的过载才回 admission_unavailable。
func (s *AdmissionService) acquireGate(ctx context.Context, slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
	}
	wait := time.Duration(s.gateWaitMaxNS.Load())
	if wait <= 0 {
		return false
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case slots <- struct{}{}:
		return true
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}

// SetPendingCountLimits 在运行期成对更新未完成候选的条数上限，从下一次登记起生效。
// 非正数保持对应的当前值，避免把所有发布都判为超限。
func (s *AdmissionService) SetPendingCountLimits(repoLimit, totalLimit int64) {
	for {
		current := s.pendingCountLimits.Load()
		next := current.effective()
		if repoLimit > 0 {
			next.repoLimit = repoLimit
		}
		if totalLimit > 0 {
			next.totalLimit = totalLimit
		}
		if next == current.effective() {
			return
		}
		if s.pendingCountLimits.CompareAndSwap(current, &next) {
			return
		}
	}
}

// pendingCountLimitSnapshot 一次读取两项配额，供同一次登记判定共同使用。
func (s *AdmissionService) pendingCountLimitSnapshot() (repoLimit, totalLimit int64) {
	limits := s.pendingCountLimits.Load().effective()
	return limits.repoLimit, limits.totalLimit
}

// Prepare 接收内部调用方交来的已验证会话和 HTTP 来源。registered 只在确认登记后通知操作号，
// 即使之后接收中断也能追踪；返回 staged 则一定已有确认的私有封存记录。
func (s *AdmissionService) Prepare(ctx context.Context, principal *auth.Principal, repositoryID int64, canonicalPath, contentType string, body io.Reader, registered func(string)) (AdmissionStatus, error) {
	if err := checkAdmissionPrincipal(principal); err != nil {
		return AdmissionStatus{}, err
	}
	// 先回收已占死的配额（旧 boot 遗留与过期候选），否则条数上限会被
	// 永远等不到完成的记录吃满，本次接收必然 413。失败不阻断本次接收。
	_, _ = s.ReapStale(ctx)
	verified := *principal
	principal = &verified
	source, _ := auditctx.SourceFrom(ctx)
	snapshot, ok := source.Snapshot()
	if !ok {
		return AdmissionStatus{}, ErrAdmissionUnavailable
	}
	if repositoryID <= 0 || body == nil || !validAdmissionPath(canonicalPath) {
		return AdmissionStatus{}, ErrValidation
	}
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	media, params, err := mime.ParseMediaType(contentType)
	if err != nil || len(contentType) > 255 {
		return AdmissionStatus{}, ErrValidation
	}
	contentType = mime.FormatMediaType(media, params)
	if contentType == "" {
		return AdmissionStatus{}, ErrValidation
	}
	if s.freeze == nil {
		return AdmissionStatus{}, ErrAdmissionUnavailable
	}
	if err := s.freeze.RequireBusinessWrite(); err != nil {
		return AdmissionStatus{}, err
	}
	if !s.acquireGate(ctx, s.intake) {
		return AdmissionStatus{}, ErrAdmissionUnavailable
	}
	defer func() { <-s.intake }()
	op, err := uuid.NewRandom()
	if err != nil {
		return AdmissionStatus{}, ErrAdmissionUnavailable
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return AdmissionStatus{}, ErrAdmissionUnavailable
	}
	// 会话位：交互会话用 session_id，机器凭据用凭据号占位；Basic 口令与内部批写主体
	// 没有会话位，按主体类别+账号号占位（CHECK 要求非空）。
	sessionID := principal.SessionID
	if sessionID == "" {
		switch {
		case principal.Kind == auth.KindToken:
			sessionID = "token:" + strconv.FormatInt(principal.TokenID, 10)
		case principal.Kind == auth.KindInternal:
			sessionID = "internal:" + strconv.FormatInt(principal.UserID, 10)
		case principal.Kind == "" && principal.AuthSource == auth.AuthSourceBasic:
			sessionID = "basic:" + strconv.FormatInt(principal.UserID, 10)
		}
	}
	row := repository.AdmissionCandidateRow{OperationID: op.String(), ObjectKey: blobstore.NewRegisteredPrivateCandidateKey(random), BootID: s.bootID, RepositoryID: repositoryID,
		ActorUserID: principal.UserID, SessionID: sessionID, AccountEpoch: principal.AccountEpoch, AuthMethod: principal.AuthSource, OriginRequestID: snapshot.OriginRequestID, ClientIP: snapshot.ClientIP.String(),
		ProxyTrust: string(snapshot.ProxyTrust), SourceTrustVersion: snapshot.SourceTrustVersion, CanonicalPath: canonicalPath, ContentType: contentType, State: "receiving", TargetVersion: 1,
		ExpiresUnix: time.Now().UTC().Add(admissionLifetime).Unix(), CreatedUnix: time.Now().UTC().Unix()}
	s.receiving.Store(row.OperationID, struct{}{})
	defer s.receiving.Delete(row.OperationID)
	err = s.rows.Write(ctx, func(tx *sqlx.Tx) error {
		if _, _, err := s.authorize(ctx, tx, principal, row.RepositoryID); err != nil {
			return err
		}
		// 登记事务以 BEGIN IMMEDIATE 串行争用最后一个名额，超限时尚未登记或读取请求体。
		_, _, repoCount, totalCount, err := s.rows.SumPendingTx(ctx, tx, row.RepositoryID)
		if err != nil {
			return err
		}
		// 一次读取整份配额快照，确保两项判定与超限错误报告来自同一批设置。
		repoLimit, totalLimit := s.pendingCountLimitSnapshot()
		if repoCount >= repoLimit {
			return &AdmissionLimitError{Dimension: "count", Scope: "repo", Current: repoCount, Limit: repoLimit, IsCount: true}
		}
		if totalCount >= totalLimit {
			return &AdmissionLimitError{Dimension: "count", Scope: "total", Current: totalCount, Limit: totalLimit, IsCount: true}
		}
		return s.rows.InsertTx(ctx, tx, row)
	}, s.commitWhenWritable)
	if errors.Is(err, repository.ErrAdmissionCommitUnknown) {
		observed, readErr := s.observeCommit(ctx, row)
		if readErr != nil || observed.State != "receiving" || observed.TargetVersion != row.TargetVersion || observed.StagedEventID != nil {
			return AdmissionStatus{}, ErrAdmissionUnavailable
		}
		err = nil
	}
	if err != nil {
		return AdmissionStatus{}, admissionServiceError(err)
	}
	if registered != nil {
		registered(row.OperationID)
	}
	// 只收尾已确认登记、且确定没有封存成功的接收。保留原始错误供调用方判断。
	failReceiving := func(cause error) (AdmissionStatus, error) {
		_ = s.rejectFailedCandidate(ctx, row)
		return AdmissionStatus{OperationID: row.OperationID}, cause
	}
	object, err := s.blobs.StageRegisteredPrivateCandidate(ctx, row.ObjectKey, body, admissionMaxBytes)
	if err != nil {
		return failReceiving(err)
	}
	digest, size := object.SHA256(), object.Size()
	repo, repoErr := s.repoByID(ctx, row.RepositoryID)
	if repoErr != nil {
		return failReceiving(ErrAdmissionUnavailable)
	}
	manifest := admissionManifestDigest(row, repo.Format, digest, size)
	eventID := repository.NewSecurityEventID()
	row.ManifestDigest, row.BlobHash, row.SizeBytes, row.StagedEventID = &manifest, &digest, &size, &eventID
	err = s.rows.Write(ctx, func(tx *sqlx.Tx) error {
		user, repo, err := s.authorize(ctx, tx, principal, row.RepositoryID)
		if err != nil {
			return err
		}
		if time.Now().Unix() >= row.ExpiresUnix {
			return ErrAdmissionUnavailable
		}
		// 接收行还没有大小，封存时按实际字节与其他候选的既有占用复核。
		repoBytes, totalBytes, _, _, sumErr := s.rows.SumPendingTx(ctx, tx, row.RepositoryID)
		if sumErr != nil {
			return sumErr
		}
		if repoBytes+size > admissionMaxRepoPendingBytes {
			return &AdmissionLimitError{Dimension: "bytes", Scope: "repo", Current: repoBytes, Limit: admissionMaxRepoPendingBytes}
		}
		if totalBytes+size > admissionMaxTotalPendingBytes {
			return &AdmissionLimitError{Dimension: "bytes", Scope: "total", Current: totalBytes, Limit: admissionMaxTotalPendingBytes}
		}
		if err := s.rows.SealTx(ctx, tx, row); err != nil {
			return err
		}
		event := securityAuditEvent(ctx, row.ActorUserID)
		event.EventID, event.EventVersion, event.EventType = eventID, 1, repository.SecurityEventAdmissionCandidateStaged
		event.OccurredAt = time.Now().UTC()
		event.ActorNameSnapshot, event.AuthMethod = repository.SecurityEventActorNameSnapshot(user.Username), row.AuthMethod
		// 持久凭据层的会话引用留在候选登记中，不假定其编码满足审计对外词表。
		event.CredentialID, event.SessionID = "", ""
		event.RepositoryID, event.OperationID = &row.RepositoryID, row.OperationID
		event.Outcome, event.Committed = "succeeded", "committed"
		return s.events.InsertTx(ctx, tx, event, []repository.SecurityEventObject{{Ordinal: 1, RepositoryID: &row.RepositoryID, CanonicalPath: row.CanonicalPath,
			ObjectKind: "asset", Digest: "sha256:" + digest, SizeBytes: &size, ManifestDigest: manifest, RepositoryNameSnapshot: repo.Name}})
	}, s.commitWhenWritable)
	if errors.Is(err, repository.ErrAdmissionCommitUnknown) {
		observed, readErr := s.observeCommit(ctx, row)
		if readErr == nil && observed.State == "staged" && observed.StagedEventID != nil && *observed.StagedEventID == eventID && observed.ManifestDigest != nil && *observed.ManifestDigest == manifest {
			return admissionStatus(observed), nil
		}
		// 提交回报不明且回读未能确认封存，保留原操作供后续核对。
		return AdmissionStatus{OperationID: row.OperationID}, ErrAdmissionUnavailable
	}
	if err != nil {
		return failReceiving(admissionServiceError(err))
	}
	version := int64(1)
	row.State, row.TargetVersion, row.ManifestVersion = "staged", 2, &version
	return admissionStatus(row), nil
}

// Status 先复核归属和当前发布权限，再做有界单对象对账；不在启动扫描所有文件。
func (s *AdmissionService) Status(ctx context.Context, principal *auth.Principal, operationID string) (AdmissionStatus, error) {
	if err := checkAdmissionPrincipal(principal); err != nil {
		return AdmissionStatus{}, err
	}
	row, err := s.authorizedRow(ctx, principal, operationID)
	if err != nil {
		return AdmissionStatus{}, admissionServiceError(err)
	}
	switch row.State {
	case "receiving":
		if _, active := s.receiving.Load(operationID); row.BootID == s.bootID && active {
			return AdmissionStatus{}, ErrAdmissionUnavailable
		}
		// 单实例重启或同实例接收失败：不能由遗留文件推导接收成功。
		return s.transitionStatus(ctx, principal, row, "rejected", "")
	case "staged":
		repo, repoErr := s.repoByID(ctx, row.RepositoryID)
		if repoErr != nil || row.BlobHash == nil || row.SizeBytes == nil || *row.SizeBytes > admissionMaxBytes || row.ManifestVersion == nil || *row.ManifestVersion != 1 ||
			row.ManifestDigest == nil || *row.ManifestDigest != admissionManifestDigest(row, repo.Format, *row.BlobHash, *row.SizeBytes) {
			return AdmissionStatus{}, ErrAdmissionUnavailable
		}
		// 安全治理：检测经持久 scan_job 认领；租约带递增代次与墙钟。
		workerID := "main-" + s.bootID
		var job repository.AdmissionScanJobRow
		var claimed bool
		now := time.Now().UTC()
		err = s.rows.Write(ctx, func(tx *sqlx.Tx) error {
			latest, e := s.authorizedRowTx(ctx, tx, principal, operationID)
			if e != nil || latest.State != "staged" || latest.TargetVersion != row.TargetVersion {
				return ErrAdmissionUnavailable
			}
			if _, e = s.jobs.EnqueueTx(ctx, tx, repository.AdmissionScanJobRow{
				JobID: uuid.NewString(), OperationID: operationID, ManifestVersion: *row.ManifestVersion,
				Engine: admissionScanEngine, EngineVersion: admissionScanEngineVersion,
				RulesVersion: admissionScanRulesVersion, ParserProfileVersion: admissionScanParserProfile,
				NextRunAtUnix: now.Unix(), CreatedUnix: now.Unix(), UpdatedUnix: now.Unix(),
			}); e != nil {
				return e
			}
			var e2 error
			job, claimed, e2 = s.jobs.ClaimTx(ctx, tx, operationID, *row.ManifestVersion, workerID, admissionScanLease, now)
			return e2
		}, s.commitWhenWritable)
		if err != nil {
			return AdmissionStatus{}, admissionServiceError(err)
		}
		if !claimed {
			// 他人持有有效租约或尝试预算耗尽：无公开结果。
			return AdmissionStatus{}, ErrAdmissionUnavailable
		}
		if !s.acquireGate(ctx, s.verification) {
			_ = s.rows.Write(ctx, func(tx *sqlx.Tx) error {
				_, e := s.jobs.RequeueTx(ctx, tx, job.JobID, job.LeaseGeneration, time.Now().UTC().Add(5*time.Second), "scan_busy", time.Now().UTC())
				return e
			}, s.commitWhenWritable)
			return AdmissionStatus{}, ErrAdmissionUnavailable
		}
		var evidence contentscan.Evidence
		verifyErr := s.blobs.VerifyRegisteredPrivateCandidate(ctx, row.ObjectKey, *row.BlobHash, *row.SizeBytes)
		if verifyErr == nil {
			rc, size, e := s.blobs.OpenRegisteredPrivateCandidate(ctx, row.ObjectKey)
			if e != nil {
				verifyErr = e
			} else {
				evidence, verifyErr = contentscan.Analyze(ctx, rc, size, *row.BlobHash, s.scanner)
				_ = rc.Close()
				if errors.Is(verifyErr, contentscan.ErrInvalid) {
					verifyErr = blobstore.ErrPrivateCandidateIntegrity
				}
			}
		}
		<-s.verification
		// 完成事务：租约代次栅栏 + 事实追加 + 候选转态。
		verdict, integrity, errCode := "approved", "passed", ""
		switch {
		case errors.Is(verifyErr, blobstore.ErrPrivateCandidateIntegrity):
			verdict, integrity, errCode = "rejected", "failed", admissionIntegrityFailed
		case errors.Is(verifyErr, contentscan.ErrReview):
			verdict = "pending_review"
			verifyErr = nil
		case verifyErr != nil:
			verdict, integrity = "", "unknown" // 可重试故障退回 queued
		case time.Now().Unix() >= row.ExpiresUnix:
			verdict = "" // 到期走候选 expired 路径
		}
		var outcome AdmissionStatus
		werr := s.rows.Write(ctx, func(tx *sqlx.Tx) error {
			if integrity != "unknown" {
				factOrdinal, e := s.jobs.CountFactsTx(ctx, tx, job.JobID)
				if e != nil {
					return e
				}
				completed, missing := int64(1), "[]"
				if integrity != "passed" {
					completed, missing = 0, `["integrity"]`
				}
				fv := verdict
				if fv == "" {
					fv = "rejected"
				}
				findings := "[]"
				if len(evidence.Rules) > 0 {
					raw, err := json.Marshal(evidence.Rules)
					if err != nil {
						return err
					}
					findings = string(raw)
				}
				if e = s.jobs.InsertFactTx(ctx, tx, repository.AdmissionScanFactRow{
					JobID: job.JobID, Ordinal: factOrdinal + 1, LeaseGeneration: job.LeaseGeneration,
					ObjectDigest: *row.BlobHash, CoverageRequired: 1,
					CoverageCompleted: completed, CoverageMissing: missing, Integrity: integrity,
					Verdict: fv, Findings: findings, WorkerID: workerID, ObservedAtUnix: time.Now().UTC().Unix(),
				}); e != nil {
					return e
				}
			}
			if verdict == "" {
				// 可重试故障或到期：退回队列（到期由下方候选转态处理）。
				reason := "retryable"
				if errors.Is(verifyErr, contentscan.ErrBlocked) {
					reason = "scan_environment_blocked"
				}
				ok, e := s.jobs.RequeueTx(ctx, tx, job.JobID, job.LeaseGeneration, time.Now().UTC(), reason, time.Now().UTC())
				if e != nil {
					return e
				}
				if !ok {
					return ErrAdmissionUnavailable // 代次不匹配：迟到结果不生效
				}
				return nil
			}
			ok, e := s.jobs.CompleteTx(ctx, tx, job.JobID, job.LeaseGeneration, verdict, errCode, time.Now().UTC())
			if e != nil {
				return e
			}
			if !ok {
				return ErrAdmissionUnavailable // 租约被接管：本次结果作废
			}
			if verdict == "rejected" {
				outcome, e = s.transitionStatusTx(ctx, tx, principal, row, "rejected", admissionIntegrityFailed)
				return e
			}
			outcome, e = s.transitionStatusTx(ctx, tx, principal, row, "awaiting_review", "")
			return e
		}, s.commitWhenWritable)
		if werr == nil && errors.Is(verifyErr, contentscan.ErrBlocked) {
			return AdmissionStatus{}, errors.Join(ErrAdmissionUnavailable, contentscan.ErrBlocked)
		}
		if werr != nil {
			if verifyErr != nil && !errors.Is(verifyErr, blobstore.ErrPrivateCandidateIntegrity) {
				return AdmissionStatus{}, ErrAdmissionUnavailable
			}
			return AdmissionStatus{}, admissionServiceError(werr)
		}
		if verifyErr != nil && !errors.Is(verifyErr, blobstore.ErrPrivateCandidateIntegrity) {
			return AdmissionStatus{}, ErrAdmissionUnavailable
		}
		if time.Now().Unix() >= row.ExpiresUnix && verdict == "" {
			return s.transitionStatus(ctx, principal, row, "expired", "")
		}
		return outcome, nil
	case "awaiting_review":
		if time.Now().Unix() >= row.ExpiresUnix {
			return s.transitionStatus(ctx, principal, row, "expired", "")
		}
		return admissionStatus(row), nil
	case "rejected", "expired", "published":
		return admissionStatus(row), nil
	default:
		return AdmissionStatus{}, ErrAdmissionUnavailable
	}
}

func (s *AdmissionService) authorizedRow(ctx context.Context, p *auth.Principal, operationID string) (row repository.AdmissionCandidateRow, err error) {
	err = s.rows.Read(ctx, func(tx *sqlx.Tx) error {
		var readErr error
		row, readErr = s.authorizedRowTx(ctx, tx, p, operationID)
		return readErr
	})
	return row, err
}

func (s *AdmissionService) authorizedRowTx(ctx context.Context, tx *sqlx.Tx, p *auth.Principal, operationID string) (repository.AdmissionCandidateRow, error) {
	// 凭据复验先于格式和归属裁决，且凭据、候选和发布权限使用同一事务视图。
	user, err := s.revalidatePrincipal(ctx, tx, p)
	if err != nil {
		return repository.AdmissionCandidateRow{}, err
	}
	id, err := uuid.Parse(operationID)
	if err != nil || id.Version() != 4 || id.String() != operationID {
		return repository.AdmissionCandidateRow{}, repository.ErrNotFound
	}
	row, err := s.rows.GetTx(ctx, tx, operationID, user.ID)
	if err != nil {
		return repository.AdmissionCandidateRow{}, err
	}
	if _, err := s.authorizeRepository(ctx, tx, user, row.RepositoryID); err != nil {
		return repository.AdmissionCandidateRow{}, err
	}
	return row, nil
}

func (s *AdmissionService) authorize(ctx context.Context, tx *sqlx.Tx, p *auth.Principal, repoID int64) (*repository.User, *repository.Repository, error) {
	user, err := s.revalidatePrincipal(ctx, tx, p)
	if err != nil {
		return nil, nil, err
	}
	repo, err := s.authorizeRepository(ctx, tx, user, repoID)
	return user, repo, err
}

func (s *AdmissionService) revalidatePrincipal(ctx context.Context, tx *sqlx.Tx, p *auth.Principal) (*repository.User, error) {
	if err := checkAdmissionPrincipal(p); err != nil {
		return nil, err
	}
	user, err := s.users.RevalidateCredentialTx(ctx, tx, p.CredentialProof())
	if errors.Is(err, repository.ErrCredentialRejected) {
		return nil, ErrAdmissionUnauthenticated
	}
	if err != nil {
		return nil, err
	}
	if user.ID != p.UserID || user.WebLoginDisabled {
		return nil, ErrAdmissionForbidden
	}
	return user, nil
}

func (s *AdmissionService) authorizeRepository(ctx context.Context, tx *sqlx.Tx, user *repository.User, repoID int64) (*repository.Repository, error) {
	repo, err := s.repos.GetByIDTx(tx, repoID)
	if err != nil {
		return nil, err
	}
	if repo.Type != "hosted" || !admissionFormatAllowed(repo.Format) || !repo.Online {
		return nil, repository.ErrNotFound
	}
	if user.Role != "admin" {
		allowed, err := repository.AdmissionPublishGrantTx(ctx, tx, repo.ID, user.ID)
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, repository.ErrNotFound
		}
	}
	return repo, nil
}

func (s *AdmissionService) transitionStatus(ctx context.Context, p *auth.Principal, row repository.AdmissionCandidateRow, state, code string) (AdmissionStatus, error) {
	err := s.rows.Write(ctx, func(tx *sqlx.Tx) error {
		current, err := s.authorizedRowTx(ctx, tx, p, row.OperationID)
		if err != nil {
			return err
		}
		if current.RepositoryID != row.RepositoryID || current.TargetVersion != row.TargetVersion || current.State != row.State {
			return repository.ErrNotFound
		}
		return s.rows.TransitionTx(ctx, tx, row, state, code)
	}, s.commitWhenWritable)
	if errors.Is(err, repository.ErrAdmissionCommitUnknown) || errors.Is(err, repository.ErrNotFound) {
		observed, readErr := s.authorizedRow(ctx, p, row.OperationID)
		if readErr != nil {
			return AdmissionStatus{}, admissionServiceError(readErr)
		}
		if observed.State == state && observed.ErrorCode == code && observed.TargetVersion == row.TargetVersion+1 {
			return admissionStatus(observed), nil
		}
		return AdmissionStatus{}, ErrAdmissionUnavailable
	}
	if err != nil {
		return AdmissionStatus{}, admissionServiceError(err)
	}
	row.State, row.ErrorCode, row.TargetVersion = state, code, row.TargetVersion+1
	return admissionStatus(row), nil
}

// transitionStatusTx 在既有写事务内复核归属/版本/当前态后转态。
func (s *AdmissionService) transitionStatusTx(ctx context.Context, tx *sqlx.Tx, p *auth.Principal, row repository.AdmissionCandidateRow, state, code string) (AdmissionStatus, error) {
	current, err := s.authorizedRowTx(ctx, tx, p, row.OperationID)
	if err != nil {
		return AdmissionStatus{}, err
	}
	if current.RepositoryID != row.RepositoryID || current.TargetVersion != row.TargetVersion || current.State != row.State {
		return AdmissionStatus{}, repository.ErrNotFound
	}
	if err := s.rows.TransitionTx(ctx, tx, row, state, code); err != nil {
		return AdmissionStatus{}, err
	}
	row.State, row.ErrorCode, row.TargetVersion = state, code, row.TargetVersion+1
	return admissionStatus(row), nil
}

func (s *AdmissionService) observeCommit(ctx context.Context, row repository.AdmissionCandidateRow) (observed repository.AdmissionCandidateRow, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	err = s.rows.Read(ctx, func(tx *sqlx.Tx) error {
		var readErr error
		observed, readErr = s.rows.GetTx(ctx, tx, row.OperationID, row.ActorUserID)
		if readErr == nil && (observed.ObjectKey != row.ObjectKey || observed.RepositoryID != row.RepositoryID || observed.BootID != row.BootID) {
			return ErrAdmissionUnavailable
		}
		return readErr
	})
	return observed, err
}

func (s *AdmissionService) commitWhenWritable(commit func() error) error {
	if s.freeze == nil {
		return ErrAdmissionUnavailable
	}
	// 只把短数据库提交与冻结线性排序，不在此边界内接收/校验文件。
	s.freeze.mu.RLock()
	defer s.freeze.mu.RUnlock()
	if s.freeze.snapshotLocked().Frozen {
		return ErrWriteFrozen
	}
	if s.freeze.base != nil {
		if err := s.freeze.base.RequireBusinessWrite(); err != nil {
			return err
		}
	}
	return commit()
}

func checkAdmissionPrincipal(p *auth.Principal) error {
	if p == nil || p.UserID <= 0 {
		return ErrAdmissionUnauthenticated
	}
	switch {
	case p.Kind == auth.KindSession && p.AuthSource == auth.AuthSourceWebJWT:
		if p.WebLoginDisabled {
			return ErrAdmissionForbidden
		}
		if p.JTI == "" || p.SessionID == "" {
			return ErrAdmissionUnauthenticated
		}
	case p.Kind == auth.KindToken && p.TokenID > 0:
		// 机器凭据：凭据位由 TokenID 承载，协议写入口允许提交候选。
	case p.Kind == auth.KindInternal:
		// 内部批写入口（迁移导入）：身份绑定任务发起人，
		// 每次接收仍按当前 ACL 复核发布权。
	case p.Kind == "" && p.AuthSource == auth.AuthSourceBasic:
		// 协议 Basic 口令主体：口令在锁外核验，凭据位由账号代次承载，
		// 与 token 主体同等地按 ACL 复核发布权。
	default:
		return ErrAdmissionForbidden
	}
	return nil
}

func admissionServiceError(err error) error {
	var limit *AdmissionLimitError
	if errors.As(err, &limit) {
		return limit
	}
	for _, known := range []error{ErrAdmissionUnauthenticated, ErrAdmissionForbidden, ErrAdmissionUnavailable, ErrAdmissionLimit, repository.ErrNotFound, ErrWriteFrozen, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, known) {
			return known
		}
	}
	return ErrAdmissionUnavailable
}

func admissionStatus(r repository.AdmissionCandidateRow) AdmissionStatus {
	return AdmissionStatus{OperationID: r.OperationID, RepositoryID: r.RepositoryID, State: r.State, TargetVersion: r.TargetVersion, ManifestVersion: r.ManifestVersion,
		ManifestDigest: r.ManifestDigest, ExpiresAt: time.Unix(r.ExpiresUnix, 0).UTC(), ErrorCode: r.ErrorCode, PublishedAssetID: r.PublishedAssetID}
}

// 准入候选的规范路径比审计事件路径更严：审计须覆盖制品键的全部合法字符（含
// `#` 这类文件名），候选登记则不接受 `#`——其在若干协议坐标中另有含义，
// 入选范围按规范收窄而不是随制品键全集放行。
func validAdmissionPath(p string) bool {
	return repository.ValidSecurityEventPath(p) && !strings.Contains(p, "#") && path.Clean(p) == p
}

func admissionManifestDigest(r repository.AdmissionCandidateRow, format, hash string, size int64) string {
	// 固定顺序、类型与编码版本；输入摘要不会被误作完整清单摘要。
	data, _ := json.Marshal([]any{"jianartifact.private-raw-manifest.v1", r.RepositoryID, format, "asset.put", r.CanonicalPath, "input", r.ContentType, "sha256:" + hash, size})
	return fmt.Sprintf("sha256:%x", sha256.Sum256(data))
}

// ── 安全治理 最小准入流水线：检测结论 + 管理员审批 + 提升发布 ─────────────────

var ErrAdmissionDecisionRejected = errors.New("准入裁决被拒")

// Decide 管理员处置候选：awaiting_review → approve（提升字节为公开资产）或 reject。
// reason 必填；批准在最终事务内先复核仓库与权限，再把状态与资产引用同事务裁决。
const admissionConfirmTTL = 5 * time.Minute

// AdmissionDecisionPreview 裁决预览结果：可行性、阻塞项与短效单次确认令牌。
type AdmissionDecisionPreview struct {
	Feasible bool
	Blockers []string
	Token    string
	Expires  time.Time
}

// DecidePreview 核验待审状态并签发绑定主体/动作/版本/摘要/规则与有效期的确认令牌；预览不改候选。
func (s *AdmissionService) DecidePreview(ctx context.Context, p *auth.Principal, operationID, action, reason string) (AdmissionDecisionPreview, error) {
	out := AdmissionDecisionPreview{Blockers: []string{}}
	if p == nil || p.UserID <= 0 || p.Role != "admin" {
		return out, ErrAdmissionForbidden
	}
	if reason == "" || (action != "approve" && action != "reject") {
		return out, ErrValidation
	}
	var row repository.AdmissionCandidateRow
	err := s.rows.Read(ctx, func(tx *sqlx.Tx) error {
		r, e := s.rows.GetAnyTx(ctx, tx, operationID)
		if e != nil {
			return e
		}
		row = r
		return nil
	})
	if err != nil {
		return out, repository.ErrNotFound
	}
	feasible := row.State == "awaiting_review" && row.ManifestDigest != nil && row.BlobHash != nil && row.SizeBytes != nil
	if !feasible {
		out.Blockers = append(out.Blockers, "candidate_not_awaiting_review")
		return out, nil
	}
	expires := time.Now().UTC().Add(admissionConfirmTTL)
	payload := fmt.Sprintf("%d|%s|%s|%d|%s|%s|%d", p.UserID, operationID, action, row.TargetVersion, *row.ManifestDigest, admissionScanRulesVersion, expires.Unix())
	sig := hmac.New(sha256.New, s.confirmKey)
	sig.Write([]byte(payload))
	out.Feasible = true
	out.Token = base64.RawURLEncoding.EncodeToString([]byte(payload)) + "." + base64.RawURLEncoding.EncodeToString(sig.Sum(nil))
	out.Expires = expires
	return out, nil
}

// verifyConfirmToken 验签并比对绑定字段；返回单次令牌 ID（payload 整体）。
func (s *AdmissionService) verifyConfirmToken(p *auth.Principal, operationID, action string, row repository.AdmissionCandidateRow, token string) (string, error) {
	parts := strings.SplitN(token, ".", 2)
	if len(parts) != 2 {
		return "", ErrConfirmationStale
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return "", ErrConfirmationStale
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", ErrConfirmationStale
	}
	sig := hmac.New(sha256.New, s.confirmKey)
	sig.Write(raw)
	if !hmac.Equal(sig.Sum(nil), sigBytes) {
		return "", ErrConfirmationStale
	}
	fields := strings.Split(string(raw), "|")
	if len(fields) != 7 {
		return "", ErrConfirmationStale
	}
	uid, e1 := strconv.ParseInt(fields[0], 10, 64)
	tv, e2 := strconv.ParseInt(fields[3], 10, 64)
	exp, e3 := strconv.ParseInt(fields[6], 10, 64)
	if e1 != nil || e2 != nil || e3 != nil {
		return "", ErrConfirmationStale
	}
	op, act, md, rv := fields[1], fields[2], fields[4], fields[5]
	if uid != p.UserID || op != operationID || act != action || time.Now().Unix() >= exp {
		return "", ErrConfirmationStale
	}
	if row.ManifestDigest == nil || md != *row.ManifestDigest || tv != row.TargetVersion || rv != admissionScanRulesVersion {
		return "", ErrConfirmationStale
	}
	return parts[0], nil
}

func (s *AdmissionService) Decide(ctx context.Context, p *auth.Principal, operationID, action, reason, confirmToken string) (AdmissionStatus, error) {
	if p == nil || p.UserID <= 0 || p.Role != "admin" {
		return AdmissionStatus{}, ErrAdmissionForbidden
	}
	if reason == "" || (action != "approve" && action != "reject") {
		return AdmissionStatus{}, ErrValidation
	}
	var row repository.AdmissionCandidateRow
	err := s.rows.Read(ctx, func(tx *sqlx.Tx) error {
		r, err := s.rows.GetAnyTx(ctx, tx, operationID)
		if err != nil {
			return err
		}
		row = r
		return nil
	})
	if err != nil {
		return AdmissionStatus{}, repository.ErrNotFound
	}
	if row.State != "awaiting_review" {
		return AdmissionStatus{}, ErrAdmissionDecisionRejected
	}
	if row.BlobHash == nil || row.SizeBytes == nil {
		return AdmissionStatus{}, ErrAdmissionUnavailable
	}
	// 安全治理：确认令牌绑定主体/动作/版本/摘要/规则/有效期，登记单次消费后才允许推进。
	tokenID, err := s.verifyConfirmToken(p, operationID, action, row, confirmToken)
	if err != nil {
		return AdmissionStatus{}, err
	}
	if action == "reject" {
		err = s.rows.Write(ctx, func(tx *sqlx.Tx) error {
			if e := s.consumeDecisionTx(ctx, tx, p, row, tokenID, false); e != nil {
				return e
			}
			return s.rows.TransitionTx(ctx, tx, row, "rejected", "manual_reject")
		}, s.commitWhenWritable)
		if err != nil {
			return AdmissionStatus{}, err
		}
		row.State = "rejected"
		row.ErrorCode = "manual_reject"
		row.TargetVersion++
		return admissionStatus(row), nil
	}
	if s.assets == nil {
		return AdmissionStatus{}, ErrAdmissionUnavailable
	}
	if err := s.recheckInitiatorPublish(ctx, row); err != nil {
		return AdmissionStatus{}, err
	}
	if err := s.blobs.VerifyRegisteredPrivateCandidate(ctx, row.ObjectKey, *row.BlobHash, *row.SizeBytes); err != nil {
		return AdmissionStatus{}, admissionServiceError(err)
	}
	rc, size, err := s.blobs.OpenRegisteredPrivateCandidate(ctx, row.ObjectKey)
	if err != nil {
		return AdmissionStatus{}, ErrAdmissionUnavailable
	}
	defer rc.Close()
	repo, err := s.repoByID(ctx, row.RepositoryID)
	if err != nil {
		return AdmissionStatus{}, ErrAdmissionUnavailable
	}
	// 不能将需要协议专用索引或清单的包当作裸文件人工提升。
	if repo.Format != "raw" && repo.Format != "maven" {
		return AdmissionStatus{}, ErrAdmissionDecisionRejected
	}
	asset, err := s.assets.PutWithCommitHook(repo.Name, row.CanonicalPath, io.LimitReader(rc, size), row.ContentType, func(a *repository.Asset) repository.MutationCompletionHook {
		return func(tx *sqlx.Tx) error {
			if a.RepositoryID != row.RepositoryID || a.Size != *row.SizeBytes || a.BlobHash != *row.BlobHash || a.Path != row.CanonicalPath {
				return ErrConfirmationStale
			}
			if e := s.consumeDecisionTx(ctx, tx, p, row, tokenID, true); e != nil {
				return e
			}
			id, e := s.rows.PublishedAssetIDTx(ctx, tx, *a, repo.Format)
			if e != nil {
				return e
			}
			row.PublishedAssetID = &id
			return s.rows.TransitionTx(ctx, tx, row, "published", "")
		}
	})
	if err != nil {
		return AdmissionStatus{}, err
	}
	row.PublishedAssetID = &asset.ID
	row.State = "published"
	row.TargetVersion++
	return admissionStatus(row), nil
}

// recheckInitiatorPublish 提升点复核：原发起人当前必须仍是活动账号且持目标仓
// 发布授权（管理员直接通过，其余按 admission_publish_grant 实时裁决）。
func (s *AdmissionService) recheckInitiatorPublish(ctx context.Context, row repository.AdmissionCandidateRow) error {
	return s.rows.Read(ctx, func(tx *sqlx.Tx) error {
		var u repository.User
		if err := tx.GetContext(ctx, &u, `SELECT id, username, role, status FROM user WHERE id=?`, row.ActorUserID); err != nil {
			return admissionServiceError(err)
		}
		if u.Status != "active" {
			return ErrAdmissionForbidden
		}
		if u.Role == "admin" {
			return nil
		}
		allowed, err := repository.AdmissionPublishGrantTx(ctx, tx, row.RepositoryID, u.ID)
		if err != nil {
			return err
		}
		if !allowed {
			return ErrAdmissionForbidden
		}
		return nil
	})
}

func (s *AdmissionService) repoByID(ctx context.Context, id int64) (*repository.Repository, error) {
	return s.repos.GetByID(id)
}

// ErrAdmissionIntegrityRejected 表示隔离检测裁定硬完整性失败；上传方得到非成功响应。
var ErrAdmissionIntegrityRejected = errors.New("候选完整性裁定失败")

// admissionReapInterval 是僵尸候选回收的最小间隔：挂在写入热路径上时最多每分钟清理一次。
const admissionReapInterval = time.Minute

// 仅同进程中已不活跃的接收使用该超时。已封存和待审候选按登记期限处理。
const admissionDefaultStuckTimeoutSeconds = 3600

// ReapStale 收尾旧进程和超时的非活跃接收，推进已到期候选，保留原操作号和历史。
// 返回本轮归还的名额数。终态私有字节的分批清扫不影响配额：行离开三态时
// 条数与字节占用就已从 SumPendingTx 归还，清扫只决定磁盘何时真正释放。
func (s *AdmissionService) ReapStale(ctx context.Context) (int, error) {
	now := time.Now()
	last := s.lastReapUnix.Load()
	if last != 0 && now.Unix()-last < int64(admissionReapInterval/time.Second) {
		return 0, nil
	}
	// 抢到节流窗口的调用者才执行清理，其余并发调用直接返回。
	if !s.lastReapUnix.CompareAndSwap(last, now.Unix()) {
		return 0, nil
	}
	stuckBefore := now.Unix() - s.stuckTimeoutSeconds
	doomedReceiving := make(map[string]struct{})
	var expired []string
	var terminal []repository.AdmissionCandidateRow
	reaped := 0
	err := s.rows.Write(ctx, func(tx *sqlx.Tx) error {
		// 活跃接收是进程内存态，仓储层看不到，只能在领域层剔除。
		activeReceiving := func(row repository.AdmissionCandidateRow) bool {
			if row.BootID != s.bootID {
				return false
			}
			_, active := s.receiving.Load(row.OperationID)
			return active
		}
		staleReceiving, reapErr := s.rows.SelectStaleReceivingTx(ctx, tx, s.bootID, stuckBefore)
		if reapErr != nil {
			return reapErr
		}
		for _, row := range staleReceiving {
			if activeReceiving(row) {
				continue
			}
			doomedReceiving[row.OperationID] = struct{}{}
		}
		expiredRows, reapErr := s.rows.SelectExpiredPendingTx(ctx, tx, now.Unix())
		if reapErr != nil {
			return reapErr
		}
		for _, row := range expiredRows {
			if row.State == "receiving" {
				// 接收未完成就过期：归入拒绝而非到期，语义上仍是「从未封存成功」。
				if activeReceiving(row) {
					continue
				}
				doomedReceiving[row.OperationID] = struct{}{}
				continue
			}
			expired = append(expired, row.OperationID)
		}
		// 接收中断没有可解释的失败码：内容从未封存过，既不是完整性失败也不是
		// 人工驳回，error_code 留空才符合「仅意图不算封存」的语义。
		if len(doomedReceiving) > 0 {
			ids := make([]string, 0, len(doomedReceiving))
			for id := range doomedReceiving {
				ids = append(ids, id)
			}
			n, transErr := s.rows.TransitionCandidatesTx(ctx, tx, ids, "rejected", "")
			if transErr != nil {
				return transErr
			}
			reaped += n
		}
		if len(expired) > 0 {
			n, transErr := s.rows.TransitionCandidatesTx(ctx, tx, expired, "expired", "")
			if transErr != nil {
				return transErr
			}
			reaped += n
		}
		var termErr error
		terminal, termErr = s.rows.SelectUnsweptTerminalKeysTx(ctx, tx)
		return termErr
	}, s.commitWhenWritable)
	if err != nil {
		// 本轮未完成状态推进，允许下一次请求或调度立即重试。
		s.lastReapUnix.CompareAndSwap(now.Unix(), last)
		return 0, err
	}
	// 清扫归还终态私有字节：published 副本与活动存储重复，rejected/expired
	// 的内容已无任何推进方。登记历史、扫描事实与审批回执都在库内行上，
	// 不随字节归还而消失；活跃保全先赢，命中保全的行本轮跳过。
	// 删除成功（含文件本就不存在，RemoveRegisteredPrivateCandidate 幂等）
	// 才置标记；删除失败不标记，下轮回收自然重试。
	var swept []string
	var sweepErr error
	for _, row := range terminal {
		if err := s.blobs.RemoveRegisteredPrivateCandidate(ctx, row.ObjectKey); err != nil {
			sweepErr = err
			continue
		}
		swept = append(swept, row.OperationID)
	}
	if len(swept) > 0 {
		// 标记必须与字节删除分两事务：文件删在库事务外（短事务约束），
		// 若同事务先置标记而进程崩在删文件前，字节将永久泄漏且再无人发现。
		// 反过来「先删后标」的最坏结局只是下轮幂等重删一次已不存在的文件。
		if markErr := s.rows.Write(ctx, func(tx *sqlx.Tx) error {
			return s.rows.MarkBytesSweptTx(ctx, tx, swept)
		}, s.commitWhenWritable); markErr != nil {
			return reaped, markErr
		}
	}
	return reaped, sweepErr
}

// IntakeCandidate 是 Raw hosted 写入的准入入口：私有接收→隔离完整性裁定。
// 返回处于 awaiting_review 的候选行；受损内容落 rejected 且不返回字节。
func (s *AdmissionService) IntakeCandidate(ctx context.Context, principal *auth.Principal, repositoryID int64, canonicalPath, contentType string, body io.Reader) (repository.AdmissionCandidateRow, error) {
	prepared, err := s.Prepare(ctx, principal, repositoryID, canonicalPath, contentType, body, nil)
	if err != nil {
		return repository.AdmissionCandidateRow{}, err
	}
	// 同步入口还没有把候选交给发布方。失败时仅尝试关闭本次已确认的版本，
	// 不能按回读出的最新状态追赶重试，否则可能覆盖并发裁决或未决提交。
	abort := func(confirmed AdmissionStatus) {
		source, _ := auditctx.SourceFrom(ctx)
		snapshot, _ := source.Snapshot()
		_ = s.rejectFailedCandidate(ctx, repository.AdmissionCandidateRow{
			OperationID: prepared.OperationID, BootID: s.bootID, ActorUserID: principal.UserID, RepositoryID: repositoryID,
			OriginRequestID: snapshot.OriginRequestID, CanonicalPath: canonicalPath, ManifestDigest: prepared.ManifestDigest,
			State: confirmed.State, TargetVersion: confirmed.TargetVersion,
		})
	}
	status, err := s.Status(ctx, principal, prepared.OperationID)
	if err != nil {
		abort(prepared)
		return repository.AdmissionCandidateRow{}, err
	}
	switch status.State {
	case "awaiting_review":
	case "rejected":
		return repository.AdmissionCandidateRow{}, ErrAdmissionIntegrityRejected
	default:
		return repository.AdmissionCandidateRow{}, ErrAdmissionUnavailable
	}
	row, err := s.authorizedRow(ctx, principal, prepared.OperationID)
	if err != nil {
		abort(status)
		return repository.AdmissionCandidateRow{}, admissionServiceError(err)
	}
	if row.State != status.State || row.TargetVersion != status.TargetVersion || row.BootID != s.bootID {
		return repository.AdmissionCandidateRow{}, ErrAdmissionUnavailable
	}
	if err = s.requireAutomatic(ctx, row); err != nil {
		// 只有明确待人工审核的记录占用私有配额，损坏或无有效回执时关闭本次已确认的版本。
		var review *ReviewRequired
		if !errors.As(err, &review) {
			abort(status)
		}
		return repository.AdmissionCandidateRow{}, err
	}
	return row, nil
}

// IntakeInternalCandidate 是内部批写入口的接收变体：HTTP 上下文没有来源快照时，
// 由调用方以任务记录的发起快照显式注入（迁移导入等后台写入口，安全治理 §3.6）。
func (s *AdmissionService) IntakeInternalCandidate(ctx context.Context, principal *auth.Principal, source auditctx.Source, repositoryID int64, canonicalPath, contentType string, body io.Reader) (repository.AdmissionCandidateRow, error) {
	return s.IntakeCandidate(auditctx.WithSource(ctx, source), principal, repositoryID, canonicalPath, contentType, body)
}

// PromoteBytes 复核完整性后打开封存字节供提升读取；调用方负责发布及 MarkPublished。
func (s *AdmissionService) PromoteBytes(ctx context.Context, row repository.AdmissionCandidateRow) (io.ReadCloser, int64, error) {
	if row.State != "awaiting_review" || row.BlobHash == nil || row.SizeBytes == nil {
		return nil, 0, ErrAdmissionUnavailable
	}
	if err := s.requireAutomatic(ctx, row); err != nil {
		return nil, 0, err
	}
	if err := s.blobs.VerifyRegisteredPrivateCandidate(ctx, row.ObjectKey, *row.BlobHash, *row.SizeBytes); err != nil {
		return nil, 0, ErrAdmissionUnavailable
	}
	rc, size, err := s.blobs.OpenRegisteredPrivateCandidate(ctx, row.ObjectKey)
	if err != nil {
		return nil, 0, ErrAdmissionUnavailable
	}
	return rc, size, nil
}

// MarkPublished 在提升字节已被发布链提交后同事务置 published 并持久化资产号。
func (s *AdmissionService) MarkPublished(ctx context.Context, principal *auth.Principal, row repository.AdmissionCandidateRow, assetID int64) (AdmissionStatus, error) {
	row.PublishedAssetID = &assetID
	return s.transitionStatus(ctx, principal, row, "published", "")
}

// admissionFormatAllowed 是获准走私有候选准入的协议格式集合。
func admissionFormatAllowed(format string) bool { return AdmissionFormatAllowed(format) }

// AdmissionFormatAllowed 是获准走私有候选准入的协议格式集合。
func AdmissionFormatAllowed(format string) bool {
	switch format {
	case "raw", "maven", "cargo", "npm", "docker", "nuget", "pypi":
		return true
	}
	return false
}
