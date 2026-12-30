package ledger

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/read/aggregate"
	"github.com/fishdivinity/beehive/internal/store"
)

const (
	// RoleOwner / RoleEditor 是 Phase 1 的全部账本角色。
	RoleOwner = "owner"
	// RoleEditor 是账本成员可编辑共享内容的角色标识。
	RoleEditor = "editor"

	// InviteCodeAlphabet 排除了 O/0/I/1；长度 32 恰好可用随机字节低 5 位无偏取样。
	InviteCodeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	// InviteCodeLength 是邀请码的字符数。
	InviteCodeLength = 6

	// MaxActiveInvitesPerLedger 是单个账本同时有效的邀请码上限。
	MaxActiveInvitesPerLedger = 10
	// MemberLimit 是单个共享账本的成员人数上限。
	MemberLimit = 5

	defaultShareOrigin = "https://count.beejz.com"
	defaultAPIPrefix   = "/api/v1"

	metricInvitesCreated     = "beecount_shared_ledger_invites_created_total"
	metricInvitesRevoked     = "beecount_shared_ledger_invites_revoked_total"
	metricInvitesAccepted    = "beecount_shared_ledger_invites_accepted_total"
	metricInvitesRateLimited = "beecount_shared_ledger_invites_rate_limited_total"
	metricInvitesLockouts    = "beecount_shared_ledger_invites_lockouts_total"
	metricMemberRemoved      = "beecount_shared_ledger_member_removed_total"
	metricAccessDenied       = "beecount_shared_ledger_access_denied_total"
)

// ErrInvalidTZOffset 表示 tz_offset_minutes 超出契约范围 [-720, 840]。
var ErrInvalidTZOffset = errors.New("invalid tz_offset_minutes")

// Error 是带 HTTP 状态的业务失败，消息即契约 detail。
type Error struct {
	Status  int
	Message string
	// Headers 是需要随错误信封一起发出的响应头（如 429 的 Retry-After）。
	Headers map[string]string
}

func (e *Error) Error() string { return fmt.Sprintf("%d %s", e.Status, e.Message) }

func httpError(status int, message string) *Error {
	return &Error{Status: status, Message: message}
}

// Options 注入时钟、分享域名、API 前缀、邀请码生成器（测试可替换生成器覆盖碰撞分支）与指标注册表。
type Options struct {
	Now           func() time.Time
	ShareOrigin   string
	APIPrefix     string
	CodeGenerator func() string
	Metrics       *httpx.Metrics
	// InviteRateLimit 缺省（零值）逐项回退上游默认限流参数。
	InviteRateLimit InviteRateLimitConfig
}

// Service 承载共享账本域业务；所有 SQL 都经由 store 包内的 helper 在单事务内执行。
type Service struct {
	st            *store.Store
	now           func() time.Time
	shareOrigin   string
	apiPrefix     string
	codeGenerator func() string
	metrics       *httpx.Metrics
	inviteLimits  InviteRateLimitConfig
	inviteLimiter *InviteRedeemRateLimiter
}

// New 构造共享账本业务服务。
func New(st *store.Store, opts Options) *Service {
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	origin := strings.TrimSpace(opts.ShareOrigin)
	if origin == "" {
		origin = defaultShareOrigin
	}
	prefix := strings.TrimRight(strings.TrimSpace(opts.APIPrefix), "/")
	if prefix == "" {
		prefix = defaultAPIPrefix
	}
	gen := opts.CodeGenerator
	if gen == nil {
		gen = GenerateInviteCode
	}
	return &Service{
		st:            st,
		now:           now,
		shareOrigin:   origin,
		apiPrefix:     prefix,
		codeGenerator: gen,
		metrics:       opts.Metrics,
		inviteLimits:  opts.InviteRateLimit.Normalized(),
		inviteLimiter: NewInviteRedeemRateLimiter(now),
	}
}

// Now 返回 UTC 当前时间。
func (s *Service) Now() time.Time { return s.now().UTC() }

func (s *Service) incCounter(name string) {
	if s.metrics != nil {
		s.metrics.Inc(name, 1)
	}
}

func (s *Service) incLabeled(name string, labels map[string]string) {
	if s.metrics != nil {
		s.metrics.IncLabeled(name, labels, 1)
	}
}

// requireLedgerAccessTx 统一做成员/角色校验并计访问拒绝指标，避免各端点各自查询导致漏计或双计。
// 仅当账本存在但调用方未通过成员/角色校验时计 access_denied 一次；账本不存在不计。
// ownerOnly=true 时任何未通过（非成员或非 owner）都记 reason="role"；否则记 reason="not_member"。
func (s *Service) requireLedgerAccessTx(
	ctx context.Context, tx *sql.Tx, callerID, ledgerExternal string, ownerOnly bool,
) (*store.SharedLedgerAccess, error) {
	access, err := store.SharedLedgerAccessTx(ctx, tx, callerID, ledgerExternal)
	if err != nil {
		return nil, err
	}
	if access != nil && (!ownerOnly || access.Role == RoleOwner) {
		return access, nil
	}
	exists, err := store.SharedLedgerExistsByExternalIDTx(ctx, tx, ledgerExternal)
	if err != nil {
		return nil, err
	}
	if exists {
		reason := "not_member"
		if ownerOnly {
			reason = "role"
		}
		s.incLabeled(metricAccessDenied, map[string]string{"reason": reason})
	}
	return nil, httpError(404, "Ledger not found")
}

// GenerateInviteCode 生成 6 位邀请码。
func GenerateInviteCode() string {
	var buf [InviteCodeLength]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return ""
	}
	out := make([]byte, InviteCodeLength)
	for i, b := range buf {
		out[i] = InviteCodeAlphabet[int(b)&31]
	}
	return string(out)
}

// NormalizeInviteCode 去空白与 '-' 后转大写。
func NormalizeInviteCode(code string) string {
	var b strings.Builder
	for _, r := range code {
		if r == '-' || unicode.IsSpace(r) {
			continue
		}
		b.WriteRune(r)
	}
	return strings.ToUpper(b.String())
}

// FormatInviteCode 把 6 位码显示成 "ABC 123"。
func FormatInviteCode(code string) string {
	runes := []rune(code)
	if len(runes) == InviteCodeLength {
		return string(runes[:3]) + " " + string(runes[3:])
	}
	return code
}

func (s *Service) shareURL(code string) string {
	return strings.TrimRight(s.shareOrigin, "/") + "/invite/" + code
}

func formatTime(t time.Time) string { return httpx.FormatTime(t) }

func formatOptionalTime(t *time.Time) *string {
	if t == nil {
		return nil
	}
	v := httpx.FormatTime(*t)
	return &v
}

func displayNameFromInfo(info *store.SharedUserInfo) string {
	if info != nil {
		if info.DisplayName != nil && *info.DisplayName != "" {
			return *info.DisplayName
		}
		if info.Email != nil && *info.Email != "" {
			prefix, _, _ := strings.Cut(*info.Email, "@")
			if prefix != "" {
				return prefix
			}
		}
	}
	return "Unknown"
}

// ---------------------------------------------------------------------------
// 邀请
// ---------------------------------------------------------------------------

// CreateInviteInput 是创建邀请码的请求参数。
type CreateInviteInput struct {
	Role           string
	ExpiresInHours int
}

// InviteCreated 是新建邀请码的响应。
type InviteCreated struct {
	Code          string `json:"code"`
	FormattedCode string `json:"formatted_code"`
	TargetRole    string `json:"target_role"`
	ExpiresAt     string `json:"expires_at"`
	ShareURL      string `json:"share_url"`
	CreatedAt     string `json:"created_at"`
}

// InviteItem 是邀请码列表项。
type InviteItem struct {
	Code            string `json:"code"`
	FormattedCode   string `json:"formatted_code"`
	TargetRole      string `json:"target_role"`
	ExpiresAt       string `json:"expires_at"`
	CreatedAt       string `json:"created_at"`
	InvitedByUserID string `json:"invited_by_user_id"`
	ShareURL        string `json:"share_url"`
}

// InvitePreview 是打开邀请链接时展示的账本与邀请信息。
type InvitePreview struct {
	Code             string  `json:"code"`
	LedgerExternalID string  `json:"ledger_external_id"`
	LedgerName       *string `json:"ledger_name"`
	LedgerCurrency   string  `json:"ledger_currency"`
	InvitedByDisplay string  `json:"invited_by_display"`
	TargetRole       string  `json:"target_role"`
	ExpiresAt        string  `json:"expires_at"`
}

// InviteAccepted 是接受邀请后的响应及通知所需字段。
type InviteAccepted struct {
	LedgerExternalID string  `json:"ledger_external_id"`
	LedgerName       *string `json:"ledger_name"`
	LedgerCurrency   string  `json:"ledger_currency"`
	Role             string  `json:"role"`
	MemberCount      int     `json:"member_count"`

	// LedgerID 与 DisplayName 只供路由层发 WS joined 事件，不进入响应体。
	LedgerID    string `json:"-"`
	DisplayName string `json:"-"`
}

// CreateInvite 创建邀请码：仅 owner；同账本 active 邀请上限 10；码碰撞最多尝试 3 次。
func (s *Service) CreateInvite(ctx context.Context, callerID, ledgerExternal string, in CreateInviteInput) (*InviteCreated, error) {
	role := in.Role
	if role == "" {
		role = RoleEditor
	}
	now := s.Now()
	var created *InviteCreated
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		access, err := s.requireLedgerAccessTx(ctx, tx, callerID, ledgerExternal, true)
		if err != nil {
			return err
		}
		activeCount, err := store.SharedActiveLedgerInviteCountTx(ctx, tx, access.Ledger.ID, now)
		if err != nil {
			return err
		}
		if activeCount >= MaxActiveInvitesPerLedger {
			return httpError(409, "Too many active invites for this ledger")
		}
		code := ""
		for range 3 {
			candidate := s.codeGenerator()
			if candidate == "" {
				return errors.New("生成邀请码失败")
			}
			exists, err := store.SharedInviteCodeExistsTx(ctx, tx, candidate)
			if err != nil {
				return err
			}
			if !exists {
				code = candidate
				break
			}
		}
		if code == "" {
			return httpError(503, "Failed to allocate unique invite code; please retry")
		}
		expiresAt := now.Add(time.Duration(in.ExpiresInHours) * time.Hour)
		inv := &store.SharedLedgerInvite{
			Code:       code,
			LedgerID:   access.Ledger.ID,
			InvitedBy:  callerID,
			TargetRole: role,
			ExpiresAt:  expiresAt,
			CreatedAt:  now,
		}
		if err := store.InsertSharedLedgerInviteTx(ctx, tx, inv); err != nil {
			return err
		}
		created = &InviteCreated{
			Code:          code,
			FormattedCode: FormatInviteCode(code),
			TargetRole:    role,
			ExpiresAt:     formatTime(expiresAt),
			ShareURL:      s.shareURL(code),
			CreatedAt:     formatTime(now),
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	s.incCounter(metricInvitesCreated)
	return created, nil
}

// ListInvites 列出账本当前 active 邀请；仅 owner。
func (s *Service) ListInvites(ctx context.Context, callerID, ledgerExternal string) ([]InviteItem, error) {
	now := s.Now()
	out := make([]InviteItem, 0)
	err := s.st.WithReadTx(ctx, func(tx *sql.Tx) error {
		access, err := s.requireLedgerAccessTx(ctx, tx, callerID, ledgerExternal, true)
		if err != nil {
			return err
		}
		rows, err := store.SharedActiveLedgerInvitesTx(ctx, tx, access.Ledger.ID, now)
		if err != nil {
			return err
		}
		for _, r := range rows {
			out = append(out, InviteItem{
				Code:            r.Code,
				FormattedCode:   FormatInviteCode(r.Code),
				TargetRole:      r.TargetRole,
				ExpiresAt:       formatTime(r.ExpiresAt),
				CreatedAt:       formatTime(r.CreatedAt),
				InvitedByUserID: r.InvitedBy,
				ShareURL:        s.shareURL(r.Code),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RevokeInvite 撤销邀请：把 expires_at 置为当前时间，不物理删除；已使用返回 409。
func (s *Service) RevokeInvite(ctx context.Context, callerID, ledgerExternal, rawCode string) error {
	now := s.Now()
	normalized := NormalizeInviteCode(rawCode)
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		access, err := s.requireLedgerAccessTx(ctx, tx, callerID, ledgerExternal, true)
		if err != nil {
			return err
		}
		invite, err := store.SharedLedgerInviteByCodeTx(ctx, tx, normalized)
		if err != nil {
			return err
		}
		if invite == nil || invite.LedgerID != access.Ledger.ID {
			return httpError(404, "Invite not found")
		}
		if invite.UsedAt != nil {
			return httpError(409, "Invite already used")
		}
		if _, err := store.RevokeSharedLedgerInviteTx(ctx, tx, access.Ledger.ID, normalized, now); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.incCounter(metricInvitesRevoked)
	return nil
}

func inviteCodeFormatValid(normalized string) bool {
	runes := []rune(normalized)
	if len(runes) != InviteCodeLength {
		return false
	}
	for _, r := range runes {
		if !strings.ContainsRune(InviteCodeAlphabet, r) {
			return false
		}
	}
	return true
}

func (s *Service) enforceInviteRateLimit(userID, clientIP, action string) error {
	decision := s.inviteLimiter.checkAndRecordRequest(userID, clientIP, s.inviteLimits)
	if decision.Allowed {
		return nil
	}
	s.incLabeled(metricInvitesRateLimited, map[string]string{
		"action": action, "reason": decision.Reason, "scope": decision.Scope,
	})
	message := "Too many invite requests. Please try again later."
	if decision.Reason == "lockout" {
		message = "Too many failed invite attempts. Please try again later."
	}
	return &Error{
		Status:  429,
		Message: message,
		Headers: map[string]string{"Retry-After": strconv.Itoa(decision.RetryAfterSeconds)},
	}
}

func (s *Service) recordInviteFailure(userID, clientIP, action string) {
	for _, scope := range s.inviteLimiter.recordFailure(userID, clientIP, s.inviteLimits) {
		s.incLabeled(metricInvitesLockouts, map[string]string{"scope": scope})
	}
}

func isInvalidInviteError(err error) bool {
	var lerr *Error
	return errors.As(err, &lerr) && lerr.Status == 404 && lerr.Message == "Invalid or expired invite"
}

// ResetInviteRateLimiter 清空内存限流状态；仅供测试隔离。
func (s *Service) ResetInviteRateLimiter() { s.inviteLimiter.reset() }

// PreviewInvite 返回 active 邀请的账本与邀请人展示信息；已用/过期/不存在统一 404。
// 入口先做 user_id+client_ip 限流；畸形码与查无此码同样计入失败次数。
func (s *Service) PreviewInvite(ctx context.Context, userID, clientIP, rawCode string) (*InvitePreview, error) {
	if err := s.enforceInviteRateLimit(userID, clientIP, "preview"); err != nil {
		return nil, err
	}
	now := s.Now()
	normalized := NormalizeInviteCode(rawCode)
	if !inviteCodeFormatValid(normalized) {
		s.recordInviteFailure(userID, clientIP, "preview")
		return nil, httpError(404, "Invalid or expired invite")
	}
	var out *InvitePreview
	err := s.st.WithReadTx(ctx, func(tx *sql.Tx) error {
		invite, err := store.SharedActiveLedgerInviteByCodeTx(ctx, tx, normalized, now)
		if err != nil {
			return err
		}
		if invite == nil {
			return httpError(404, "Invalid or expired invite")
		}
		ledger, err := store.SharedLedgerByIDTx(ctx, tx, invite.LedgerID)
		if err != nil {
			return err
		}
		if ledger == nil {
			return httpError(404, "Invalid or expired invite")
		}
		inviter, err := store.SharedUserInfoTx(ctx, tx, invite.InvitedBy)
		if err != nil {
			return err
		}
		out = &InvitePreview{
			Code:             normalized,
			LedgerExternalID: ledger.ExternalID,
			LedgerName:       ledger.Name,
			LedgerCurrency:   ledger.Currency,
			InvitedByDisplay: displayNameFromInfo(inviter),
			TargetRole:       invite.TargetRole,
			ExpiresAt:        formatTime(invite.ExpiresAt),
		}
		return nil
	})
	if err != nil {
		if isInvalidInviteError(err) {
			s.recordInviteFailure(userID, clientIP, "preview")
		}
		return nil, err
	}
	return out, nil
}

// AcceptInvite 在单事务内校验并接受邀请，成功后返回成员数与加入事件展示名。
// 限流/锁定与 preview 共享同一组计数器；有效码遇到的成员上限等业务冲突不计失败。
func (s *Service) AcceptInvite(ctx context.Context, callerID, clientIP, rawCode string) (*InviteAccepted, error) {
	if err := s.enforceInviteRateLimit(callerID, clientIP, "accept"); err != nil {
		return nil, err
	}
	now := s.Now()
	normalized := NormalizeInviteCode(rawCode)
	if !inviteCodeFormatValid(normalized) {
		s.recordInviteFailure(callerID, clientIP, "accept")
		return nil, httpError(404, "Invalid or expired invite")
	}
	var out *InviteAccepted
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		invite, err := store.SharedActiveLedgerInviteByCodeTx(ctx, tx, normalized, now)
		if err != nil {
			return err
		}
		if invite == nil {
			return httpError(404, "Invalid or expired invite")
		}
		ledger, err := store.SharedLedgerByIDTx(ctx, tx, invite.LedgerID)
		if err != nil {
			return err
		}
		if ledger == nil {
			return httpError(404, "Invalid or expired invite")
		}
		existing, err := store.SharedLedgerMemberTx(ctx, tx, ledger.ID, callerID)
		if err != nil {
			return err
		}
		if existing != nil {
			return httpError(409, "Already a member of this ledger")
		}
		if invite.InvitedBy == callerID {
			return httpError(409, "Cannot accept your own invite")
		}
		memberCount, err := store.SharedLedgerMemberCountTx(ctx, tx, ledger.ID)
		if err != nil {
			return err
		}
		if memberCount >= MemberLimit {
			return httpError(409, fmt.Sprintf("Ledger has reached the %d-member limit", MemberLimit))
		}
		if invite.TargetRole != RoleEditor {
			return httpError(409, "Unsupported invite role: "+invite.TargetRole)
		}
		updated, err := store.MarkSharedLedgerInviteUsedTx(ctx, tx, invite.Code, callerID, now)
		if err != nil {
			return err
		}
		if !updated {
			return httpError(404, "Invalid or expired invite")
		}
		invitedBy := invite.InvitedBy
		member := &store.SharedLedgerMember{
			LedgerID:  ledger.ID,
			UserID:    callerID,
			Role:      invite.TargetRole,
			InvitedBy: &invitedBy,
			JoinedAt:  now,
		}
		if err := store.InsertSharedLedgerMemberTx(ctx, tx, member); err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique constraint failed") {
				return httpError(409, "Already a member of this ledger")
			}
			return err
		}
		finalCount, err := store.SharedLedgerMemberCountTx(ctx, tx, ledger.ID)
		if err != nil {
			return err
		}
		callerInfo, err := store.SharedUserInfoTx(ctx, tx, callerID)
		if err != nil {
			return err
		}
		out = &InviteAccepted{
			LedgerExternalID: ledger.ExternalID,
			LedgerName:       ledger.Name,
			LedgerCurrency:   ledger.Currency,
			Role:             invite.TargetRole,
			MemberCount:      finalCount,
			LedgerID:         ledger.ID,
			DisplayName:      displayNameFromInfo(callerInfo),
		}
		return nil
	})
	if err != nil {
		if isInvalidInviteError(err) {
			s.recordInviteFailure(callerID, clientIP, "accept")
		}
		return nil, err
	}
	s.incCounter(metricInvitesAccepted)
	return out, nil
}

// ---------------------------------------------------------------------------
// 成员
// ---------------------------------------------------------------------------

// Member 是共享账本成员信息。
type Member struct {
	UserID          string  `json:"user_id"`
	Email           string  `json:"email"`
	DisplayName     *string `json:"display_name"`
	Role            string  `json:"role"`
	JoinedAt        string  `json:"joined_at"`
	InvitedByUserID *string `json:"invited_by_user_id"`
	IsSelf          bool    `json:"is_self"`
	AvatarURL       *string `json:"avatar_url"`
	AvatarVersion   int     `json:"avatar_version"`
}

// RemovedMember 记录成员移除结果与通知目标。
type RemovedMember struct {
	LedgerID         string
	LedgerExternalID string
	RemovedUserID    string
	IsSelf           bool
}

// MemberRoleChange 记录成员角色变更结果与通知目标。
type MemberRoleChange struct {
	Member           Member
	LedgerID         string
	LedgerExternalID string
}

// OwnershipTransfer 记录所有权转移结果与通知目标。
type OwnershipTransfer struct {
	Members          []Member
	LedgerID         string
	LedgerExternalID string
	FromUserID       string
	ToUserID         string
}

func (s *Service) hydrateMemberTx(ctx context.Context, tx *sql.Tx, m store.SharedLedgerMember, callerID string) (Member, error) {
	info, err := store.SharedUserInfoTx(ctx, tx, m.UserID)
	if err != nil {
		return Member{}, err
	}
	out := Member{
		UserID:          m.UserID,
		Role:            m.Role,
		JoinedAt:        formatTime(m.JoinedAt),
		InvitedByUserID: m.InvitedBy,
		IsSelf:          m.UserID == callerID,
	}
	if info != nil {
		if info.Email != nil {
			out.Email = *info.Email
		}
		out.DisplayName = info.DisplayName
		out.AvatarVersion = info.AvatarVersion
		if info.AvatarFileID != nil && *info.AvatarFileID != "" {
			url := fmt.Sprintf("%s/profile/avatar/%s?v=%d", s.apiPrefix, m.UserID, info.AvatarVersion)
			out.AvatarURL = &url
		}
	}
	return out, nil
}

// ListMembers 返回账本全体成员；任意成员可见，按 joined_at ASC。
func (s *Service) ListMembers(ctx context.Context, callerID, ledgerExternal string) ([]Member, error) {
	out := make([]Member, 0)
	err := s.st.WithReadTx(ctx, func(tx *sql.Tx) error {
		access, err := s.requireLedgerAccessTx(ctx, tx, callerID, ledgerExternal, false)
		if err != nil {
			return err
		}
		rows, err := store.SharedLedgerMembersTx(ctx, tx, access.Ledger.ID)
		if err != nil {
			return err
		}
		for _, m := range rows {
			hydrated, err := s.hydrateMemberTx(ctx, tx, m, callerID)
			if err != nil {
				return err
			}
			out = append(out, hydrated)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateMemberRole 仅 owner；改自己 409；目标不存在 404；角色仅 editor。
func (s *Service) UpdateMemberRole(ctx context.Context, callerID, ledgerExternal, targetUserID, role string) (*MemberRoleChange, error) {
	var out *MemberRoleChange
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		access, err := s.requireLedgerAccessTx(ctx, tx, callerID, ledgerExternal, true)
		if err != nil {
			return err
		}
		if targetUserID == callerID {
			return httpError(409, "Owner cannot change own role; use transfer endpoint")
		}
		target, err := store.SharedLedgerMemberTx(ctx, tx, access.Ledger.ID, targetUserID)
		if err != nil {
			return err
		}
		if target == nil {
			return httpError(404, "Member not found")
		}
		if role != RoleEditor {
			return httpError(400, "Unsupported role: "+role)
		}
		if _, err := store.UpdateSharedLedgerMemberRoleTx(ctx, tx, access.Ledger.ID, targetUserID, role); err != nil {
			return err
		}
		target.Role = role
		hydrated, err := s.hydrateMemberTx(ctx, tx, *target, callerID)
		if err != nil {
			return err
		}
		out = &MemberRoleChange{
			Member:           hydrated,
			LedgerID:         access.Ledger.ID,
			LedgerExternalID: access.Ledger.ExternalID,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RemoveMember 删除成员：任意成员可删自己；owner 可删非 owner；否则按不存在 404。
func (s *Service) RemoveMember(ctx context.Context, callerID, ledgerExternal, targetUserID string) (*RemovedMember, error) {
	var out *RemovedMember
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		access, err := s.requireLedgerAccessTx(ctx, tx, callerID, ledgerExternal, false)
		if err != nil {
			return err
		}
		target, err := store.SharedLedgerMemberTx(ctx, tx, access.Ledger.ID, targetUserID)
		if err != nil {
			return err
		}
		if target == nil {
			return httpError(404, "Member not found")
		}
		isSelf := targetUserID == callerID
		if !isSelf && access.Role != RoleOwner {
			return httpError(404, "Member not found")
		}
		if target.Role == RoleOwner {
			return httpError(409, "Cannot remove owner; transfer ownership first")
		}
		if _, err := store.DeleteSharedLedgerMemberTx(ctx, tx, access.Ledger.ID, targetUserID); err != nil {
			return err
		}
		out = &RemovedMember{
			LedgerID:         access.Ledger.ID,
			LedgerExternalID: access.Ledger.ExternalID,
			RemovedUserID:    target.UserID,
			IsSelf:           isSelf,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	selfLeave := "false"
	if out.IsSelf {
		selfLeave = "true"
	}
	s.incLabeled(metricMemberRemoved, map[string]string{"self_leave": selfLeave})
	return out, nil
}

// TransferOwnership 单事务把 owner 转给已是成员的目标：双行角色 + ledgers.user_id。
func (s *Service) TransferOwnership(ctx context.Context, callerID, ledgerExternal, rawTarget string) (*OwnershipTransfer, error) {
	var out *OwnershipTransfer
	err := s.st.WithTx(ctx, func(tx *sql.Tx) error {
		access, err := s.requireLedgerAccessTx(ctx, tx, callerID, ledgerExternal, true)
		if err != nil {
			return err
		}
		targetUserID := strings.TrimSpace(rawTarget)
		if targetUserID == "" {
			return httpError(400, "new_owner_user_id is required")
		}
		if targetUserID == callerID {
			return httpError(409, "Target is already the owner")
		}
		targetMember, err := store.SharedLedgerMemberTx(ctx, tx, access.Ledger.ID, targetUserID)
		if err != nil {
			return err
		}
		if targetMember == nil {
			return httpError(404, "Target user is not a member of this ledger")
		}
		currentOwner, err := store.SharedLedgerMemberTx(ctx, tx, access.Ledger.ID, callerID)
		if err != nil {
			return err
		}
		if currentOwner == nil || currentOwner.Role != RoleOwner {
			return httpError(500, "Owner row missing")
		}
		if _, err := store.UpdateSharedLedgerMemberRoleTx(ctx, tx, access.Ledger.ID, callerID, RoleEditor); err != nil {
			return err
		}
		if _, err := store.UpdateSharedLedgerMemberRoleTx(ctx, tx, access.Ledger.ID, targetUserID, RoleOwner); err != nil {
			return err
		}
		if err := store.SetSharedLedgerOwnerTx(ctx, tx, access.Ledger.ID, targetUserID); err != nil {
			return err
		}
		ownerCount, err := store.SharedLedgerOwnerCountTx(ctx, tx, access.Ledger.ID)
		if err != nil {
			return err
		}
		if ownerCount != 1 {
			return httpError(500, "Invariant violated: ledger must have exactly one owner")
		}
		rows, err := store.SharedLedgerMembersTx(ctx, tx, access.Ledger.ID)
		if err != nil {
			return err
		}
		members := make([]Member, 0, len(rows))
		for _, m := range rows {
			hydrated, err := s.hydrateMemberTx(ctx, tx, m, callerID)
			if err != nil {
				return err
			}
			members = append(members, hydrated)
		}
		out = &OwnershipTransfer{
			Members:          members,
			LedgerID:         access.Ledger.ID,
			LedgerExternalID: access.Ledger.ExternalID,
			FromUserID:       callerID,
			ToUserID:         targetUserID,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 共享资源
// ---------------------------------------------------------------------------

// SharedCategoryItem 是共享账本可访问的 owner 分类。
type SharedCategoryItem struct {
	SyncID          string  `json:"sync_id"`
	Name            *string `json:"name"`
	Kind            *string `json:"kind"`
	Icon            *string `json:"icon"`
	IconType        *string `json:"icon_type"`
	IconCloudFileID *string `json:"icon_cloud_file_id"`
	IconCloudSHA256 *string `json:"icon_cloud_sha256"`
	SortOrder       *int    `json:"sort_order"`
	Level           *int    `json:"level"`
	ParentName      *string `json:"parent_name"`
	ParentSyncID    *string `json:"parent_sync_id"`
}

// SharedAccountItem 是共享账本可访问的 owner 账户。
type SharedAccountItem struct {
	SyncID           string   `json:"sync_id"`
	Name             *string  `json:"name"`
	AccountType      *string  `json:"account_type"`
	Currency         *string  `json:"currency"`
	InitialBalance   *float64 `json:"initial_balance"`
	Note             *string  `json:"note"`
	CreditLimit      *float64 `json:"credit_limit"`
	BillingDay       *int     `json:"billing_day"`
	PaymentDueDay    *int     `json:"payment_due_day"`
	BillingDayRule   *string  `json:"billing_day_rule"`
	BankName         *string  `json:"bank_name"`
	CardLastFour     *string  `json:"card_last_four"`
	Hidden           bool     `json:"hidden"`
	ExcludeFromTotal bool     `json:"exclude_from_total"`
}

// SharedTagItem 是共享账本可访问的 owner 标签。
type SharedTagItem struct {
	SyncID string  `json:"sync_id"`
	Name   *string `json:"name"`
	Color  *string `json:"color"`
}

// SharedResources 汇总共享账本可访问的 owner 资源。
type SharedResources struct {
	OwnerUserID string               `json:"owner_user_id"`
	Categories  []SharedCategoryItem `json:"categories"`
	Accounts    []SharedAccountItem  `json:"accounts"`
	Tags        []SharedTagItem      `json:"tags"`
}

// SharedResources 返回 ledger.user_id（当前 owner 字段）名下的 user-global 资源。
func (s *Service) SharedResources(ctx context.Context, callerID, ledgerExternal string) (*SharedResources, error) {
	var out *SharedResources
	err := s.st.WithReadTx(ctx, func(tx *sql.Tx) error {
		access, err := s.requireLedgerAccessTx(ctx, tx, callerID, ledgerExternal, false)
		if err != nil {
			return err
		}
		ownerUserID := access.Ledger.UserID
		cats, err := store.SharedCategoriesTx(ctx, tx, ownerUserID)
		if err != nil {
			return err
		}
		accts, err := store.SharedAccountsTx(ctx, tx, ownerUserID)
		if err != nil {
			return err
		}
		tags, err := store.SharedTagsTx(ctx, tx, ownerUserID)
		if err != nil {
			return err
		}
		res := &SharedResources{
			OwnerUserID: ownerUserID,
			Categories:  make([]SharedCategoryItem, 0, len(cats)),
			Accounts:    make([]SharedAccountItem, 0, len(accts)),
			Tags:        make([]SharedTagItem, 0, len(tags)),
		}
		isOwner := access.Role == RoleOwner
		for _, c := range cats {
			res.Categories = append(res.Categories, SharedCategoryItem{
				SyncID:          c.SyncID,
				Name:            c.Name,
				Kind:            c.Kind,
				Icon:            c.Icon,
				IconType:        c.IconType,
				IconCloudFileID: c.IconCloudFileID,
				IconCloudSHA256: c.IconCloudSHA256,
				SortOrder:       c.SortOrder,
				Level:           c.Level,
				ParentName:      c.ParentName,
				ParentSyncID:    c.ParentSyncID,
			})
		}
		for _, a := range accts {
			initialBalance := a.InitialBalance
			if !isOwner {
				zero := 0.0
				initialBalance = &zero
			}
			res.Accounts = append(res.Accounts, SharedAccountItem{
				SyncID:           a.SyncID,
				Name:             a.Name,
				AccountType:      a.AccountType,
				Currency:         a.Currency,
				InitialBalance:   initialBalance,
				Note:             a.Note,
				CreditLimit:      a.CreditLimit,
				BillingDay:       a.BillingDay,
				PaymentDueDay:    a.PaymentDueDay,
				BillingDayRule:   a.BillingDayRule,
				BankName:         a.BankName,
				CardLastFour:     a.CardLastFour,
				Hidden:           a.Hidden,
				ExcludeFromTotal: a.ExcludeFromTotal,
			})
		}
		for _, t := range tags {
			res.Tags = append(res.Tags, SharedTagItem{SyncID: t.SyncID, Name: t.Name, Color: t.Color})
		}
		out = res
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 成员统计
// ---------------------------------------------------------------------------

// StatsFilter 是成员统计的范围与时间筛选。
type StatsFilter struct {
	Scope           string
	Period          *string
	TZOffsetMinutes int
}

// MemberStatItem 是单个成员的收支与交易统计。
type MemberStatItem struct {
	UserID        string  `json:"user_id"`
	Email         *string `json:"email"`
	DisplayName   *string `json:"display_name"`
	AvatarURL     *string `json:"avatar_url"`
	AvatarVersion int     `json:"avatar_version"`
	Role          string  `json:"role"`
	IncomeTotal   float64 `json:"income_total"`
	ExpenseTotal  float64 `json:"expense_total"`
	TxCount       int     `json:"tx_count"`
}

// MemberStats 是成员统计响应。
type MemberStats struct {
	LedgerID       string           `json:"ledger_id"`
	LedgerCurrency string           `json:"ledger_currency"`
	Scope          string           `json:"scope"`
	Period         *string          `json:"period"`
	StartAt        *string          `json:"start_at"`
	EndAt          *string          `json:"end_at"`
	Items          []MemberStatItem `json:"items"`
}

// MemberStats 按 created_by_user_id 聚合本期成员收支；无记账成员也返回 0 行。
func (s *Service) MemberStats(ctx context.Context, callerID, ledgerExternal string, filter StatsFilter) (*MemberStats, error) {
	if filter.TZOffsetMinutes < -720 || filter.TZOffsetMinutes > 840 {
		return nil, ErrInvalidTZOffset
	}
	scope := filter.Scope
	if scope == "" {
		scope = "month"
	}
	periodStr := ""
	if filter.Period != nil {
		periodStr = *filter.Period
	}
	now := s.Now()
	var out *MemberStats
	err := s.st.WithReadTx(ctx, func(tx *sql.Tx) error {
		access, err := s.requireLedgerAccessTx(ctx, tx, callerID, ledgerExternal, false)
		if err != nil {
			return err
		}
		rr, err := aggregate.ResolveAnalyticsRange(scope, periodStr, now, filter.TZOffsetMinutes, access.Ledger.MonthStartDay)
		if err != nil {
			return err
		}
		statsByUID, err := store.SharedMemberStatsAggregateTx(ctx, tx, access.Ledger.ID, rr.Start, rr.End)
		if err != nil {
			return err
		}
		members, err := store.SharedLedgerMembersTx(ctx, tx, access.Ledger.ID)
		if err != nil {
			return err
		}
		roleByUID := make(map[string]string, len(members))
		allUIDs := make([]string, 0, len(members)+len(statsByUID))
		seen := make(map[string]bool, len(members)+len(statsByUID))
		for _, m := range members {
			roleByUID[m.UserID] = m.Role
			if !seen[m.UserID] {
				seen[m.UserID] = true
				allUIDs = append(allUIDs, m.UserID)
			}
		}
		for uid := range statsByUID {
			if !seen[uid] {
				seen[uid] = true
				allUIDs = append(allUIDs, uid)
			}
		}
		items := make([]MemberStatItem, 0, len(allUIDs))
		for _, uid := range allUIDs {
			info, err := store.SharedUserInfoTx(ctx, tx, uid)
			if err != nil {
				return err
			}
			item := MemberStatItem{UserID: uid}
			if info != nil {
				item.Email = info.Email
				item.DisplayName = info.DisplayName
				if info.AvatarFileID != nil && *info.AvatarFileID != "" {
					url := fmt.Sprintf("%s/profile/avatar/%s?v=%d", s.apiPrefix, uid, info.AvatarVersion)
					item.AvatarURL = &url
					item.AvatarVersion = info.AvatarVersion
				}
			}
			if role, ok := roleByUID[uid]; ok {
				item.Role = role
			} else {
				item.Role = "removed"
			}
			if agg, ok := statsByUID[uid]; ok {
				item.IncomeTotal = agg.IncomeTotal
				item.ExpenseTotal = agg.ExpenseTotal
				item.TxCount = agg.TxCount
			}
			items = append(items, item)
		}
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].ExpenseTotal != items[j].ExpenseTotal {
				return items[i].ExpenseTotal > items[j].ExpenseTotal
			}
			if items[i].IncomeTotal != items[j].IncomeTotal {
				return items[i].IncomeTotal > items[j].IncomeTotal
			}
			if items[i].TxCount != items[j].TxCount {
				return items[i].TxCount > items[j].TxCount
			}
			return items[i].UserID < items[j].UserID
		})
		out = &MemberStats{
			LedgerID:       ledgerExternal,
			LedgerCurrency: access.Ledger.Currency,
			Scope:          scope,
			Period:         rr.Period,
			StartAt:        formatOptionalTime(rr.Start),
			EndAt:          formatOptionalTime(rr.End),
			Items:          items,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}
