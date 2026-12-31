// Package profile 实现用户资料读写、头像存储与 MCP 调用历史查询。
package profile

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/fishdivinity/beehive/internal/loggingring"
	"github.com/fishdivinity/beehive/internal/pyjson"
	"github.com/fishdivinity/beehive/internal/store"
)

// ValidationError 是 422 校验失败的单字段明细；路由层包装成契约信封。
type ValidationError struct {
	Field   string
	Message string
	Type    string
}

const (
	maxProfileJSONBytes = 1 << 20
	maxProfileJSONDepth = 16
)

func (e *ValidationError) Error() string { return e.Message }

var (
	themeColorPattern    = regexp.MustCompile(`^#[0-9A-Fa-f]{6}$`)
	primaryCurrencyRegex = regexp.MustCompile(`^[A-Za-z]{3,8}$`)
)

// Profile 是 user_profiles + users.email 的接口视图。
type Profile struct {
	UserID            string
	Email             string
	DisplayName       *string
	AvatarURL         *string
	AvatarVersion     int64
	IncomeIsRed       *bool
	ThemePrimaryColor *string
	Appearance        any
	AIConfig          any
	PrimaryCurrency   *string
	GitHubCommunity   any

	// AvatarFileID 仅内部广播/上传用，不进入响应。
	AvatarFileID string
}

// Out 返回接口对象（字段齐全，空值为 null）。
func (p *Profile) Out() map[string]any {
	if p == nil {
		return map[string]any{}
	}
	return map[string]any{
		"user_id":             p.UserID,
		"email":               p.Email,
		"display_name":        ptrOrNil(p.DisplayName),
		"avatar_url":          ptrOrNil(p.AvatarURL),
		"avatar_version":      p.AvatarVersion,
		"income_is_red":       ptrOrNilBool(p.IncomeIsRed),
		"theme_primary_color": ptrOrNil(p.ThemePrimaryColor),
		"appearance":          p.Appearance,
		"ai_config":           p.AIConfig,
		"primary_currency":    ptrOrNil(p.PrimaryCurrency),
		"github_community":    p.GitHubCommunity,
	}
}

// PatchBroadcast 是 PATCH /me 推给 WS 的 profile_change 负载。
// ai_config 与 github_community 可能含凭据，只通知发生变更，不携带内容；
// 传入 true 仅在本次 PATCH 显式提供非 null 的 github_community 时加变更标记。
func (p *Profile) PatchBroadcast(githubCommunityUpdated ...bool) map[string]any {
	payload := map[string]any{
		"avatar_version":      p.AvatarVersion,
		"display_name":        ptrOrNil(p.DisplayName),
		"income_is_red":       ptrOrNilBool(p.IncomeIsRed),
		"theme_primary_color": ptrOrNil(p.ThemePrimaryColor),
		"appearance":          p.Appearance,
		"primary_currency":    ptrOrNil(p.PrimaryCurrency),
	}
	if len(githubCommunityUpdated) > 0 && githubCommunityUpdated[0] {
		payload["github_community_updated"] = true
	}
	return payload
}

// AvatarBroadcast 是头像上传推给 WS 的 profile_change 负载。
func (p *Profile) AvatarBroadcast() map[string]any {
	return map[string]any{
		"avatar_version":      p.AvatarVersion,
		"display_name":        ptrOrNil(p.DisplayName),
		"income_is_red":       ptrOrNilBool(p.IncomeIsRed),
		"theme_primary_color": ptrOrNil(p.ThemePrimaryColor),
	}
}

func ptrOrNil(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func ptrOrNilBool(p *bool) any {
	if p == nil {
		return nil
	}
	return *p
}

// PatchInput 是已校验的 PATCH 字段集合；nil 指针表示"未提供或 null，不改"。
// Appearance/AIConfig/GitHubCommunity 用指向 map 的指针：非 nil 且空 map 表示显式 {} 清空。
type PatchInput struct {
	DisplayName       *string
	IncomeIsRed       *bool
	ThemePrimaryColor *string
	Appearance        *map[string]any
	AIConfig          *map[string]any
	PrimaryCurrency   *string
	GitHubCommunity   *map[string]any
}

// BuildPatch 从 JSON 对象构造并校验 PATCH 输入；字段校验失败返回 *ValidationError。
func BuildPatch(obj map[string]any) (*PatchInput, *ValidationError) {
	out := &PatchInput{}
	if raw, ok := obj["display_name"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return nil, &ValidationError{Field: "display_name", Message: "Input should be a valid string", Type: "string_type"}
		}
		normalized := strings.TrimSpace(s)
		if normalized == "" {
			return nil, &ValidationError{Field: "display_name", Message: "Value error, Display name cannot be empty", Type: "value_error"}
		}
		if utf8.RuneCountInString(normalized) > 32 {
			return nil, &ValidationError{Field: "display_name", Message: "Value error, Display name too long", Type: "value_error"}
		}
		out.DisplayName = &normalized
	}
	if raw, ok := obj["income_is_red"]; ok && raw != nil {
		b, ok := parsePydanticLaxBool(raw)
		if !ok {
			return nil, &ValidationError{Field: "income_is_red", Message: "Input should be a valid boolean", Type: "bool_type"}
		}
		out.IncomeIsRed = &b
	}
	if raw, ok := obj["theme_primary_color"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return nil, &ValidationError{Field: "theme_primary_color", Message: "Input should be a valid string", Type: "string_type"}
		}
		normalized := strings.ToUpper(strings.TrimSpace(s))
		if !themeColorPattern.MatchString(normalized) {
			return nil, &ValidationError{Field: "theme_primary_color", Message: "Value error, theme_primary_color must be #RRGGBB hex", Type: "value_error"}
		}
		out.ThemePrimaryColor = &normalized
	}
	if raw, ok := obj["appearance"]; ok && raw != nil {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, &ValidationError{Field: "appearance", Message: "Input should be a valid dictionary", Type: "dict_type"}
		}
		if verr := validateProfileJSON("appearance", m); verr != nil {
			return nil, verr
		}
		out.Appearance = &m
	}
	if raw, ok := obj["ai_config"]; ok && raw != nil {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, &ValidationError{Field: "ai_config", Message: "Input should be a valid dictionary", Type: "dict_type"}
		}
		if verr := validateProfileJSON("ai_config", m); verr != nil {
			return nil, verr
		}
		out.AIConfig = &m
	}
	if raw, ok := obj["primary_currency"]; ok && raw != nil {
		s, ok := raw.(string)
		if !ok {
			return nil, &ValidationError{Field: "primary_currency", Message: "Input should be a valid string", Type: "string_type"}
		}
		if !primaryCurrencyRegex.MatchString(s) {
			return nil, &ValidationError{Field: "primary_currency", Message: "String should match pattern '^[A-Za-z]{3,8}$'", Type: "string_pattern_mismatch"}
		}
		upper := strings.ToUpper(s)
		out.PrimaryCurrency = &upper
	}
	if raw, ok := obj["github_community"]; ok && raw != nil {
		m, ok := raw.(map[string]any)
		if !ok {
			return nil, &ValidationError{Field: "github_community", Message: "Input should be a valid dictionary", Type: "dict_type"}
		}
		if verr := validateProfileJSON("github_community", m); verr != nil {
			return nil, verr
		}
		out.GitHubCommunity = &m
	}
	return out, nil
}

// validateProfileJSON 限制可持久化的 appearance/ai_config/github_community 结构与体积；
// 先查深度再做序列化，避免在拒绝之前先为超深对象付出编码成本。
func validateProfileJSON(field string, value map[string]any) *ValidationError {
	if exceedsJSONDepth(value, maxProfileJSONDepth) {
		return &ValidationError{
			Field: field, Message: "Value error, " + field + " is too deeply nested", Type: "value_error",
		}
	}
	encoded, err := json.Marshal(value)
	if err != nil || len(encoded) > maxProfileJSONBytes {
		return &ValidationError{
			Field: field, Message: "Value error, " + field + " is too large", Type: "value_error",
		}
	}
	opts := pyjson.DefaultOptions()
	opts.EnsureASCII = false
	opts.SortKeys = true
	stored, err := pyjson.Marshal(value, opts)
	if err != nil || len(stored) > maxProfileJSONBytes {
		return &ValidationError{
			Field: field, Message: "Value error, " + field + " is too large", Type: "value_error",
		}
	}
	return nil
}

func exceedsJSONDepth(root any, maxDepth int) bool {
	type frame struct {
		value any
		depth int
	}
	stack := []frame{{value: root}}
	for len(stack) > 0 {
		last := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch v := last.value.(type) {
		case map[string]any:
			depth := last.depth + 1
			if depth > maxDepth {
				return true
			}
			for _, child := range v {
				stack = append(stack, frame{value: child, depth: depth})
			}
		case []any:
			depth := last.depth + 1
			if depth > maxDepth {
				return true
			}
			for _, child := range v {
				stack = append(stack, frame{value: child, depth: depth})
			}
		}
	}
	return false
}

// parsePydanticLaxBool 对齐 Pydantic v2 lax bool：
//   - bool 直接接受；
//   - 字符串只做大小写不敏感精确匹配（不 trim）：真 1/on/t/true/y/yes，假 0/off/f/false/n/no；
//   - 数字数值恰好 0 或 1（含 0.0/1.0/-0.0/1e0 等 JSON 数字形态）；
//   - 其余（含空白包裹字符串、其它数值、数组/对象）拒绝。
func parsePydanticLaxBool(raw any) (bool, bool) {
	switch value := raw.(type) {
	case bool:
		return value, true
	case string:
		switch strings.ToLower(value) {
		case "1", "on", "t", "true", "y", "yes":
			return true, true
		case "0", "off", "f", "false", "n", "no":
			return false, true
		default:
			return false, false
		}
	case json.Number:
		f, err := value.Float64()
		if err != nil {
			return false, false
		}
		switch f {
		case 1:
			return true, true
		case 0:
			return false, true
		default:
			return false, false
		}
	case float64:
		switch value {
		case 1:
			return true, true
		case 0:
			return false, true
		}
		return false, false
	case float32:
		switch value {
		case 1:
			return true, true
		case 0:
			return false, true
		}
		return false, false
	case int:
		switch value {
		case 1:
			return true, true
		case 0:
			return false, true
		}
		return false, false
	case int64:
		switch value {
		case 1:
			return true, true
		case 0:
			return false, true
		}
		return false, false
	default:
		return false, false
	}
}

// dumpAppearanceJSON 把客户端资料对象转成落库 TEXT；nil/空 dict 存 NULL。
// 对齐上游 routers/profile.py:132 的 json.dumps(v, ensure_ascii=False, sort_keys=True)。
func dumpAppearanceJSON(value *map[string]any) any {
	if value == nil || len(*value) == 0 {
		return nil
	}
	opts := pyjson.DefaultOptions()
	opts.EnsureASCII = false
	opts.SortKeys = true
	encoded, err := pyjson.Marshal(*value, opts)
	if err != nil {
		return nil
	}
	return string(encoded)
}

// decodeStoredJSONObject 把库里的 JSON 文本解析为对象；空串、超限、非法 JSON
// 或非对象都返回 ok=false。调用方决定是否记录长度，错误细节与原始内容不外抛。
func decodeStoredJSONObject(stripped string) (map[string]any, bool) {
	if stripped == "" || len(stripped) > maxProfileJSONBytes {
		return nil, false
	}
	dec := json.NewDecoder(strings.NewReader(stripped))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return nil, false
	}
	// 尾随非空白内容不是合法单值 JSON（Python json.loads 语义）→ 降级 nil。
	if err := dec.Decode(new(any)); err == nil {
		return nil, false
	} else if !errors.Is(err, io.EOF) {
		return nil, false
	}
	if m, ok := parsed.(map[string]any); ok {
		return m, true
	}
	return nil, false
}

// parseAppearanceJSON 把库里 TEXT 解析成接口对象；无值/非法 JSON/非对象 → nil。
func parseAppearanceJSON(raw sql.NullString) any {
	if !raw.Valid {
		return nil
	}
	if m, ok := decodeStoredJSONObject(strings.TrimSpace(raw.String)); ok {
		return m
	}
	return nil
}

// parseSensitiveProfileJSON 解析可能含凭据的资料字段；失败只记录字段名与长度。
func parseSensitiveProfileJSON(raw sql.NullString, field string, logger *slog.Logger) (map[string]any, bool) {
	if !raw.Valid {
		return nil, false
	}
	stripped := strings.TrimSpace(raw.String)
	if stripped == "" {
		return nil, false
	}
	m, ok := decodeStoredJSONObject(stripped)
	if ok {
		return m, true
	}
	if logger != nil {
		logger.Warn(fmt.Sprintf("profile %s parse failed: len=%d", field, len(stripped)))
	}
	return nil, false
}

// Service 是资料域运行时。
type Service struct {
	store     *store.Store
	root      string
	prefix    string
	maxAvatar int64
	clock     func() time.Time
	logger    *slog.Logger
}

// Option 配置 Service。
type Option func(*Service)

// WithRoot 注入附件存储根目录（头像在 <root>/profile-avatars 下）。
func WithRoot(root string) Option {
	return func(s *Service) {
		if strings.TrimSpace(root) != "" {
			s.root = root
		}
	}
}

// WithPrefix 注入 API 前缀（avatar_url 前缀）。
func WithPrefix(prefix string) Option {
	return func(s *Service) {
		if strings.TrimSpace(prefix) != "" {
			s.prefix = strings.TrimRight(strings.TrimSpace(prefix), "/")
		}
	}
}

// WithClock 注入时钟。
func WithClock(clock func() time.Time) Option {
	return func(s *Service) {
		if clock != nil {
			s.clock = clock
		}
	}
}

// WithLogger 注入日志。
func WithLogger(logger *slog.Logger) Option {
	return func(s *Service) {
		if logger != nil {
			s.logger = logger
		}
	}
}

// New 构造资料服务。
func New(st *store.Store, opts ...Option) *Service {
	s := &Service{
		store:     st,
		root:      "./data/attachments",
		prefix:    "/api/v1",
		maxAvatar: 1 << 20,
		clock:     time.Now,
		logger:    loggingring.Named(slog.Default(), loggingring.NameProfile),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

func (s *Service) now() time.Time { return s.clock().UTC() }

func (s *Service) avatarURL(userID string, version int64) string {
	return fmt.Sprintf("%s/profile/avatar/%s?v=%d", s.prefix, userID, version)
}

type profileRow struct {
	displayName         sql.NullString
	avatarFileID        sql.NullString
	avatarVersion       sql.NullInt64
	incomeIsRed         sql.NullInt64
	themePrimaryColor   sql.NullString
	appearanceJSON      sql.NullString
	aiConfigJSON        sql.NullString
	primaryCurrency     sql.NullString
	githubCommunityJSON sql.NullString
}

func readProfileRow(ctx context.Context, tx *sql.Tx, userID string) (*profileRow, error) {
	var r profileRow
	err := tx.QueryRowContext(ctx, `
		SELECT display_name, avatar_file_id, avatar_version, income_is_red,
		       theme_primary_color, appearance_json, ai_config_json, primary_currency,
		       github_community_json
		FROM user_profiles WHERE user_id = ?`, userID).Scan(
		&r.displayName, &r.avatarFileID, &r.avatarVersion, &r.incomeIsRed,
		&r.themePrimaryColor, &r.appearanceJSON, &r.aiConfigJSON, &r.primaryCurrency,
		&r.githubCommunityJSON)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读用户资料：%w", err)
	}
	return &r, nil
}

func profileFromRow(userID, email string, r *profileRow, avatarURL string, logger *slog.Logger) *Profile {
	p := &Profile{UserID: userID, Email: email}
	if r == nil {
		return p
	}
	if r.displayName.Valid {
		v := r.displayName.String
		p.DisplayName = &v
	}
	if r.avatarFileID.Valid {
		p.AvatarFileID = r.avatarFileID.String
		if strings.TrimSpace(r.avatarFileID.String) != "" {
			url := avatarURL
			p.AvatarURL = &url
		}
	}
	if r.avatarVersion.Valid {
		p.AvatarVersion = r.avatarVersion.Int64
	}
	if r.incomeIsRed.Valid {
		v := r.incomeIsRed.Int64 != 0
		p.IncomeIsRed = &v
	}
	if r.themePrimaryColor.Valid {
		v := r.themePrimaryColor.String
		p.ThemePrimaryColor = &v
	}
	if r.primaryCurrency.Valid {
		v := r.primaryCurrency.String
		p.PrimaryCurrency = &v
	}
	p.Appearance = parseAppearanceJSON(r.appearanceJSON)
	if m, ok := parseSensitiveProfileJSON(r.aiConfigJSON, "ai_config_json", logger); ok {
		p.AIConfig = m
	}
	if m, ok := parseSensitiveProfileJSON(r.githubCommunityJSON, "github_community_json", logger); ok && len(m) > 0 {
		p.GitHubCommunity = m
	}
	return p
}

// Get 返回用户资料；无行时 avatar_version=0、其余可空字段为 nil、avatar_url=nil。
func (s *Service) Get(ctx context.Context, userID, email string) (*Profile, error) {
	var out *Profile
	err := s.store.WithReadTx(ctx, func(tx *sql.Tx) error {
		row, err := readProfileRow(ctx, tx, userID)
		if err != nil {
			return err
		}
		version := int64(0)
		if row != nil && row.avatarVersion.Valid {
			version = row.avatarVersion.Int64
		}
		out = profileFromRow(userID, email, row, s.avatarURL(userID, version), s.logger)
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Update 应用 PATCH；只更新非 null 字段，无行则创建。
func (s *Service) Update(ctx context.Context, userID, email string, in *PatchInput) (*Profile, error) {
	if in == nil {
		in = &PatchInput{}
	}
	var out *Profile
	githubCommunityLen := 0
	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		row, err := readProfileRow(ctx, tx, userID)
		if err != nil {
			return err
		}
		nowText := store.FormatTime(s.now())
		if row == nil {
			row = &profileRow{}
			applyPatchToRow(row, in)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO user_profiles
					(user_id, display_name, avatar_file_id, avatar_version, income_is_red,
					 theme_primary_color, appearance_json, ai_config_json, primary_currency,
					 github_community_json, updated_at)
				VALUES (?, ?, NULL, 0, ?, ?, ?, ?, ?, ?, ?)`,
				userID, nullStrArg(row.displayName), nullIntArg(row.incomeIsRed),
				nullStrArg(row.themePrimaryColor), nullStrArg(row.appearanceJSON),
				nullStrArg(row.aiConfigJSON), nullStrArg(row.primaryCurrency),
				nullStrArg(row.githubCommunityJSON), nowText); err != nil {
				return fmt.Errorf("创建用户资料：%w", err)
			}
		} else {
			applyPatchToRow(row, in)
			if _, err := tx.ExecContext(ctx, `
				UPDATE user_profiles SET
					display_name = ?, income_is_red = ?, theme_primary_color = ?,
					appearance_json = ?, ai_config_json = ?, primary_currency = ?,
					github_community_json = ?, updated_at = ?
				WHERE user_id = ?`,
				nullStrArg(row.displayName), nullIntArg(row.incomeIsRed),
				nullStrArg(row.themePrimaryColor), nullStrArg(row.appearanceJSON),
				nullStrArg(row.aiConfigJSON), nullStrArg(row.primaryCurrency),
				nullStrArg(row.githubCommunityJSON), nowText, userID); err != nil {
				return fmt.Errorf("更新用户资料：%w", err)
			}
		}
		saved, err := readProfileRow(ctx, tx, userID)
		if err != nil {
			return err
		}
		version := int64(0)
		if saved != nil && saved.avatarVersion.Valid {
			version = saved.avatarVersion.Int64
		}
		if saved != nil && saved.githubCommunityJSON.Valid {
			githubCommunityLen = len(saved.githubCommunityJSON.String)
		}
		out = profileFromRow(userID, email, saved, s.avatarURL(userID, version), s.logger)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if s.logger != nil {
		s.logger.Info("profile_patch", "github_community_len", githubCommunityLen)
	}
	return out, nil
}

func applyPatchToRow(row *profileRow, in *PatchInput) {
	if in.DisplayName != nil {
		row.displayName = sql.NullString{String: *in.DisplayName, Valid: true}
	}
	if in.IncomeIsRed != nil {
		v := int64(0)
		if *in.IncomeIsRed {
			v = 1
		}
		row.incomeIsRed = sql.NullInt64{Int64: v, Valid: true}
	}
	if in.ThemePrimaryColor != nil {
		row.themePrimaryColor = sql.NullString{String: *in.ThemePrimaryColor, Valid: true}
	}
	if in.Appearance != nil {
		if dumped, ok := dumpAppearanceJSON(in.Appearance).(string); ok {
			row.appearanceJSON = sql.NullString{String: dumped, Valid: true}
		} else {
			row.appearanceJSON = sql.NullString{}
		}
	}
	if in.AIConfig != nil {
		if dumped, ok := dumpAppearanceJSON(in.AIConfig).(string); ok {
			row.aiConfigJSON = sql.NullString{String: dumped, Valid: true}
		} else {
			row.aiConfigJSON = sql.NullString{}
		}
	}
	if in.PrimaryCurrency != nil {
		row.primaryCurrency = sql.NullString{String: *in.PrimaryCurrency, Valid: true}
	}
	if in.GitHubCommunity != nil {
		if dumped, ok := dumpAppearanceJSON(in.GitHubCommunity).(string); ok {
			row.githubCommunityJSON = sql.NullString{String: dumped, Valid: true}
		} else {
			row.githubCommunityJSON = sql.NullString{}
		}
	}
}

func nullStrArg(v sql.NullString) any {
	if !v.Valid {
		return nil
	}
	return v.String
}

func nullIntArg(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

func randomHex16() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		now := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(now >> (8 * (i % 8)))
		}
	}
	return hex.EncodeToString(b[:])
}
