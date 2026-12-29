package read

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// GalleryAttachmentFilter 是当前账本附件墙的查询条件。
type GalleryAttachmentFilter struct {
	LedgerID        string
	Q               string
	CategorySyncID  string
	IncludeChildren bool
	DirectOnly      bool
	DateFrom        *time.Time
	DateTo          *time.Time
	Limit           *int
	Offset          int
}

// GalleryAttachmentTransactionOut 是附件墙卡片中的关联流水摘要。
type GalleryAttachmentTransactionOut struct {
	ID           string   `json:"id"`
	LedgerID     string   `json:"ledger_id"`
	Note         *string  `json:"note"`
	CategoryName *string  `json:"category_name"`
	CategoryID   *string  `json:"category_id"`
	Amount       float64  `json:"amount"`
	TxType       string   `json:"tx_type"`
	CurrencyCode *string  `json:"currency_code"`
	NativeAmount *float64 `json:"native_amount"`
	HappenedAt   string   `json:"happened_at"`
}

// GalleryAttachmentOut 是附件墙中的一张附件卡片。
type GalleryAttachmentOut struct {
	Key          string                            `json:"key"`
	Attachment   map[string]any                    `json:"attachment"`
	HappenedAt   string                            `json:"happened_at"`
	MimeType     *string                           `json:"mime_type"`
	Status       string                            `json:"status"`
	Transactions []GalleryAttachmentTransactionOut `json:"transactions"`
}

// GalleryAttachmentPageOut 是附件墙的分页响应。
type GalleryAttachmentPageOut struct {
	Items            []GalleryAttachmentOut `json:"items"`
	Total            int                    `json:"total"`
	TransactionTotal int                    `json:"transaction_total"`
	Limit            int                    `json:"limit"`
	Offset           int                    `json:"offset"`
}

type galleryTxRow struct {
	syncID         string
	txType         string
	amount         float64
	happenedAt     time.Time
	note           *string
	categorySyncID *string
	categoryName   *string
	accountName    *string
	currencyCode   *string
	nativeAmount   *float64
	attachmentsRaw *string
}

type galleryRef struct {
	key        string
	cloudID    string
	attachment map[string]any
	tx         galleryTxRow
	refIndex   int
}

type galleryNameKind struct {
	name string
	kind string
}

type galleryCategoryMatcher struct {
	active  bool
	syncIDs map[string]struct{}
	legacy  map[galleryNameKind]struct{}
}

func resolveGalleryLimit(limit *int) (int, error) {
	if limit == nil {
		return 40, nil
	}
	if *limit < 1 || *limit > 100 {
		return 0, ErrInvalidLimit
	}
	return *limit, nil
}

// GalleryAttachments 返回当前账本可见的附件墙；筛选只决定入选附件与分组日期，
// 同页附件的关联流水仍是该附件在账本内的全部引用。
func (s *Service) GalleryAttachments(
	ctx context.Context, userID string, filter GalleryAttachmentFilter,
) (GalleryAttachmentPageOut, error) {
	limit, err := resolveGalleryLimit(filter.Limit)
	if err != nil {
		return GalleryAttachmentPageOut{}, err
	}
	if err := validateOffset(filter.Offset); err != nil {
		return GalleryAttachmentPageOut{}, err
	}
	out := GalleryAttachmentPageOut{
		Items: []GalleryAttachmentOut{}, Limit: limit, Offset: filter.Offset,
	}
	err = s.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		ledger, err := s.requireLedgerTx(ctx, tx, userID, filter.LedgerID)
		if err != nil {
			return err
		}
		txRows, err := loadGalleryTxRows(ctx, tx, ledger.ID)
		if err != nil {
			return err
		}
		allRefs := make([]galleryRef, 0)
		for _, row := range txRows {
			allRefs = append(allRefs, decodeGalleryRefs(row)...)
		}
		sort.SliceStable(allRefs, func(i, j int) bool {
			a, b := allRefs[i], allRefs[j]
			if !a.tx.happenedAt.Equal(b.tx.happenedAt) {
				return a.tx.happenedAt.After(b.tx.happenedAt)
			}
			if a.tx.syncID != b.tx.syncID {
				return a.tx.syncID < b.tx.syncID
			}
			return a.refIndex < b.refIndex
		})
		matcher, err := loadGalleryCategoryMatcher(
			ctx, tx, ledger.UserID, filter.CategorySyncID,
			filter.IncludeChildren, filter.DirectOnly,
		)
		if err != nil {
			return err
		}

		type galleryGroup struct {
			key      string
			happened time.Time
		}
		groupsByKey := map[string]time.Time{}
		txSet := map[string]struct{}{}
		for _, ref := range allRefs {
			if !galleryRefMatches(ref, filter, matcher) {
				continue
			}
			if existing, ok := groupsByKey[ref.key]; !ok || ref.tx.happenedAt.After(existing) {
				groupsByKey[ref.key] = ref.tx.happenedAt
			}
			txSet[ref.tx.syncID] = struct{}{}
		}
		out.Total = len(groupsByKey)
		out.TransactionTotal = len(txSet)
		if out.Total == 0 {
			return nil
		}
		groups := make([]galleryGroup, 0, len(groupsByKey))
		for key, happened := range groupsByKey {
			groups = append(groups, galleryGroup{key: key, happened: happened})
		}
		sort.Slice(groups, func(i, j int) bool {
			if !groups[i].happened.Equal(groups[j].happened) {
				return groups[i].happened.After(groups[j].happened)
			}
			return groups[i].key < groups[j].key
		})
		if filter.Offset >= len(groups) {
			return nil
		}
		end := min(filter.Offset+limit, len(groups))
		page := groups[filter.Offset:end]
		pageKeys := make(map[string]struct{}, len(page))
		for _, group := range page {
			pageKeys[group.key] = struct{}{}
		}

		firstByKey := make(map[string]galleryRef, len(page))
		transactionsByKey := make(map[string][]GalleryAttachmentTransactionOut, len(page))
		seenTx := make(map[string]map[string]struct{}, len(page))
		cloudIDs := map[string]struct{}{}
		for _, ref := range allRefs {
			if _, ok := pageKeys[ref.key]; !ok {
				continue
			}
			if ref.cloudID != "" {
				cloudIDs[ref.cloudID] = struct{}{}
			}
			if _, ok := firstByKey[ref.key]; !ok {
				firstByKey[ref.key] = ref
				seenTx[ref.key] = map[string]struct{}{}
			}
			if _, dup := seenTx[ref.key][ref.tx.syncID]; dup {
				continue
			}
			seenTx[ref.key][ref.tx.syncID] = struct{}{}
			transactionsByKey[ref.key] = append(transactionsByKey[ref.key], GalleryAttachmentTransactionOut{
				ID:           ref.tx.syncID,
				LedgerID:     ledger.ExternalID,
				Note:         ref.tx.note,
				CategoryName: ref.tx.categoryName,
				CategoryID:   ref.tx.categorySyncID,
				Amount:       ref.tx.amount,
				TxType:       ref.tx.txType,
				CurrencyCode: ref.tx.currencyCode,
				NativeAmount: ref.tx.nativeAmount,
				HappenedAt:   formatTime(ref.tx.happenedAt),
			})
		}
		stored, err := loadGalleryStoredFiles(ctx, tx, ledger.ID, cloudIDs)
		if err != nil {
			return err
		}
		items := make([]GalleryAttachmentOut, 0, len(page))
		for _, group := range page {
			first := firstByKey[group.key]
			status := "pending"
			mimeType := (*string)(nil)
			if first.cloudID != "" {
				if mime, ok := stored[first.cloudID]; ok {
					status = "ready"
					mimeType = mime
				} else {
					status = "missing"
				}
			}
			txs := transactionsByKey[group.key]
			if txs == nil {
				txs = []GalleryAttachmentTransactionOut{}
			}
			items = append(items, GalleryAttachmentOut{
				Key:          group.key,
				Attachment:   first.attachment,
				HappenedAt:   formatTime(group.happened),
				MimeType:     mimeType,
				Status:       status,
				Transactions: txs,
			})
		}
		out.Items = items
		return nil
	})
	if err != nil {
		return GalleryAttachmentPageOut{}, err
	}
	return out, nil
}

func loadGalleryTxRows(ctx context.Context, tx *sql.Tx, ledgerID string) ([]galleryTxRow, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, tx_type, amount, happened_at, note, category_sync_id,
			category_name, account_name, currency_code, native_amount, attachments_json
		FROM read_tx_projection WHERE ledger_id = ?`, ledgerID)
	if err != nil {
		return nil, fmt.Errorf("查询附件墙交易：%w", err)
	}
	out := make([]galleryTxRow, 0)
	for rows.Next() {
		var (
			row                                         galleryTxRow
			happenedText                                string
			note, catID, catName, accountName, currency sql.NullString
			native                                      sql.NullFloat64
			attachments                                 sql.NullString
		)
		if err := rows.Scan(&row.syncID, &row.txType, &row.amount, &happenedText,
			&note, &catID, &catName, &accountName, &currency, &native, &attachments); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("扫描附件墙交易：%w", err)
		}
		row.happenedAt, err = parseStoredTime(happenedText)
		if err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("解析附件墙交易时间：%w", err)
		}
		row.note = nullableString(note)
		row.categorySyncID = nullableString(catID)
		row.categoryName = nullableString(catName)
		row.accountName = nullableString(accountName)
		row.currencyCode = nullableString(currency)
		row.nativeAmount = nullableFloat(native)
		row.attachmentsRaw = nullableString(attachments)
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("遍历附件墙交易：%w", err)
	}
	if err := rows.Close(); err != nil {
		return nil, fmt.Errorf("关闭附件墙交易游标：%w", err)
	}
	return out, nil
}

func decodeGalleryRefs(row galleryTxRow) []galleryRef {
	if row.attachmentsRaw == nil {
		return nil
	}
	raw := strings.TrimSpace(*row.attachmentsRaw)
	if raw == "" || !json.Valid([]byte(raw)) {
		return nil
	}
	dec := json.NewDecoder(bytes.NewBufferString(raw))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil
	}
	refs := make([]galleryRef, 0)
	add := func(indexKey string, entry any) {
		obj, ok := entry.(map[string]any)
		if !ok {
			return
		}
		fileName, ok := obj["fileName"]
		if !ok || fileName == nil {
			return
		}
		cloudID, _ := obj["cloudFileId"].(string)
		key := "local:" + row.syncID + ":" + indexKey
		if cloudID != "" {
			key = cloudID
		}
		refs = append(refs, galleryRef{
			key: key, cloudID: cloudID, attachment: obj, tx: row, refIndex: len(refs),
		})
	}
	switch value := root.(type) {
	case []any:
		for index, entry := range value {
			add(strconv.Itoa(index), entry)
		}
	case map[string]any:
		keys := make([]string, 0, len(value))
		for key := range value {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			add(key, value[key])
		}
	}
	return refs
}

func galleryRefMatches(ref galleryRef, filter GalleryAttachmentFilter, matcher galleryCategoryMatcher) bool {
	if filter.DateFrom != nil && ref.tx.happenedAt.Before(*filter.DateFrom) {
		return false
	}
	if filter.DateTo != nil && !ref.tx.happenedAt.Before(*filter.DateTo) {
		return false
	}
	if matcher.active {
		if ref.tx.categorySyncID != nil {
			if _, ok := matcher.syncIDs[*ref.tx.categorySyncID]; !ok {
				return false
			}
		} else {
			name := ""
			if ref.tx.categoryName != nil {
				name = *ref.tx.categoryName
			}
			if _, ok := matcher.legacy[galleryNameKind{name: name, kind: ref.tx.txType}]; !ok {
				return false
			}
		}
	}
	query := strings.TrimSpace(filter.Q)
	if query == "" {
		return true
	}
	for _, value := range []string{
		galleryScalarText(ref.attachment["originalName"]),
		galleryScalarText(ref.attachment["fileName"]),
		derefOrEmpty(ref.tx.note),
		derefOrEmpty(ref.tx.categoryName),
		derefOrEmpty(ref.tx.accountName),
		galleryAmountText(ref.tx.amount),
	} {
		if galleryContainsFoldASCII(value, query) {
			return true
		}
	}
	return false
}

func galleryScalarText(value any) string {
	switch v := value.(type) {
	case string:
		return v
	case json.Number:
		return string(v)
	case bool:
		if v {
			return "1"
		}
		return "0"
	default:
		return ""
	}
}

func galleryAmountText(value float64) string {
	text := strconv.FormatFloat(value, 'f', -1, 64)
	if !strings.ContainsAny(text, ".eE") {
		text += ".0"
	}
	return text
}

func galleryContainsFoldASCII(value, query string) bool {
	if query == "" {
		return true
	}
	if len(query) > len(value) {
		return false
	}
	for start := 0; start+len(query) <= len(value); start++ {
		matched := true
		for i := range len(query) {
			if galleryFoldASCII(value[start+i]) != galleryFoldASCII(query[i]) {
				matched = false
				break
			}
		}
		if matched {
			return true
		}
	}
	return false
}

func galleryFoldASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

type galleryCategoryRow struct {
	syncID, name, kind, parentSyncID, parentName sql.NullString
	level                                        sql.NullInt64
}

func galleryLevelCoalescedOne(level sql.NullInt64) bool {
	return !level.Valid || level.Int64 == 0 || level.Int64 == 1
}

func loadGalleryCategoryMatcher(
	ctx context.Context, tx *sql.Tx, ownerID, requested string,
	includeChildren, directOnly bool,
) (galleryCategoryMatcher, error) {
	matcher := galleryCategoryMatcher{
		syncIDs: map[string]struct{}{}, legacy: map[galleryNameKind]struct{}{},
	}
	if requested == "" {
		return matcher, nil
	}
	matcher.active = true
	trimmed := strings.TrimSpace(requested)
	if trimmed == "" {
		return matcher, nil
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, name, kind, level, parent_sync_id, parent_name
		FROM user_category_projection WHERE user_id = ?`, ownerID)
	if err != nil {
		return matcher, fmt.Errorf("查询附件墙分类层级：%w", err)
	}
	categories := make([]galleryCategoryRow, 0)
	for rows.Next() {
		var row galleryCategoryRow
		if err := rows.Scan(&row.syncID, &row.name, &row.kind, &row.level,
			&row.parentSyncID, &row.parentName); err != nil {
			_ = rows.Close()
			return matcher, fmt.Errorf("扫描附件墙分类层级：%w", err)
		}
		categories = append(categories, row)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return matcher, fmt.Errorf("遍历附件墙分类层级：%w", err)
	}
	if err := rows.Close(); err != nil {
		return matcher, fmt.Errorf("关闭附件墙分类层级游标：%w", err)
	}

	bySyncID := make(map[string]galleryCategoryRow, len(categories))
	rootsByNameKind := map[galleryNameKind][]string{}
	for _, row := range categories {
		if row.syncID.String == "" {
			continue
		}
		bySyncID[row.syncID.String] = row
		name := strings.TrimSpace(row.name.String)
		kind := strings.TrimSpace(row.kind.String)
		if name != "" && kind != "" && galleryLevelCoalescedOne(row.level) &&
			strings.TrimSpace(row.parentSyncID.String) == "" {
			key := galleryNameKind{name: name, kind: kind}
			rootsByNameKind[key] = append(rootsByNameKind[key], row.syncID.String)
		}
	}
	nullableKindEqual := func(a, b sql.NullString) bool {
		if a.Valid != b.Valid {
			return false
		}
		return !a.Valid || a.String == b.String
	}
	childrenByParent := map[string][]string{}
	for _, row := range categories {
		if row.syncID.String == "" || !row.level.Valid || row.level.Int64 != 2 {
			continue
		}
		parentID := ""
		psid := strings.TrimSpace(row.parentSyncID.String)
		if psid != "" && psid != row.syncID.String {
			if candidate, ok := bySyncID[psid]; ok &&
				galleryLevelCoalescedOne(candidate.level) &&
				nullableKindEqual(candidate.kind, row.kind) {
				parentID = candidate.syncID.String
			}
		}
		if parentID == "" {
			parentName := strings.TrimSpace(row.parentName.String)
			kind := strings.TrimSpace(row.kind.String)
			if parentName != "" && kind != "" {
				matches := make([]string, 0)
				for _, rootID := range rootsByNameKind[galleryNameKind{name: parentName, kind: kind}] {
					if rootID != row.syncID.String {
						matches = append(matches, rootID)
					}
				}
				if len(matches) == 1 {
					parentID = matches[0]
				}
			}
		}
		if parentID != "" {
			childrenByParent[parentID] = append(childrenByParent[parentID], row.syncID.String)
		}
	}

	matcher.syncIDs[trimmed] = struct{}{}
	cat, ok := bySyncID[trimmed]
	if !ok {
		return matcher, nil
	}
	addLegacy := func(row galleryCategoryRow) {
		if row.name.String != "" && row.kind.String != "" {
			matcher.legacy[galleryNameKind{name: row.name.String, kind: row.kind.String}] = struct{}{}
		}
	}
	addLegacy(cat)
	if includeChildren && !directOnly {
		for _, childID := range childrenByParent[trimmed] {
			matcher.syncIDs[childID] = struct{}{}
			if child, ok := bySyncID[childID]; ok {
				addLegacy(child)
			}
		}
	}
	return matcher, nil
}

func loadGalleryStoredFiles(
	ctx context.Context, tx *sql.Tx, ledgerID string, ids map[string]struct{},
) (map[string]*string, error) {
	out := map[string]*string{}
	if len(ids) == 0 {
		return out, nil
	}
	all := make([]string, 0, len(ids))
	for id := range ids {
		all = append(all, id)
	}
	sort.Strings(all)
	const chunkSize = 500
	for start := 0; start < len(all); start += chunkSize {
		end := min(start+chunkSize, len(all))
		chunk := all[start:end]
		placeholders := strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")
		args := make([]any, 0, len(chunk)+1)
		args = append(args, ledgerID)
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT id, mime_type FROM attachment_files
			WHERE ledger_id = ? AND attachment_kind = 'transaction'
			  AND id IN (`+placeholders+`)`, args...)
		if err != nil {
			return nil, fmt.Errorf("查询附件墙已存文件：%w", err)
		}
		for rows.Next() {
			var (
				id   string
				mime sql.NullString
			)
			if err := rows.Scan(&id, &mime); err != nil {
				_ = rows.Close()
				return nil, fmt.Errorf("扫描附件墙已存文件：%w", err)
			}
			out[id] = nullableString(mime)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("遍历附件墙已存文件：%w", err)
		}
		if err := rows.Close(); err != nil {
			return nil, fmt.Errorf("关闭附件墙已存文件游标：%w", err)
		}
	}
	return out, nil
}
