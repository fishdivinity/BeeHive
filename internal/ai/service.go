package ai

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/netguard"
	"github.com/fishdivinity/beehive/internal/ragdocs"
	"github.com/fishdivinity/beehive/internal/store"
)

const (
	maxImageBytes           = 5 * 1024 * 1024
	maxTopK                 = 4
	hybridVectorK           = 12
	hybridKeywordK          = 12
	defaultEmbed            = "https://api.siliconflow.cn/v1"
	defaultModel            = "BAAI/bge-m3"
	maxAIProfileConfigBytes = 1 << 20
)

// Options 构造 AI 服务；所有外部依赖可注入（测试用 httptest fake server）。
type Options struct {
	Store                     *store.Store
	ProfileReader             func(ctx context.Context, userID string) (*string, error)
	RAG                       *ragdocs.Service
	HTTPClient                *http.Client
	EmbeddingHTTPClient       *http.Client
	CallLimiter               *CallLimiter
	EmbeddingBaseURL          string
	EmbeddingAPIKey           string
	EmbeddingModel            string
	EmbeddingTimeout          time.Duration
	HTTPVerifySSL             *bool
	AIDomesticOnly            bool
	AIPrivateNetworkAllowlist string
	Clock                     func() time.Time
	Logger                    *slog.Logger
	ImageCache                *attach.ImageCache
	RateLimiter               *RateLimiter
	DiscoverRateLimiter       *RateLimiter
	JSONTimeout               time.Duration
	StreamTimeout             time.Duration
	TestTextTimeout           time.Duration
	TestVisionTimeout         time.Duration
	TestSpeechTimeout         time.Duration
}

// Service 是 AI 域的只读/调用核心（HTTP 路由由 routers 接线）。
type Service struct {
	store               *store.Store
	profileReader       func(ctx context.Context, userID string) (*string, error)
	rag                 *ragdocs.Service
	httpClient          *http.Client
	embeddingHTTPClient *http.Client
	callLimiter         *CallLimiter
	embeddingBaseURL    string
	embeddingAPIKey     string
	embeddingModel      string
	embeddingTimeout    time.Duration
	clock               func() time.Time
	logger              *slog.Logger
	domesticOnly        bool
	imageCache          *attach.ImageCache
	rateLimiter         *RateLimiter
	discoverRateLimiter *RateLimiter
	jsonTimeout         time.Duration
	streamTimeout       time.Duration
	testTextTimeout     time.Duration
	testVisionTimeout   time.Duration
	testSpeechTimeout   time.Duration
}

// New 构造 AI 服务并填充默认值。
func New(opts Options) *Service {
	clock := opts.Clock
	if clock == nil {
		clock = time.Now
	}
	verify := true
	if opts.HTTPVerifySSL != nil {
		verify = *opts.HTTPVerifySSL
	}
	client := opts.HTTPClient
	if client == nil {
		client = NewHTTPClient(verify, opts.AIPrivateNetworkAllowlist)
	}
	embedClient := opts.EmbeddingHTTPClient
	if embedClient == nil {
		embedClient = newEmbeddingHTTPClient(verify)
	}
	callLimiter := opts.CallLimiter
	if callLimiter == nil {
		callLimiter = NewCallLimiter(defaultCallWindow, defaultCallRequestsPerUser,
			defaultCallPerUserConcurrent, defaultCallGlobalConcurrent, clock)
	}
	imageCache := opts.ImageCache
	if imageCache == nil {
		imageCache = attach.NewImageCache(nil, "", clock, attach.DefaultImageCacheTTL)
	}
	limiter := opts.RateLimiter
	if limiter == nil {
		limiter = NewRateLimiter(60*time.Second, 30, clock)
	}
	discoverLimiter := opts.DiscoverRateLimiter
	if discoverLimiter == nil {
		discoverLimiter = NewRateLimiter(60*time.Second, 30, clock)
	}
	baseURL := opts.EmbeddingBaseURL
	if baseURL == "" {
		baseURL = defaultEmbed
	}
	model := opts.EmbeddingModel
	if model == "" {
		model = defaultModel
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	resolve := func(v, def time.Duration) time.Duration {
		if v <= 0 {
			return def
		}
		return v
	}
	return &Service{
		store:               opts.Store,
		profileReader:       opts.ProfileReader,
		rag:                 opts.RAG,
		httpClient:          client,
		embeddingHTTPClient: embedClient,
		callLimiter:         callLimiter,
		embeddingBaseURL:    baseURL,
		embeddingAPIKey:     opts.EmbeddingAPIKey,
		embeddingModel:      model,
		embeddingTimeout:    resolve(opts.EmbeddingTimeout, 10*time.Second),
		clock:               clock,
		logger:              logger,
		domesticOnly:        opts.AIDomesticOnly,
		imageCache:          imageCache,
		rateLimiter:         limiter,
		discoverRateLimiter: discoverLimiter,
		jsonTimeout:         resolve(opts.JSONTimeout, 30*time.Second),
		streamTimeout:       resolve(opts.StreamTimeout, 30*time.Second),
		testTextTimeout:     resolve(opts.TestTextTimeout, 15*time.Second),
		testVisionTimeout:   resolve(opts.TestVisionTimeout, 20*time.Second),
		testSpeechTimeout:   resolve(opts.TestSpeechTimeout, 20*time.Second),
	}
}

// Now 返回服务时钟（UTC）。
func (s *Service) Now() time.Time { return s.clock().UTC() }

// ImageCache 返回共享的图片缓存实例（可交给 write 批量创建复用）。
func (s *Service) ImageCache() *attach.ImageCache { return s.imageCache }

func internalAPIError() *httpx.APIError {
	return &httpx.APIError{Status: http.StatusInternalServerError, Message: "Internal server error", Code: "INTERNAL_ERROR"}
}

func apiErr(status int, message, errorCode string, extra ...any) *httpx.APIError {
	e := &httpx.APIError{Status: status, Message: message}
	e = e.WithExtra("error_code", errorCode)
	for i := 0; i+1 < len(extra); i += 2 {
		if key, ok := extra[i].(string); ok {
			e = e.WithExtra(key, extra[i+1])
		}
	}
	return e
}

// MapError 把 provider 与响应解析错误映射为契约错误信封，供路由层统一使用。
func MapError(err error) *httpx.APIError {
	if err == nil {
		return nil
	}
	if noChat, ok := errors.AsType[*NoChatProviderError](err); ok {
		return apiErr(http.StatusBadRequest, noChat.Error(), "AI_NO_CHAT_PROVIDER")
	}
	if noVision, ok := errors.AsType[*NoVisionProviderError](err); ok {
		return apiErr(http.StatusBadRequest, noVision.Error(), "AI_NO_VISION_PROVIDER")
	}
	if jsonFailed, ok := errors.AsType[*JSONParseFailedError](err); ok {
		return apiErr(http.StatusUnprocessableEntity, truncRunes(jsonFailed.Message, 200), "AI_PARSE_FAILED",
			"raw", truncRunes(jsonFailed.RawContent, 1000))
	}
	if schemaInvalid, ok := errors.AsType[*SchemaInvalidError](err); ok {
		return apiErr(http.StatusUnprocessableEntity, schemaInvalid.Message, "AI_SCHEMA_INVALID")
	}
	if chatErr, ok := errors.AsType[*ChatProviderError](err); ok {
		return apiErr(http.StatusBadGateway, truncRunes(chatErr.Error(), 200), "AI_PROVIDER_ERROR")
	}
	if embedErr, ok := errors.AsType[*EmbeddingUnavailableError](err); ok {
		return apiErr(http.StatusServiceUnavailable, embedErr.Message, "AI_EMBEDDING_UNAVAILABLE")
	}
	return internalAPIError()
}

// DocsIndexStatus 调共享 ragdocs.Service（check_latest 失败仍返回 200 状态）。
func (s *Service) DocsIndexStatus(ctx context.Context, checkLatest bool) (ragdocs.Status, *httpx.APIError) {
	if s.rag == nil {
		return ragdocs.Status{}, internalAPIError()
	}
	var (
		st  ragdocs.Status
		err error
	)
	if checkLatest {
		st, err = s.rag.CheckLatest(ctx)
	} else {
		st, err = s.rag.Status(ctx)
	}
	if err != nil {
		return ragdocs.Status{}, internalAPIError()
	}
	return st, nil
}

func (s *Service) aiConfigJSON(ctx context.Context, userID string) (*string, error) {
	if s.profileReader != nil {
		return s.profileReader(ctx, userID)
	}
	if s.store == nil {
		return nil, nil
	}
	var raw sql.NullString
	err := s.store.ReadDB().QueryRowContext(ctx, `SELECT ai_config_json FROM user_profiles WHERE user_id = ?`, userID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !raw.Valid {
		return nil, nil
	}
	if len(raw.String) > maxAIProfileConfigBytes {
		return nil, fmt.Errorf("ai_config exceeds %d bytes", maxAIProfileConfigBytes)
	}
	v := raw.String
	return &v, nil
}

// LedgerContext 是 parse-tx prompt 所需的分类/账户/本位币上下文。
type LedgerContext struct {
	Categories     []string
	Accounts       []AccountHint
	LedgerCurrency string
}

// LoadLedgerContext 对齐 parse_tx_image._load_ledger_context。
func (s *Service) LoadLedgerContext(ctx context.Context, ledgerID *string, userID string) (*LedgerContext, error) {
	empty := func() *LedgerContext {
		return &LedgerContext{Categories: []string{}, Accounts: []AccountHint{}, LedgerCurrency: "CNY"}
	}
	if s.store == nil {
		return empty(), nil
	}
	out := &LedgerContext{Categories: []string{}, Accounts: []AccountHint{}, LedgerCurrency: "CNY"}
	err := s.store.WithTx(ctx, func(tx *sql.Tx) error {
		contextUserID := userID
		contextIsOwner := true
		if ledgerID != nil && *ledgerID != "" {
			access, err := store.SharedLedgerAccessTx(ctx, tx, userID, *ledgerID)
			if err != nil {
				return err
			}
			if access == nil {
				return nil
			}
			contextUserID = access.Ledger.UserID
			contextIsOwner = access.Role == "owner"
			rawCurrency := access.Ledger.Currency
			if rawCurrency == "" {
				rawCurrency = "CNY"
			}
			out.LedgerCurrency = strings.ToUpper(strings.TrimSpace(rawCurrency))
		} else {
			rows, err := tx.QueryContext(ctx, `SELECT id, currency FROM ledgers WHERE user_id = ?`, userID)
			if err != nil {
				return err
			}
			type ledgerRow struct {
				id       string
				currency sql.NullString
			}
			var ledgers []ledgerRow
			for rows.Next() {
				var row ledgerRow
				if err := rows.Scan(&row.id, &row.currency); err != nil {
					_ = rows.Close()
					return err
				}
				ledgers = append(ledgers, row)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return err
			}
			_ = rows.Close()
			if len(ledgers) == 0 {
				return nil
			}
			if len(ledgers) == 1 {
				raw := ""
				if ledgers[0].currency.Valid {
					raw = ledgers[0].currency.String
				}
				if raw == "" {
					raw = "CNY"
				}
				out.LedgerCurrency = strings.ToUpper(strings.TrimSpace(raw))
			} else {
				out.LedgerCurrency = "CNY"
			}
		}

		// 分类：排除有子分类的父类。
		catRows, err := tx.QueryContext(ctx, `SELECT name, parent_name FROM user_category_projection WHERE user_id = ?`, contextUserID)
		if err != nil {
			return err
		}
		type catRow struct{ name, parent string }
		var cats []catRow
		parentNames := map[string]struct{}{}
		for catRows.Next() {
			var name, parent sql.NullString
			if err := catRows.Scan(&name, &parent); err != nil {
				_ = catRows.Close()
				return err
			}
			row := catRow{name: name.String, parent: parent.String}
			cats = append(cats, row)
			if row.parent != "" {
				parentNames[row.parent] = struct{}{}
			}
		}
		if err := catRows.Err(); err != nil {
			_ = catRows.Close()
			return err
		}
		_ = catRows.Close()
		selectable := map[string]struct{}{}
		for _, row := range cats {
			if row.name == "" {
				continue
			}
			if row.parent != "" {
				selectable[row.name] = struct{}{}
			} else if _, isParent := parentNames[row.name]; !isParent {
				selectable[row.name] = struct{}{}
			}
		}
		categories := make([]string, 0, len(selectable))
		for name := range selectable {
			categories = append(categories, name)
		}
		sort.Strings(categories)
		out.Categories = categories

		// 账户：隐藏账户排除；共享账本的非 owner 看不到不计入总资产的私人账户。
		acctRows, err := tx.QueryContext(ctx, `SELECT name, currency, hidden, exclude_from_total FROM user_account_projection WHERE user_id = ?`, contextUserID)
		if err != nil {
			return err
		}
		type accountKey struct{ name, currency string }
		accountSet := map[accountKey]struct{}{}
		for acctRows.Next() {
			var name, currency sql.NullString
			var hidden, excludeFromTotal sql.NullInt64
			if err := acctRows.Scan(&name, &currency, &hidden, &excludeFromTotal); err != nil {
				_ = acctRows.Close()
				return err
			}
			if name.String == "" || (hidden.Valid && hidden.Int64 != 0) {
				continue
			}
			if !contextIsOwner && excludeFromTotal.Valid && excludeFromTotal.Int64 != 0 {
				continue
			}
			code := strings.ToUpper(strings.TrimSpace(currency.String))
			accountSet[accountKey{name: name.String, currency: code}] = struct{}{}
		}
		if err := acctRows.Err(); err != nil {
			_ = acctRows.Close()
			return err
		}
		_ = acctRows.Close()
		accounts := make([]AccountHint, 0, len(accountSet))
		for key := range accountSet {
			accounts = append(accounts, AccountHint{Name: key.name, Currency: key.currency})
		}
		// Python 按 name 稳定排序（同名异币种顺序取决于 set 迭代，这里用币种确定性次序）。
		sort.Slice(accounts, func(i, j int) bool {
			if accounts[i].Name != accounts[j].Name {
				return accounts[i].Name < accounts[j].Name
			}
			return accounts[i].Currency < accounts[j].Currency
		})
		out.Accounts = accounts
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// AskRequest 是 /ai/ask 的服务入参（字段校验由路由层 DTO 完成）。
type AskRequest struct {
	Query          string
	Locale         string
	ThinkingMode   *string
	ThinkingEffort *string
}

func (r *AskRequest) applyDefaults() {
	if r.Locale == "" {
		r.Locale = "zh"
	}
}

type askSource struct {
	DocPath  string
	DocTitle string
	Section  string
	URL      string
}

// AskRun 是同步校验通过后的流式问答执行体。
type AskRun struct {
	provider       *ChatProviderConfig
	messages       []ChatMessage
	sources        []askSource
	svc            *Service
	lease          *CallLease
	thinkingMode   *string
	thinkingEffort *string
}

// Close 归还调用名额；幂等，Run 正常结束后也会调用。
func (r *AskRun) Close() {
	if r != nil && r.lease != nil {
		r.lease.Release()
	}
}

func askSSEFrame(eventType string, fields *Object) ([]byte, error) {
	payload := NewObject().Set("type", eventType)
	for _, key := range fields.Keys {
		payload.Set(key, fields.Values[key])
	}
	raw, err := DumpPythonJSON(payload, false)
	if err != nil {
		return nil, err
	}
	frame := make([]byte, 0, len(raw)+8)
	frame = append(frame, "data: "...)
	frame = append(frame, raw...)
	frame = append(frame, '\n', '\n')
	return frame, nil
}

// PrepareAsk 执行上游 ask 的前 4 步同步校验（provider → 索引 → embedding → 检索/拼 prompt）。
func (s *Service) PrepareAsk(ctx context.Context, userID string, req AskRequest) (run *AskRun, runErr *httpx.APIError) {
	lease, limitErr := s.callLimiter.Acquire(userID)
	if limitErr != nil {
		return nil, limitErr
	}
	defer func() {
		if runErr != nil || run == nil {
			lease.Release()
		}
	}()
	req.applyDefaults()
	aiCfg, err := s.aiConfigJSON(ctx, userID)
	if err != nil {
		return nil, internalAPIError()
	}
	provider, err := ResolveChatProvider(aiCfg, s.domesticOnly)
	if err != nil {
		if noChat, ok := errors.AsType[*NoChatProviderError](err); ok {
			return nil, apiErr(http.StatusBadRequest, noChat.Error(), "AI_NO_CHAT_PROVIDER")
		}
		return nil, internalAPIError()
	}

	var idx *ragdocs.LoadedIndex
	if s.rag == nil {
		idx = &ragdocs.LoadedIndex{}
	} else {
		idx, err = s.rag.Index(ctx, req.Locale)
		if err != nil {
			return nil, internalAPIError()
		}
	}
	if idx.IsEmpty() {
		return nil, apiErr(http.StatusServiceUnavailable,
			fmt.Sprintf("docs index for lang=%s not loaded; check server data dir", pythonRepr(req.Locale)),
			"AI_DOCS_INDEX_EMPTY")
	}

	qvec, err := EmbedQuery(ctx, EmbeddingConfig{
		BaseURL:    s.embeddingBaseURL,
		APIKey:     s.embeddingAPIKey,
		Model:      s.embeddingModel,
		Timeout:    s.embeddingTimeout,
		HTTPClient: s.embeddingHTTPClient,
	}, req.Query)
	if err != nil {
		if unavail, ok := errors.AsType[*EmbeddingUnavailableError](err); ok {
			return nil, apiErr(http.StatusServiceUnavailable, unavail.Message, "AI_EMBEDDING_UNAVAILABLE")
		}
		return nil, internalAPIError()
	}

	retrieved := idx.HybridSearch(req.Query, qvec, maxTopK, hybridVectorK, hybridKeywordK)
	messages := BuildAskMessages(req.Query, retrieved, req.Locale)
	sources := make([]askSource, 0, len(retrieved))
	for _, c := range retrieved {
		sources = append(sources, askSource{
			DocPath:  c.Chunk.DocPath,
			DocTitle: c.Chunk.DocTitle,
			Section:  c.Chunk.Section,
			URL:      c.Chunk.URL,
		})
	}
	return &AskRun{
		provider:       provider,
		messages:       messages,
		sources:        sources,
		svc:            s,
		lease:          lease,
		thinkingMode:   req.ThinkingMode,
		thinkingEffort: req.ThinkingEffort,
	}, nil
}

// Run 流式输出 data: SSE 帧（"data: {...}\n\n"）；provider 错误转为 error 事件后结束。
func (r *AskRun) Run(ctx context.Context, yield func([]byte) error) error {
	defer r.Close()
	emit := func(eventType string, fields *Object) error {
		frame, err := askSSEFrame(eventType, fields)
		if err != nil {
			return err
		}
		return yield(frame)
	}
	err := StreamChatCompletion(ctx, r.provider, r.messages, StreamOptions{
		HTTPClient:     r.svc.httpClient,
		Timeout:        r.svc.streamTimeout,
		ThinkingMode:   r.thinkingMode,
		ThinkingEffort: r.thinkingEffort,
	}, func(delta string) error {
		return emit("chunk", NewObject().Set("text", delta))
	})
	if err != nil {
		if chatErr, ok := errors.AsType[*ChatProviderError](err); ok {
			return emit("error", NewObject().
				Set("error_code", "AI_PROVIDER_ERROR").
				Set("message", truncRunes(sanitizeErrorMessage(chatErr.Error(), r.svc.domesticOnly), 200)))
		}
		return err
	}
	items := make([]any, 0, len(r.sources))
	for _, src := range r.sources {
		items = append(items, NewObject().
			Set("doc_path", src.DocPath).
			Set("doc_title", src.DocTitle).
			Set("section", src.Section).
			Set("url", src.URL))
	}
	if err := emit("sources", NewObject().Set("items", items)); err != nil {
		return err
	}
	return emit("done", NewObject())
}

// ParseTxImageInput 是 /ai/parse-tx-image 的服务入参。
type ParseTxImageInput struct {
	ImageBytes  []byte
	ContentType string
	LedgerID    *string
	Locale      string
}

// ParseTxImageResult 是 /ai/parse-tx-image 的响应体（键序与上游一致）。
type ParseTxImageResult struct {
	TxDrafts []Draft `json:"tx_drafts"`
	ImageID  string  `json:"image_id"`
}

// ParseTxTextInput 是 /ai/parse-tx-text 的服务入参。
type ParseTxTextInput struct {
	Text     string
	LedgerID *string
	Locale   string
}

// ParseTxTextResult 是 /ai/parse-tx-text 的响应体。
type ParseTxTextResult struct {
	TxDrafts []Draft `json:"tx_drafts"`
}

func mapChatCallError(err error) *httpx.APIError {
	if jsonFailed, ok := errors.AsType[*JSONParseFailedError](err); ok {
		return apiErr(http.StatusUnprocessableEntity,
			truncRunes(jsonFailed.Message, 200),
			"AI_PARSE_FAILED",
			"raw", truncRunes(jsonFailed.RawContent, 1000))
	}
	if chatErr, ok := errors.AsType[*ChatProviderError](err); ok {
		return apiErr(http.StatusBadGateway, truncRunes(chatErr.Error(), 200), "AI_PROVIDER_ERROR")
	}
	return internalAPIError()
}

func mapDraftsError(err error, result any) *httpx.APIError {
	if schemaErr, ok := errors.AsType[*SchemaInvalidError](err); ok {
		return apiErr(http.StatusUnprocessableEntity,
			schemaErr.Message,
			"AI_SCHEMA_INVALID",
			"raw", truncRunes(RawJSONDump(result), 1000))
	}
	return internalAPIError()
}

// ParseTxImage 实现 /ai/parse-tx-image 的业务流程（multipart 解析由路由层负责）。
func (s *Service) ParseTxImage(ctx context.Context, userID string, in ParseTxImageInput) (*ParseTxImageResult, *httpx.APIError) {
	lease, limitErr := s.callLimiter.Acquire(userID)
	if limitErr != nil {
		return nil, limitErr
	}
	defer lease.Release()
	mime := strings.ToLower(in.ContentType)
	switch mime {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
	default:
		return nil, apiErr(http.StatusBadRequest,
			fmt.Sprintf("unsupported image type: %s; allowed: ['image/gif', 'image/jpeg', 'image/png', 'image/webp']", pythonRepr(mime)),
			"AI_IMAGE_TYPE_INVALID")
	}
	if len(in.ImageBytes) > maxImageBytes {
		return nil, apiErr(http.StatusRequestEntityTooLarge,
			fmt.Sprintf("image size %d exceeds 5MB", len(in.ImageBytes)),
			"AI_IMAGE_TOO_LARGE")
	}

	aiCfg, err := s.aiConfigJSON(ctx, userID)
	if err != nil {
		return nil, internalAPIError()
	}
	visionCfg, err := ResolveVisionProvider(aiCfg, s.domesticOnly)
	if err != nil {
		if noVision, ok := errors.AsType[*NoVisionProviderError](err); ok {
			return nil, apiErr(http.StatusBadRequest, noVision.Error(), "AI_NO_VISION_PROVIDER")
		}
		return nil, internalAPIError()
	}

	ledgerCtx, err := s.LoadLedgerContext(ctx, in.LedgerID, userID)
	if err != nil {
		return nil, internalAPIError()
	}
	customPrompt := GetCustomPrompt(aiCfg, "parseTxImagePrompt")
	dataURL := "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(in.ImageBytes)
	messages, err := BuildParseTxImageMessages(
		ledgerCtx.Categories,
		ledgerCtx.Accounts,
		ledgerCtx.LedgerCurrency,
		s.Now(),
		in.Locale,
		dataURL,
		customPrompt,
	)
	if err != nil {
		return nil, internalAPIError()
	}
	result, err := CallChatJSON(ctx, visionCfg, messages, ChatCallOptions{
		HTTPClient:     s.httpClient,
		Timeout:        s.jsonTimeout,
		ThinkingMode:   nil,
		ThinkingEffort: nil,
	})
	if err != nil {
		return nil, mapChatCallError(err)
	}
	drafts, err := NormalizeDrafts(result)
	if err != nil {
		return nil, mapDraftsError(err, result)
	}
	imageID := s.imageCache.StoreImage(userID, mime, in.ImageBytes)
	return &ParseTxImageResult{TxDrafts: drafts, ImageID: imageID}, nil
}

// ParseTxText 实现 /ai/parse-tx-text 的业务流程。
func (s *Service) ParseTxText(ctx context.Context, userID string, in ParseTxTextInput) (*ParseTxTextResult, *httpx.APIError) {
	lease, limitErr := s.callLimiter.Acquire(userID)
	if limitErr != nil {
		return nil, limitErr
	}
	defer lease.Release()
	aiCfg, err := s.aiConfigJSON(ctx, userID)
	if err != nil {
		return nil, internalAPIError()
	}
	textCfg, err := ResolveTextProvider(aiCfg, s.domesticOnly)
	if err != nil {
		if noChat, ok := errors.AsType[*NoChatProviderError](err); ok {
			return nil, apiErr(http.StatusBadRequest, noChat.Error(), "AI_NO_CHAT_PROVIDER")
		}
		return nil, internalAPIError()
	}
	ledgerCtx, err := s.LoadLedgerContext(ctx, in.LedgerID, userID)
	if err != nil {
		return nil, internalAPIError()
	}
	customPrompt := GetCustomPrompt(aiCfg, "parseTxTextPrompt")
	messages, err := BuildParseTxTextMessages(
		in.Text,
		ledgerCtx.Categories,
		ledgerCtx.Accounts,
		ledgerCtx.LedgerCurrency,
		s.Now(),
		in.Locale,
		customPrompt,
	)
	if err != nil {
		return nil, internalAPIError()
	}
	result, err := CallChatJSON(ctx, textCfg, messages, ChatCallOptions{
		HTTPClient: s.httpClient,
		Timeout:    s.jsonTimeout,
	})
	if err != nil {
		return nil, mapChatCallError(err)
	}
	drafts, err := NormalizeDrafts(result)
	if err != nil {
		return nil, mapDraftsError(err, result)
	}
	return &ParseTxTextResult{TxDrafts: drafts}, nil
}

// TestProvider 实现 /ai/test-provider（固定 200 诊断结果；仅限流返回 429）。
func (s *Service) TestProvider(ctx context.Context, userID string, req *TestProviderRequest) (*TestProviderResponse, *httpx.APIError) {
	if req == nil {
		return nil, internalAPIError()
	}
	if !s.rateLimiter.Allow(userID) {
		e := &httpx.APIError{Status: http.StatusTooManyRequests}
		e = e.WithExtra("error_code", "AI_TEST_RATE_LIMITED")
		return nil, e
	}
	p := req.Provider
	capability := req.Capability
	providerObj := p.aiObject()
	explicitModel := strings.TrimSpace(req.Model)
	if isProviderUnavailable(providerObj, s.domesticOnly) ||
		(explicitModel != "" && !isModelAllowed(explicitModel, "", s.domesticOnly)) {
		return &TestProviderResponse{
			Success:      false,
			ErrorCode:    strPtr("AI_TEST_PROVIDER_UNAVAILABLE"),
			ErrorMessage: strPtr(UnavailableProviderMessage),
		}, nil
	}
	if p.APIKey == "" || p.BaseURL == "" {
		return &TestProviderResponse{
			Success:      false,
			ErrorCode:    new("AI_TEST_MISSING_FIELDS"),
			ErrorMessage: new("apiKey or baseUrl empty"),
		}, nil
	}
	var model string
	if explicitModel != "" {
		model = explicitModel
	} else {
		switch capability {
		case "chat", "text":
			model = strings.TrimSpace(p.TextModel)
			if model == "" {
				model = firstSavedModelForKind(providerObj, capability, s.domesticOnly)
			}
		case "vision":
			model = strings.TrimSpace(p.VisionModel)
			if model == "" {
				model = firstSavedModelForKind(providerObj, "vision", s.domesticOnly)
			}
		default:
			model = strings.TrimSpace(p.AudioModel)
			if model == "" {
				model = firstSavedModelForKind(providerObj, "speech", s.domesticOnly)
			}
		}
	}
	if model == "" {
		return &TestProviderResponse{
			Success:      false,
			ErrorCode:    new("AI_TEST_MISSING_FIELDS"),
			ErrorMessage: new(fmt.Sprintf("%s model not configured", capability)),
		}, nil
	}
	if !isModelAllowed(model, "", s.domesticOnly) {
		return &TestProviderResponse{
			Success:      false,
			ErrorCode:    strPtr("AI_TEST_PROVIDER_UNAVAILABLE"),
			ErrorMessage: strPtr(UnavailableProviderMessage),
		}, nil
	}
	if ok, urlErr := ValidateProviderBaseURL(ctx, p.BaseURL); !ok {
		return &TestProviderResponse{
			Success:      false,
			ErrorCode:    strPtr("AI_TEST_NETWORK"),
			ErrorMessage: strPtr(urlErr),
		}, nil
	}
	baseURL := strings.TrimRight(strings.TrimSpace(p.BaseURL), "/")
	started := s.clock()
	var (
		preview string
		err     error
	)
	switch capability {
	case "chat", "text":
		preview, err = TestTextCapability(ctx, TestCapabilityHTTPOptions{HTTPClient: s.httpClient, Timeout: s.testTextTimeout}, baseURL, p.APIKey, model, providerObj)
	case "vision":
		preview, err = TestVisionCapability(ctx, TestCapabilityHTTPOptions{HTTPClient: s.httpClient, Timeout: s.testVisionTimeout}, baseURL, p.APIKey, model)
	default:
		preview, err = TestSpeechCapability(ctx, TestCapabilityHTTPOptions{HTTPClient: s.httpClient, Timeout: s.testSpeechTimeout}, baseURL, p.APIKey, model)
	}
	latency := int(s.clock().Sub(started) / time.Millisecond)
	if err != nil {
		resp := &TestProviderResponse{Success: false, LatencyMs: latency}
		var upstream *testUpstreamHTTPError
		var timeoutErr *testTimeoutError
		var networkErr *testNetworkError
		var tooLarge *transportResponseTooLargeError
		switch {
		case errors.Is(err, netguard.ErrBlocked):
			resp.ErrorCode = new("AI_TEST_NETWORK")
			resp.ErrorMessage = new(redactSecret(sanitizeErrorMessage("network target blocked by AI_PRIVATE_NETWORK_ALLOWLIST", s.domesticOnly), p.APIKey))
		case errors.As(err, &upstream):
			resp.ErrorCode = new(ClassifyTestProviderError(upstream.StatusCode, upstream.Body))
			resp.ErrorMessage = new(redactSecret(sanitizeErrorMessage(
				fmt.Sprintf("%d: %s", upstream.StatusCode, truncRunes(upstream.Body, 200)), s.domesticOnly), p.APIKey))
		case errors.As(err, &timeoutErr):
			resp.ErrorCode = new("AI_TEST_TIMEOUT")
			resp.ErrorMessage = new(redactSecret(sanitizeErrorMessage(timeoutErr.Error(), s.domesticOnly), p.APIKey))
		case errors.As(err, &networkErr):
			resp.ErrorCode = new("AI_TEST_NETWORK")
			resp.ErrorMessage = new(redactSecret(sanitizeErrorMessage(networkErr.Error(), s.domesticOnly), p.APIKey))
		case errors.As(err, &tooLarge):
			resp.ErrorCode = new("AI_TEST_UNKNOWN")
			resp.ErrorMessage = new("provider response too large")
		default:
			resp.ErrorCode = new("AI_TEST_UNKNOWN")
			resp.ErrorMessage = new(redactSecret(sanitizeErrorMessage(err.Error(), s.domesticOnly), p.APIKey))
		}
		return resp, nil
	}
	if preview != "" {
		preview = truncRunes(preview, 200)
	}
	return &TestProviderResponse{
		Success:   true,
		LatencyMs: latency,
		Preview:   preview,
	}, nil
}
