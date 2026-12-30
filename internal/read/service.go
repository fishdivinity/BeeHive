package read

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/payload"
	"github.com/fishdivinity/beehive/internal/store"
)

var (
	// ErrLedgerNotFound 表示账本不存在或当前用户无权访问。
	ErrLedgerNotFound = errors.New("Ledger not found") //nolint:staticcheck // 错误文案与上游/契约保持一致
	// ErrInvalidLimit 表示分页 limit 不合法。
	ErrInvalidLimit = errors.New("invalid limit")
	// ErrInvalidOffset 表示分页 offset 不合法。
	ErrInvalidOffset = errors.New("invalid offset")
	// ErrInvalidTZOffset 表示时区偏移不合法。
	ErrInvalidTZOffset = errors.New("invalid tz_offset_minutes")
)

// DBTX 只要求 store 的公开只读事务入口；读路径不触碰私有字段，也不能拿到写连接。
type DBTX interface {
	WithReadTx(ctx context.Context, fn func(tx *sql.Tx) error) error
}

// RateCacheLoader 读取汇率代理缓存；默认实现直接查正式迁移后的 exchange_rate_cache。
type RateCacheLoader func(ctx context.Context, tx *sql.Tx, baseCurrency string) (map[string]any, error)

// Option 配置读服务。
type Option func(*Service)

// WithClock 注入读服务使用的时钟。
func WithClock(clock func() time.Time) Option {
	return func(s *Service) {
		if clock != nil {
			s.clock = clock
		}
	}
}

// WithRateCache 注入汇率缓存读取函数。
func WithRateCache(loader RateCacheLoader) Option {
	return func(s *Service) {
		if loader != nil {
			s.rateCache = loader
		}
	}
}

// WithPayloadCodec 替换读取路径的载荷编解码器；默认是明文恒等实现。
func WithPayloadCodec(codec payload.Codec) Option {
	return func(s *Service) {
		if codec != nil {
			s.payloadCodec = codec
		}
	}
}

// WithAPIPrefix 设置响应里 avatar/attachment URL 使用的外部 API 前缀。
func WithAPIPrefix(prefix string) Option {
	return func(s *Service) {
		prefix = strings.TrimSuffix(strings.TrimSpace(prefix), "/")
		if prefix != "" {
			s.apiPrefix = prefix
		}
	}
}

// Service 是读路径服务，只通过只读事务访问投影数据。
type Service struct {
	db           DBTX
	clock        func() time.Time
	rateCache    RateCacheLoader
	payloadCodec payload.Codec
	apiPrefix    string
}

// New 创建读服务并应用选项。
func New(db DBTX, opts ...Option) *Service {
	s := &Service{
		db:           db,
		clock:        func() time.Time { return time.Now().UTC() },
		rateCache:    loadCachedRatesTx,
		payloadCodec: payload.Identity(),
		apiPrefix:    "/api/v1",
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func loadCachedRatesTx(ctx context.Context, tx *sql.Tx, baseCurrency string) (map[string]any, error) {
	var payloadText string
	err := tx.QueryRowContext(ctx, `
		SELECT payload_json FROM exchange_rate_cache
		WHERE base_currency = ? ORDER BY fetched_at DESC LIMIT 1`, baseCurrency).Scan(&payloadText)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读汇率缓存 %s：%w", baseCurrency, err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(payloadText), &payload); err != nil {
		return nil, fmt.Errorf("解析汇率缓存 %s：%w", baseCurrency, err)
	}
	return payload, nil
}

func (s *Service) now() time.Time {
	return s.clock().UTC()
}

// requireServerAggregation 在聚合查询前拒绝服务端无法解密的账本。
func (s *Service) requireServerAggregation() error {
	return payload.RequireAggregable(s.payloadCodec.Info().Mode)
}

func formatTime(t time.Time) string {
	return httpx.FormatTime(t)
}

func timePtrFormatted(t *time.Time) *string {
	if t == nil {
		return nil
	}
	formatted := httpx.FormatTime(*t)
	return &formatted
}

func nullableString(raw sql.NullString) *string {
	if !raw.Valid {
		return nil
	}
	value := raw.String
	return &value
}

func nullableFloat(raw sql.NullFloat64) *float64 {
	if !raw.Valid {
		return nil
	}
	value := raw.Float64
	return &value
}

func nullableInt(raw sql.NullInt64) *int {
	if !raw.Valid {
		return nil
	}
	value := int(raw.Int64)
	return &value
}

func nonEmptyPtr(raw *string) *string {
	if raw == nil || *raw == "" {
		return nil
	}
	value := *raw
	return &value
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func parseStoredTime(raw string) (time.Time, error) {
	if parsed, err := store.ParseTime(raw); err == nil {
		return parsed.UTC(), nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05"} {
		if parsed, err := time.Parse(layout, raw); err == nil {
			return parsed.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("无法解析时间 %q", raw)
}

func placeholders(count int) string {
	if count <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", count), ",")
}

type ledgerView struct {
	ID             string
	UserID         string
	ExternalID     string
	Name           string
	Currency       string
	MonthStartDay  int
	Role           string
	SourceChangeID int64
	MemberCount    int
}

func (s *Service) loadLedgerViewsTx(ctx context.Context, tx *sql.Tx, userID, ledgerExternalID string) ([]ledgerView, error) {
	query := `
		SELECT l.id, l.user_id, l.external_id, l.name, l.currency, l.month_start_day, lm.role
		FROM ledgers l
		JOIN ledger_members lm ON lm.ledger_id = l.id AND lm.user_id = ?
		WHERE 1 = 1`
	args := []any{userID}
	if ledgerExternalID != "" {
		query += ` AND l.external_id = ?`
		args = append(args, ledgerExternalID)
	}
	query += ` ORDER BY l.created_at DESC, l.external_id ASC, l.id ASC`
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("列举可见账本：%w", err)
	}
	type rawLedger struct {
		id, userID, externalID string
		name, currency, role   sql.NullString
		monthStartDay          sql.NullInt64
	}
	var rawRows []rawLedger
	for rows.Next() {
		var row rawLedger
		if err := rows.Scan(&row.id, &row.userID, &row.externalID, &row.name, &row.currency, &row.monthStartDay, &row.role); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("扫描账本：%w", err)
		}
		rawRows = append(rawRows, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("读账本列表：%w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("关闭账本游标：%w", err)
	}

	out := make([]ledgerView, 0, len(rawRows))
	for _, raw := range rawRows {
		deleted, err := isLedgerDeletedTx(ctx, tx, raw.id)
		if err != nil {
			return nil, err
		}
		if deleted {
			continue
		}
		view := ledgerView{
			ID:            raw.id,
			UserID:        raw.userID,
			ExternalID:    raw.externalID,
			Name:          raw.name.String,
			Currency:      "CNY",
			MonthStartDay: 1,
			Role:          raw.role.String,
		}
		if raw.currency.Valid && raw.currency.String != "" {
			view.Currency = raw.currency.String
		}
		if raw.monthStartDay.Valid && raw.monthStartDay.Int64 > 0 {
			view.MonthStartDay = int(raw.monthStartDay.Int64)
		}
		if view.Role == "" {
			view.Role = "owner"
		}
		view.Name, err = resolveLedgerNameTx(ctx, tx, view, s.payloadCodec)
		if err != nil {
			return nil, err
		}
		view.SourceChangeID, err = latestLedgerChangeTx(ctx, tx, view.ID)
		if err != nil {
			return nil, err
		}
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM ledger_members WHERE ledger_id = ?`, view.ID,
		).Scan(&view.MemberCount); err != nil {
			return nil, fmt.Errorf("统计账本成员：%w", err)
		}
		out = append(out, view)
	}
	return out, nil
}

func (s *Service) requireLedgerTx(ctx context.Context, tx *sql.Tx, userID, externalID string) (*ledgerView, error) {
	ledgers, err := s.loadLedgerViewsTx(ctx, tx, userID, externalID)
	if err != nil {
		return nil, err
	}
	if len(ledgers) == 0 {
		return nil, ErrLedgerNotFound
	}
	return &ledgers[0], nil
}

func isLedgerDeletedTx(ctx context.Context, tx *sql.Tx, ledgerID string) (bool, error) {
	var action sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT action FROM change_log
		WHERE ledger_id = ? AND entity_type = 'ledger_snapshot'
		ORDER BY seq DESC LIMIT 1`, ledgerID).Scan(&action)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("读账本 tombstone：%w", err)
	}
	return action.Valid && action.String == store.ActionDelete, nil
}

func resolveLedgerNameTx(ctx context.Context, tx *sql.Tx, ledger ledgerView, codec payload.Codec) (string, error) {
	if trimmed := strings.TrimSpace(ledger.Name); trimmed != "" {
		return trimmed, nil
	}
	var payloadText string
	err := tx.QueryRowContext(ctx, `
		SELECT payload FROM change_log
		WHERE ledger_id = ? AND entity_type = 'ledger' AND action = 'upsert'
		ORDER BY seq DESC LIMIT 1`, ledger.ID).Scan(&payloadText)
	if err == nil {
		if view, decodeErr := payload.DecodeStrictObject(codec, []byte(payloadText)); decodeErr == nil {
			if name, ok := view.Fields()["ledgerName"].(string); ok {
				if trimmed := strings.TrimSpace(name); trimmed != "" {
					return trimmed, nil
				}
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("读账本名称变更：%w", err)
	}

	var snapshotPayload string
	err = tx.QueryRowContext(ctx, `
		SELECT payload FROM change_log
		WHERE ledger_id = ? AND entity_type = 'ledger_snapshot' AND action = 'upsert'
		ORDER BY seq DESC LIMIT 1`, ledger.ID).Scan(&snapshotPayload)
	if err == nil {
		if view, decodeErr := payload.DecodeStrictObject(codec, []byte(snapshotPayload)); decodeErr == nil {
			switch content := view.Fields()["content"].(type) {
			case string:
				// content 是嵌套的快照文档；外层 ledger_snapshot 载荷已由 codec 解码。
				var snapshot map[string]any
				if json.Unmarshal([]byte(strings.TrimSpace(content)), &snapshot) == nil {
					if name, ok := snapshot["ledgerName"].(string); ok {
						if trimmed := strings.TrimSpace(name); trimmed != "" {
							return trimmed, nil
						}
					}
				}
			case map[string]any:
				if name, ok := content["ledgerName"].(string); ok {
					if trimmed := strings.TrimSpace(name); trimmed != "" {
						return trimmed, nil
					}
				}
			}
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("读账本快照名称：%w", err)
	}
	return ledger.ExternalID, nil
}

func latestLedgerChangeTx(ctx context.Context, tx *sql.Tx, ledgerID string) (int64, error) {
	var seq int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(seq), 0) FROM change_log WHERE ledger_id = ?`, ledgerID,
	).Scan(&seq); err != nil {
		return 0, fmt.Errorf("读账本最新变更号：%w", err)
	}
	return seq, nil
}

func userScopeChangeTx(ctx context.Context, tx *sql.Tx, userID, entityType string) (int64, error) {
	var seq int64
	if err := tx.QueryRowContext(ctx, `
		SELECT COALESCE(MAX(seq), 0) FROM change_log
		WHERE user_id = ? AND scope = 'user' AND entity_type = ?`,
		userID, entityType).Scan(&seq); err != nil {
		return 0, fmt.Errorf("读用户资源变更号：%w", err)
	}
	return seq, nil
}

type ownerIdentity struct {
	UserID        string
	Email         *string
	DisplayName   *string
	AvatarFileID  *string
	AvatarVersion int
}

func loadOwnerIdentityTx(ctx context.Context, tx *sql.Tx, ledger ledgerView) (ownerIdentity, error) {
	identity := ownerIdentity{UserID: ledger.UserID}
	var (
		email, displayName, avatarFileID sql.NullString
		avatarVersion                    sql.NullInt64
	)
	err := tx.QueryRowContext(ctx, `
		SELECT u.email, p.display_name, p.avatar_file_id, p.avatar_version
		FROM users u
		LEFT JOIN user_profiles p ON p.user_id = u.id
		WHERE u.id = ?`, ledger.UserID).Scan(&email, &displayName, &avatarFileID, &avatarVersion)
	if errors.Is(err, sql.ErrNoRows) {
		return identity, nil
	}
	if err != nil {
		return identity, fmt.Errorf("读账本所有者身份：%w", err)
	}
	identity.Email = nullableString(email)
	identity.DisplayName = nullableString(displayName)
	identity.AvatarFileID = nullableString(avatarFileID)
	if avatarVersion.Valid {
		identity.AvatarVersion = int(avatarVersion.Int64)
	}
	return identity, nil
}

type userInfo struct {
	Email         *string
	DisplayName   *string
	AvatarFileID  *string
	AvatarVersion int
}

func loadUserInfoMapTx(ctx context.Context, tx *sql.Tx, ids map[string]struct{}) (map[string]userInfo, error) {
	out := make(map[string]userInfo, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(ids))
	for id := range ids {
		if id != "" {
			args = append(args, id)
		}
	}
	if len(args) == 0 {
		return out, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT u.id, u.email, p.display_name, p.avatar_file_id, p.avatar_version
		FROM users u
		LEFT JOIN user_profiles p ON p.user_id = u.id
		WHERE u.id IN (`+placeholders(len(args))+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("读用户身份映射：%w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			id, email, displayName, avatarFileID sql.NullString
			avatarVersion                        sql.NullInt64
		)
		if err := rows.Scan(&id, &email, &displayName, &avatarFileID, &avatarVersion); err != nil {
			return nil, fmt.Errorf("扫描用户身份：%w", err)
		}
		info := userInfo{
			Email:        nullableString(email),
			DisplayName:  nullableString(displayName),
			AvatarFileID: nullableString(avatarFileID),
		}
		if avatarVersion.Valid {
			info.AvatarVersion = int(avatarVersion.Int64)
		}
		out[id.String] = info
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读用户身份映射：%w", err)
	}
	return out, nil
}

func (s *Service) applyOwnerIdentity(dto *ReadTransactionOut, identity ownerIdentity) {
	if identity.UserID != "" {
		dto.CreatedByUserID = new(identity.UserID)
	}
	dto.CreatedByEmail = identity.Email
	dto.CreatedByDisplayName = identity.DisplayName
	if identity.AvatarFileID != nil && *identity.AvatarFileID != "" {
		dto.CreatedByAvatarURL = new(s.apiPrefix + "/attachments/" + *identity.AvatarFileID)
	}
	version := identity.AvatarVersion
	dto.CreatedByAvatarVersion = &version
}

func (s *Service) avatarURL(userID string, info userInfo) *string {
	if userID == "" || info.AvatarFileID == nil || *info.AvatarFileID == "" {
		return nil
	}
	return new(fmt.Sprintf("%s/profile/avatar/%s?v=%d", s.apiPrefix, userID, info.AvatarVersion))
}

func avatarVersionPtr(info userInfo) *int {
	if info.AvatarFileID == nil || *info.AvatarFileID == "" {
		return nil
	}
	version := info.AvatarVersion
	return &version
}

func (s *Service) applyWorkspaceActors(dto *ReadTransactionOut, row txProjectionRow, ownerID string, infos map[string]userInfo) {
	creatorUID := firstNonEmpty(derefOrEmpty(row.CreatedByUserID), ownerID)
	editorUID := firstNonEmpty(derefOrEmpty(row.LastEditedByUserID), creatorUID)
	creatorInfo := infos[creatorUID]
	editorInfo, ok := infos[editorUID]
	if !ok {
		editorInfo = creatorInfo
	}
	if creatorUID != "" {
		dto.CreatedByUserID = new(creatorUID)
		dto.CreatedByEmail = creatorInfo.Email
		dto.CreatedByDisplayName = creatorInfo.DisplayName
		dto.CreatedByAvatarURL = s.avatarURL(creatorUID, creatorInfo)
		dto.CreatedByAvatarVersion = avatarVersionPtr(creatorInfo)
	}
	if editorUID != "" {
		dto.LastEditedByUserID = new(editorUID)
		dto.LastEditedByEmail = editorInfo.Email
		dto.LastEditedByDisplayName = editorInfo.DisplayName
		dto.LastEditedByAvatarURL = s.avatarURL(editorUID, editorInfo)
		dto.LastEditedByAvatarVersion = avatarVersionPtr(editorInfo)
	}
}

func derefOrEmpty(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

type txProjectionRow struct {
	SyncID             string
	ProjectionUserID   string
	ProjectionLedgerID string
	TxType             string
	Amount             float64
	HappenedAt         time.Time
	Note               *string
	CategorySyncID     *string
	CategoryName       *string
	CategoryKind       *string
	AccountSyncID      *string
	AccountName        *string
	FromAccountSyncID  *string
	FromAccountName    *string
	ToAccountSyncID    *string
	ToAccountName      *string
	TagsCSV            *string
	TagSyncIDsJSON     *string
	AttachmentsJSON    *string
	TxIndex            int
	CreatedByUserID    *string
	LastEditedByUserID *string
	ExcludeFromStats   bool
	ExcludeFromBudget  bool
	CurrencyCode       *string
	NativeAmount       *float64
}

const txProjectionColumns = `sync_id, user_id, ledger_id, tx_type, amount, happened_at, note,
	category_sync_id, category_name, category_kind, account_sync_id, account_name,
	from_account_sync_id, from_account_name, to_account_sync_id, to_account_name,
	tags_csv, tag_sync_ids_json, attachments_json, tx_index, created_by_user_id,
	last_edited_by_user_id, exclude_from_stats, exclude_from_budget, currency_code, native_amount`

type rowScanner interface {
	Scan(dest ...any) error
}

func scanTxProjectionRow(scanner rowScanner) (txProjectionRow, error) {
	var (
		row    txProjectionRow
		rawRow struct {
			happenedAt string
		}
		note, catID, catName, catKind                  sql.NullString
		accID, accName, fromID, fromName, toID, toName sql.NullString
		tagsCSV, tagIDs, attachments                   sql.NullString
		createdBy, lastEdited, currencyCode            sql.NullString
		amount                                         float64
		nativeAmount                                   sql.NullFloat64
		txIndex, excludeStats, excludeBudget           int64
	)
	if err := scanner.Scan(
		&row.SyncID, &row.ProjectionUserID, &row.ProjectionLedgerID, &row.TxType,
		&amount, &rawRow.happenedAt, &note, &catID, &catName, &catKind,
		&accID, &accName, &fromID, &fromName, &toID, &toName,
		&tagsCSV, &tagIDs, &attachments, &txIndex, &createdBy, &lastEdited,
		&excludeStats, &excludeBudget, &currencyCode, &nativeAmount,
	); err != nil {
		return row, err
	}
	row.Amount = amount
	row.Note = nullableString(note)
	row.CategorySyncID = nullableString(catID)
	row.CategoryName = nullableString(catName)
	row.CategoryKind = nullableString(catKind)
	row.AccountSyncID = nullableString(accID)
	row.AccountName = nullableString(accName)
	row.FromAccountSyncID = nullableString(fromID)
	row.FromAccountName = nullableString(fromName)
	row.ToAccountSyncID = nullableString(toID)
	row.ToAccountName = nullableString(toName)
	row.TagsCSV = nullableString(tagsCSV)
	row.TagSyncIDsJSON = nullableString(tagIDs)
	row.AttachmentsJSON = nullableString(attachments)
	row.TxIndex = int(txIndex)
	row.CreatedByUserID = nullableString(createdBy)
	row.LastEditedByUserID = nullableString(lastEdited)
	row.ExcludeFromStats = excludeStats != 0
	row.ExcludeFromBudget = excludeBudget != 0
	row.CurrencyCode = nullableString(currencyCode)
	row.NativeAmount = nullableFloat(nativeAmount)
	happenedAt, err := parseStoredTime(rawRow.happenedAt)
	if err != nil {
		return row, fmt.Errorf("解析交易发生时间：%w", err)
	}
	row.HappenedAt = happenedAt
	return row, nil
}

func parseTagIDs(raw *string) []string {
	out := make([]string, 0)
	if raw == nil || *raw == "" {
		return out
	}
	var values []any
	if err := json.Unmarshal([]byte(*raw), &values); err != nil {
		return out
	}
	for _, value := range values {
		switch v := value.(type) {
		case string:
			out = append(out, v)
		case float64:
			if v == float64(int64(v)) {
				out = append(out, strconv.FormatInt(int64(v), 10))
			} else {
				out = append(out, strconv.FormatFloat(v, 'g', -1, 64))
			}
		case nil:
			out = append(out, "None")
		default:
			out = append(out, fmt.Sprint(v))
		}
	}
	return out
}

func splitTags(raw *string) []string {
	out := make([]string, 0)
	if raw == nil || *raw == "" {
		return out
	}
	for part := range strings.SplitSeq(*raw, ",") {
		if trimmed := strings.TrimSpace(part); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func parseAttachments(raw *string) []map[string]any {
	if raw == nil || *raw == "" {
		return nil
	}
	trimmed := strings.TrimSpace(*raw)
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if trimmed == "[]" {
		return make([]map[string]any, 0)
	}
	var values []map[string]any
	if err := json.Unmarshal([]byte(trimmed), &values); err != nil {
		return nil
	}
	return values
}

func txProjectionToDTO(row txProjectionRow, changeID int64, ledgerExternalID, ledgerName string) ReadTransactionOut {
	dto := ReadTransactionOut{
		ID:                row.SyncID,
		TxIndex:           row.TxIndex,
		TxType:            row.TxType,
		Amount:            row.Amount,
		HappenedAt:        formatTime(row.HappenedAt),
		Note:              row.Note,
		CategoryName:      row.CategoryName,
		CategoryKind:      row.CategoryKind,
		AccountName:       row.AccountName,
		FromAccountName:   row.FromAccountName,
		ToAccountName:     row.ToAccountName,
		CategoryID:        row.CategorySyncID,
		AccountID:         row.AccountSyncID,
		FromAccountID:     row.FromAccountSyncID,
		ToAccountID:       row.ToAccountSyncID,
		Tags:              nonEmptyPtr(row.TagsCSV),
		TagsList:          splitTags(row.TagsCSV),
		TagIDs:            parseTagIDs(row.TagSyncIDsJSON),
		Attachments:       parseAttachments(row.AttachmentsJSON),
		ExcludeFromStats:  row.ExcludeFromStats,
		ExcludeFromBudget: row.ExcludeFromBudget,
		CurrencyCode:      row.CurrencyCode,
		NativeAmount:      row.NativeAmount,
		LastChangeID:      changeID,
		LedgerID:          new(ledgerExternalID),
		LedgerName:        new(ledgerName),
	}
	return dto
}

func resolveLimit(limit *int, defaultLimit, maxLimit int) (int, error) {
	if limit == nil {
		return defaultLimit, nil
	}
	if *limit < 1 || *limit > maxLimit {
		return 0, ErrInvalidLimit
	}
	return *limit, nil
}

func validateOffset(offset int) error {
	if offset < 0 {
		return ErrInvalidOffset
	}
	return nil
}
