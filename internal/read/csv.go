package read

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

var csvHeadersByLang = map[string][]string{
	"zh-CN": {
		"类型", "分类", "二级分类", "金额", "币种", "账户", "转出账户",
		"转入账户", "备注", "时间", "标签", "附件",
	},
	"zh-TW": {
		"類型", "分類", "二級分類", "金額", "幣種", "帳戶", "轉出帳戶",
		"轉入帳戶", "備註", "時間", "標籤", "附件",
	},
	"en": {
		"Type", "Category", "Subcategory", "Amount", "Currency",
		"Account", "From Account", "To Account", "Note", "Time", "Tags", "Attachments",
	},
}

var csvTypeLabelsByLang = map[string]map[string]string{
	"zh-CN": {"income": "收入", "expense": "支出", "transfer": "转账"},
	"zh-TW": {"income": "收入", "expense": "支出", "transfer": "轉帳"},
	"en":    {"income": "Income", "expense": "Expense", "transfer": "Transfer"},
}

// NormalizeCSVLang 把 lang 归一化到 zh-CN / zh-TW / en，无法识别时回退 en。
func NormalizeCSVLang(lang string) string {
	value := strings.ToLower(strings.ReplaceAll(strings.TrimSpace(lang), "_", "-"))
	if strings.HasPrefix(value, "zh-tw") || value == "zh-hant" || value == "zh-hk" || value == "zh-mo" {
		return "zh-TW"
	}
	if strings.HasPrefix(value, "zh") {
		return "zh-CN"
	}
	return "en"
}

// CSVHeaders 返回指定语言的 CSV 表头。
func CSVHeaders(lang string) []string {
	return csvHeadersByLang[NormalizeCSVLang(lang)]
}

// CSVTypeLabels 返回指定语言的交易类型显示名。
func CSVTypeLabels(lang string) map[string]string {
	return csvTypeLabelsByLang[NormalizeCSVLang(lang)]
}

// CSVField 是 RFC 4180 字段转义：逗号、双引号、CR、LF 触发包裹与双引号翻倍。
func CSVField(value string) string {
	if value == "" {
		return ""
	}
	if strings.ContainsAny(value, ",\"\r\n") {
		return `"` + strings.ReplaceAll(value, `"`, `""`) + `"`
	}
	return value
}

// SanitizeFilename 复刻上游文件名净化：非法字符换成下划线，去除首尾空白与点，最多 64 字符。
func SanitizeFilename(name string) string {
	trimmed := strings.TrimSpace(name)
	var builder strings.Builder
	for _, r := range trimmed {
		switch r {
		case '\\', '/', ':', '*', '?', '"', '<', '>', '|', '\r', '\n':
			builder.WriteByte('_')
		default:
			builder.WriteRune(r)
		}
	}
	safe := strings.Trim(builder.String(), " .")
	if safe == "" {
		safe = "ledger"
	}
	if utf8.RuneCountInString(safe) > 64 {
		runes := []rune(safe)
		safe = string(runes[:64])
	}
	return safe
}

func asciiFilenameFallback(filename string) string {
	var builder strings.Builder
	for _, r := range filename {
		if r > 127 {
			builder.WriteByte('?')
		} else {
			builder.WriteRune(r)
		}
	}
	return builder.String()
}

func percentEncodeRFC5987(value string) string {
	const hex = "0123456789ABCDEF"
	var builder strings.Builder
	for i := 0; i < len(value); i++ {
		b := value[i]
		if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') ||
			b == '-' || b == '.' || b == '_' || b == '~' {
			builder.WriteByte(b)
		} else {
			builder.WriteByte('%')
			builder.WriteByte(hex[b>>4])
			builder.WriteByte(hex[b&0x0F])
		}
	}
	return builder.String()
}

// CSVContentDisposition 生成兼容 ASCII 回退与 RFC 5987 文件名的响应头值。
func CSVContentDisposition(filename string) string {
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`,
		asciiFilenameFallback(filename), percentEncodeRFC5987(filename))
}

// CSVPeriodSegment 生成文件名中的时间范围段；未指定范围时使用当前本地时间。
func CSVPeriodSegment(from, to *time.Time, now time.Time, tzOffsetMinutes int) string {
	if from == nil && to == nil {
		localNow := now.UTC().Add(time.Duration(tzOffsetMinutes) * time.Minute)
		return localNow.Format("20060102-150405")
	}
	fromPart := "all"
	if from != nil {
		fromPart = from.Format("2006-01-02")
	}
	toPart := "all"
	if to != nil {
		toPart = to.Format("2006-01-02")
	}
	return fromPart + "_" + toPart
}

// CSVFilename 生成工作区 CSV 导出的文件名。
func CSVFilename(primaryLedgerName string, from, to *time.Time, now time.Time, tzOffsetMinutes int) string {
	return "beecount-" + SanitizeFilename(primaryLedgerName) + "-" +
		CSVPeriodSegment(from, to, now, tzOffsetMinutes) + ".csv"
}

// CSVOptions 是 CSV 导出的语言、时区与原始日期参数。
type CSVOptions struct {
	Lang            string
	TZOffsetMinutes int
	// DateFromRaw / DateToRaw 是查询串里的原始日期文本，只影响导出文件名里的日期段；
	// 过滤边界仍使用解析后的 UTC 时间。
	DateFromRaw string
	DateToRaw   string
}

// CSVExportMeta 是 CSV 导出准备阶段确定的响应元数据。
type CSVExportMeta struct {
	Filename           string
	ContentDisposition string
	ContentType        string
	CacheControl       string
}

// CSVExport 把「先给 HTTP 响应头、再流式写 body」拆成两步：
// PrepareWorkspaceCSV 决定文件名与可见账本，WriteTo 逐行读取投影并写出。
type CSVExport struct {
	service      *Service
	userID       string
	filter       WorkspaceTransactionFilter
	options      CSVOptions
	lang         string
	ledgerIDs    []string
	currencyByID map[string]string
	meta         CSVExportMeta
}

// Meta 返回准备阶段确定的导出元数据。
func (e *CSVExport) Meta() CSVExportMeta {
	return e.meta
}

// PrepareWorkspaceCSV 校验聚合能力的服务端支持并确定导出账本与文件名。
func (s *Service) PrepareWorkspaceCSV(
	ctx context.Context, userID string, filter WorkspaceTransactionFilter, options CSVOptions,
) (*CSVExport, error) {
	if err := s.requireServerAggregation(); err != nil {
		return nil, err
	}
	var export *CSVExport
	now := s.now()
	err := s.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		ledgers, err := s.loadLedgerViewsTx(ctx, tx, userID, filter.LedgerID)
		if err != nil {
			return err
		}
		primaryName := "ledger"
		ledgerIDs := make([]string, 0, len(ledgers))
		currencyByID := make(map[string]string, len(ledgers))
		for i, ledger := range ledgers {
			ledgerIDs = append(ledgerIDs, ledger.ID)
			currencyByID[ledger.ID] = ledger.Currency
			if i == 0 {
				primaryName = SanitizeFilename(ledger.Name)
			}
		}
		filename := csvFilenameWithRaw(primaryName, filter.DateFrom, filter.DateTo,
			options.DateFromRaw, options.DateToRaw, now, options.TZOffsetMinutes)
		lang := NormalizeCSVLang(options.Lang)
		export = &CSVExport{
			service: s, userID: userID, filter: filter, options: options, lang: lang,
			ledgerIDs: ledgerIDs, currencyByID: currencyByID,
			meta: CSVExportMeta{
				Filename:           filename,
				ContentDisposition: CSVContentDisposition(filename),
				ContentType:        "text/csv; charset=utf-8",
				CacheControl:       "no-store",
			},
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return export, nil
}

// rawCSVDatePrefix 只取原始日期文本前 10 位（空格分隔的时间做规范化），
// 让带偏移的日期在文件名里保持调用方传入的本地日期，而不是 UTC 转换后的日期。
func rawCSVDatePrefix(raw string) string {
	value := strings.TrimSpace(raw)
	if len(value) > 10 && value[10] == ' ' {
		value = value[:10] + "T" + value[11:]
	}
	if len(value) >= 10 {
		return value[:10]
	}
	return ""
}

func csvPeriodSegmentWithRaw(
	from, to *time.Time, fromRaw, toRaw string, now time.Time, tzOffsetMinutes int,
) string {
	if strings.TrimSpace(fromRaw) == "" && strings.TrimSpace(toRaw) == "" {
		return CSVPeriodSegment(from, to, now, tzOffsetMinutes)
	}
	fromPart := "all"
	if prefix := rawCSVDatePrefix(fromRaw); prefix != "" {
		fromPart = prefix
	} else if from != nil {
		fromPart = from.Format("2006-01-02")
	}
	toPart := "all"
	if prefix := rawCSVDatePrefix(toRaw); prefix != "" {
		toPart = prefix
	} else if to != nil {
		toPart = to.Format("2006-01-02")
	}
	return fromPart + "_" + toPart
}

func csvFilenameWithRaw(
	primaryLedgerName string, from, to *time.Time, fromRaw, toRaw string, now time.Time, tzOffsetMinutes int,
) string {
	return "beecount-" + SanitizeFilename(primaryLedgerName) + "-" +
		csvPeriodSegmentWithRaw(from, to, fromRaw, toRaw, now, tzOffsetMinutes) + ".csv"
}

// ExportWorkspaceCSV 准备并同步写出工作区 CSV 导出。
func (s *Service) ExportWorkspaceCSV(
	ctx context.Context, w io.Writer, userID string,
	filter WorkspaceTransactionFilter, options CSVOptions,
) (*CSVExportMeta, error) {
	export, err := s.PrepareWorkspaceCSV(ctx, userID, filter, options)
	if err != nil {
		return nil, err
	}
	if err := export.WriteTo(ctx, w); err != nil {
		meta := export.meta
		return &meta, err
	}
	meta := export.meta
	return &meta, nil
}

type categoryCSVMeta struct {
	level      sql.NullInt64
	parentName sql.NullString
}

func attachmentNames(raw *string) []string {
	attachments := parseAttachments(raw)
	names := make([]string, 0, len(attachments))
	for _, item := range attachments {
		for _, key := range []string{"fileName", "file_name", "name"} {
			value, ok := item[key]
			if !ok || value == nil {
				continue
			}
			text := ""
			switch v := value.(type) {
			case string:
				text = v
			case float64:
				if v != 0 {
					text = strconv.FormatFloat(v, 'g', -1, 64)
				}
			default:
				text = fmt.Sprint(v)
			}
			if text != "" {
				names = append(names, text)
				break
			}
		}
	}
	return names
}

// WriteTo 将已准备的导出内容流式写成 CSV。
func (e *CSVExport) WriteTo(ctx context.Context, w io.Writer) error {
	headers := CSVHeaders(e.lang)
	typeLabels := CSVTypeLabels(e.lang)
	var headerBuilder strings.Builder
	for i, header := range headers {
		if i > 0 {
			headerBuilder.WriteByte(',')
		}
		headerBuilder.WriteString(CSVField(header))
	}
	headerBuilder.WriteByte('\n')
	if _, err := io.WriteString(w, "\ufeff"+headerBuilder.String()); err != nil {
		return fmt.Errorf("写 CSV 表头：%w", err)
	}

	return e.service.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		categoryByUserSync := make(map[string]categoryCSVMeta)
		if len(e.ledgerIDs) > 0 {
			catArgs := make([]any, 0, len(e.ledgerIDs))
			for _, id := range e.ledgerIDs {
				catArgs = append(catArgs, id)
			}
			catRows, err := tx.QueryContext(ctx, `
				SELECT user_id, sync_id, level, parent_name
				FROM user_category_projection
				WHERE user_id IN (
					SELECT DISTINCT user_id FROM read_tx_projection
					WHERE ledger_id IN (`+placeholders(len(e.ledgerIDs))+`)
				)`, catArgs...)
			if err != nil {
				return fmt.Errorf("查询 CSV 分类元数据：%w", err)
			}
			for catRows.Next() {
				var (
					userID, syncID string
					level          sql.NullInt64
					parentName     sql.NullString
				)
				if err := catRows.Scan(&userID, &syncID, &level, &parentName); err != nil {
					_ = catRows.Close()
					return fmt.Errorf("扫描 CSV 分类元数据：%w", err)
				}
				categoryByUserSync[userID+"\x00"+syncID] = categoryCSVMeta{
					level: level, parentName: parentName,
				}
			}
			if err := catRows.Err(); err != nil {
				_ = catRows.Close()
				return fmt.Errorf("读 CSV 分类元数据：%w", err)
			}
			if err := catRows.Close(); err != nil {
				return fmt.Errorf("关闭 CSV 分类游标：%w", err)
			}
		}

		where, args := buildWorkspaceTransactionWhere(e.filter, e.ledgerIDs, true)
		rows, err := tx.QueryContext(ctx,
			`SELECT `+txProjectionColumns+` FROM read_tx_projection `+where+
				` ORDER BY happened_at DESC, tx_index DESC`, args...)
		if err != nil {
			return fmt.Errorf("查询 CSV 交易：%w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			row, err := scanTxProjectionRow(rows)
			if err != nil {
				return fmt.Errorf("扫描 CSV 交易：%w", err)
			}
			isTransfer := row.TxType == "transfer"
			categoryCol := ""
			subCategoryCol := ""
			if !isTransfer {
				categoryName := ""
				if row.CategoryName != nil {
					categoryName = *row.CategoryName
				}
				meta := categoryCSVMeta{}
				if row.CategorySyncID != nil {
					meta = categoryByUserSync[row.ProjectionUserID+"\x00"+*row.CategorySyncID]
				}
				if meta.level.Valid && meta.level.Int64 == 2 &&
					meta.parentName.Valid && meta.parentName.String != "" {
					categoryCol = meta.parentName.String
					subCategoryCol = categoryName
				} else {
					categoryCol = categoryName
				}
			}
			typeLabel := row.TxType
			if labeled, ok := typeLabels[row.TxType]; ok {
				typeLabel = labeled
			}
			localTime := row.HappenedAt.UTC().Add(time.Duration(e.options.TZOffsetMinutes) * time.Minute)
			timeCol := "  " + localTime.Format("2006-01-02 15:04:05") + "  "
			currencyCode := ""
			if row.CurrencyCode != nil && *row.CurrencyCode != "" {
				currencyCode = *row.CurrencyCode
			} else if ledgerCurrency := e.currencyByID[row.ProjectionLedgerID]; ledgerCurrency != "" {
				currencyCode = ledgerCurrency
			} else {
				currencyCode = "CNY"
			}
			currencyCode = strings.ToUpper(currencyCode)
			accountName := ""
			fromName := ""
			toName := ""
			if isTransfer {
				if row.FromAccountName != nil {
					fromName = *row.FromAccountName
				}
				if row.ToAccountName != nil {
					toName = *row.ToAccountName
				}
			} else if row.AccountName != nil {
				accountName = *row.AccountName
			}
			note := ""
			if row.Note != nil {
				note = *row.Note
			}
			fields := []string{
				CSVField(typeLabel),
				CSVField(categoryCol),
				CSVField(subCategoryCol),
				strconv.FormatFloat(row.Amount, 'f', 2, 64),
				CSVField(currencyCode),
				CSVField(accountName),
				CSVField(fromName),
				CSVField(toName),
				CSVField(note),
				CSVField(timeCol),
				CSVField(strings.Join(splitTags(row.TagsCSV), ",")),
				CSVField(strings.Join(attachmentNames(row.AttachmentsJSON), ",")),
			}
			if _, err := io.WriteString(w, strings.Join(fields, ",")+"\n"); err != nil {
				return fmt.Errorf("写 CSV 数据行：%w", err)
			}
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("读 CSV 交易：%w", err)
		}
		return nil
	})
}
