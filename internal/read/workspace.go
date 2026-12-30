package read

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/fishdivinity/beehive/internal/read/aggregate"
)

func validateTZOffsetMinutes(value int) error {
	if value < -720 || value > 840 {
		return ErrInvalidTZOffset
	}
	return nil
}

func (s *Service) loadVisibleLedgerIDs(ctx context.Context, tx *sql.Tx, userID, ledgerID string) ([]ledgerView, []string, error) {
	ledgers, err := s.loadLedgerViewsTx(ctx, tx, userID, ledgerID)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]string, 0, len(ledgers))
	for _, ledger := range ledgers {
		ids = append(ids, ledger.ID)
	}
	return ledgers, ids, nil
}

func loadUserEmailTx(ctx context.Context, tx *sql.Tx, userID string) (*string, error) {
	var email sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT email FROM users WHERE id = ?`, userID).Scan(&email)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读用户邮箱：%w", err)
	}
	return nullableString(email), nil
}

// WorkspaceAnalytics 聚合当前用户可见账本的分析数据。
func (s *Service) WorkspaceAnalytics(
	ctx context.Context, userID string, filter AnalyticsFilter,
) (WorkspaceAnalyticsOut, error) {
	if err := s.requireServerAggregation(); err != nil {
		return WorkspaceAnalyticsOut{}, err
	}
	if filter.Scope == "" {
		filter.Scope = aggregate.ScopeMonth
	}
	if filter.Metric == "" {
		filter.Metric = aggregate.MetricExpense
	}
	switch filter.Metric {
	case aggregate.MetricExpense, aggregate.MetricIncome, aggregate.MetricBalance:
	default:
		return WorkspaceAnalyticsOut{}, aggregate.ErrInvalidAnalyticsMetric
	}
	if err := validateTZOffsetMinutes(filter.TZOffsetMinutes); err != nil {
		return WorkspaceAnalyticsOut{}, err
	}
	now := s.now()
	var out WorkspaceAnalyticsOut
	err := s.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		ledgers, ledgerIDs, err := s.loadVisibleLedgerIDs(ctx, tx, userID, filter.LedgerID)
		if err != nil {
			return err
		}
		monthStartDay := 1
		if !filter.NaturalMonth && len(ledgers) == 1 {
			monthStartDay = ledgers[0].MonthStartDay
		}
		rr, err := aggregate.ResolveAnalyticsRange(
			filter.Scope, filter.Period, now, filter.TZOffsetMinutes, monthStartDay)
		if err != nil {
			return err
		}
		acc, err := aggregate.NewAnalyticsAccumulator(aggregate.AnalyticsInput{
			Scope:           filter.Scope,
			Metric:          filter.Metric,
			Period:          filter.Period,
			Now:             now,
			TZOffsetMinutes: filter.TZOffsetMinutes,
			MonthStartDay:   monthStartDay,
		}, rr)
		if err != nil {
			return err
		}
		if len(ledgerIDs) > 0 {
			query := `SELECT tx_type, COALESCE(native_amount, amount), happened_at,
				category_name, exclude_from_stats
				FROM read_tx_projection WHERE ledger_id IN (` + placeholders(len(ledgerIDs)) + `)`
			args := make([]any, 0, len(ledgerIDs))
			for _, id := range ledgerIDs {
				args = append(args, id)
			}
			if rr.Start != nil {
				query += ` AND happened_at >= ?`
				args = append(args, formatStoredTime(*rr.Start))
			}
			if rr.End != nil {
				query += ` AND happened_at < ?`
				args = append(args, formatStoredTime(*rr.End))
			}
			query += ` AND exclude_from_stats = 0`
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("查询 analytics 交易：%w", err)
			}
			for rows.Next() {
				var (
					txType           string
					amount           float64
					happenedAtRaw    string
					categoryName     sql.NullString
					excludeFromStats int64
				)
				if err := rows.Scan(&txType, &amount, &happenedAtRaw, &categoryName, &excludeFromStats); err != nil {
					_ = rows.Close()
					return fmt.Errorf("扫描 analytics 交易：%w", err)
				}
				happenedAt, err := parseStoredTime(happenedAtRaw)
				if err != nil {
					_ = rows.Close()
					return err
				}
				acc.Add(aggregate.Transaction{
					TxType: txType, Amount: amount, NativeAmount: &amount,
					HappenedAt: happenedAt, CategoryName: categoryName.String,
					ExcludeFromStats: excludeFromStats != 0,
				})
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf("读 analytics 交易：%w", err)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf("关闭 analytics 交易游标：%w", err)
			}
		}
		out = acc.Finish()
		return nil
	})
	if err != nil {
		return WorkspaceAnalyticsOut{}, err
	}
	return out, nil
}

// WorkspaceAccounts 返回可见账本中的账户及交易统计。
func (s *Service) WorkspaceAccounts(
	ctx context.Context, userID string, filter WorkspaceListFilter,
) ([]WorkspaceAccountOut, error) {
	if err := s.requireServerAggregation(); err != nil {
		return nil, err
	}
	limit, err := resolveLimit(filter.Limit, 500, 5000)
	if err != nil {
		return nil, err
	}
	if err := validateOffset(filter.Offset); err != nil {
		return nil, err
	}
	offset := filter.Offset
	out := make([]WorkspaceAccountOut, 0)
	err = s.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		ledgers, ledgerIDs, err := s.loadVisibleLedgerIDs(ctx, tx, userID, filter.LedgerID)
		if err != nil {
			return err
		}
		if filter.LedgerID == "" {
			ledgerIDs = ledgerIDs[:0]
			for _, ledger := range ledgers {
				if ledger.UserID == userID {
					ledgerIDs = append(ledgerIDs, ledger.ID)
				}
			}
		}
		if len(ledgerIDs) == 0 {
			return nil
		}
		lastChangeID, err := userScopeChangeTx(ctx, tx, userID, "account")
		if err != nil {
			return err
		}
		targetEmail, err := loadUserEmailTx(ctx, tx, userID)
		if err != nil {
			return err
		}

		txQuery := `SELECT tx_type, amount, account_sync_id, from_account_sync_id, to_account_sync_id
			FROM read_tx_projection WHERE ledger_id IN (` + placeholders(len(ledgerIDs)) + `)`
		txArgs := make([]any, 0, len(ledgerIDs))
		for _, id := range ledgerIDs {
			txArgs = append(txArgs, id)
		}
		txRows, err := tx.QueryContext(ctx, txQuery, txArgs...)
		if err != nil {
			return fmt.Errorf("查询账户统计交易：%w", err)
		}
		statsAcc := aggregate.NewAccountStatsAccumulator()
		for txRows.Next() {
			var (
				txType                  string
				amount                  float64
				accountID, fromID, toID sql.NullString
			)
			if err := txRows.Scan(&txType, &amount, &accountID, &fromID, &toID); err != nil {
				_ = txRows.Close()
				return fmt.Errorf("扫描账户统计交易：%w", err)
			}
			statsAcc.Add(aggregate.Transaction{
				TxType: txType, Amount: amount,
				AccountSyncID: accountID.String, FromAccountSyncID: fromID.String,
				ToAccountSyncID: toID.String,
			})
		}
		if err := txRows.Err(); err != nil {
			_ = txRows.Close()
			return fmt.Errorf("读账户统计交易：%w", err)
		}
		if err := txRows.Close(); err != nil {
			return fmt.Errorf("关闭账户统计游标：%w", err)
		}
		statsByAccount := statsAcc.Finish()

		accountQuery := `
			SELECT sync_id, name, account_type, currency, initial_balance, note,
				credit_limit, billing_day, payment_due_day, billing_day_rule, bank_name, card_last_four, hidden,
				exclude_from_total
			FROM user_account_projection WHERE user_id = ?`
		accountArgs := []any{userID}
		if filter.Q != "" {
			accountQuery += ` AND LOWER(COALESCE(name, '')) LIKE LOWER(?)`
			accountArgs = append(accountArgs, likePattern(filter.Q))
		}
		accountQuery += ` ORDER BY sync_id ASC`
		accountRows, err := tx.QueryContext(ctx, accountQuery, accountArgs...)
		if err != nil {
			return fmt.Errorf("查询 workspace 账户：%w", err)
		}
		records := make([]WorkspaceAccountOut, 0)
		for accountRows.Next() {
			var (
				syncID, name, accountType, currency, note, bankName, cardLastFour sql.NullString
				billingDayRule                                                    sql.NullString
				initialBalance, creditLimit                                       sql.NullFloat64
				billingDay, paymentDueDay                                         sql.NullInt64
				hidden, excludeFromTotal                                          int64
			)
			if err := accountRows.Scan(&syncID, &name, &accountType, &currency, &initialBalance,
				&note, &creditLimit, &billingDay, &paymentDueDay, &billingDayRule, &bankName, &cardLastFour, &hidden,
				&excludeFromTotal); err != nil {
				_ = accountRows.Close()
				return fmt.Errorf("扫描 workspace 账户：%w", err)
			}
			displayName := strings.TrimSpace(name.String)
			if displayName == "" {
				continue
			}
			initial := 0.0
			if initialBalance.Valid {
				initial = initialBalance.Float64
			}
			stats := statsByAccount[syncID.String]
			empty := ""
			userIDCopy := userID
			records = append(records, WorkspaceAccountOut{
				ID:               syncID.String,
				Name:             displayName,
				AccountType:      nullableString(accountType),
				Currency:         nullableString(currency),
				InitialBalance:   &initial,
				LastChangeID:     lastChangeID,
				LedgerID:         &empty,
				LedgerName:       &empty,
				CreatedByUserID:  &userIDCopy,
				CreatedByEmail:   targetEmail,
				Note:             nullableString(note),
				CreditLimit:      nullableFloat(creditLimit),
				BillingDay:       nullableInt(billingDay),
				PaymentDueDay:    nullableInt(paymentDueDay),
				BillingDayRule:   nullableString(billingDayRule),
				BankName:         nullableString(bankName),
				CardLastFour:     nullableString(cardLastFour),
				Hidden:           hidden != 0,
				ExcludeFromTotal: excludeFromTotal != 0,
				TxCount:          stats.Count,
				// 出口舍入（上游 list_workspace_accounts，issue #165）：4 路累加 + float 合并
				// 会产生分以下尾差，仅在输出前按账户币种两位小数 HALF_UP 修整并归一负零；
				// initial_balance 本身按上游保持原值，AggregateAccountStats 内部保留原始值。
				IncomeTotal:  roundCurrencyAmount(stats.Income),
				ExpenseTotal: roundCurrencyAmount(stats.Expense),
				Balance:      roundCurrencyAmount(initial + stats.Balance),
			})
		}
		if err := accountRows.Err(); err != nil {
			_ = accountRows.Close()
			return fmt.Errorf("读 workspace 账户：%w", err)
		}
		if err := accountRows.Close(); err != nil {
			return fmt.Errorf("关闭 workspace 账户游标：%w", err)
		}
		sort.SliceStable(records, func(i, j int) bool {
			return strings.ToLower(records[i].Name) < strings.ToLower(records[j].Name)
		})
		if offset < len(records) {
			end := min(offset+limit, len(records))
			out = records[offset:end]
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// normalizeCategoryKind 把客户端同步来的未知 category.kind 映射到 Web 认识的枚举。
//
// 上游 Web 分类页按 kind 直接索引 {expense,income,transfer} 分组，未知值会让整页
// 渲染抛 TypeError（无错误边界 → 白屏）。App 4.1.1 同步数据里出现过数值 kind
// （如 "17"），读接口回退为 expense，让异常分类仍可见、可管理、可删除。
func normalizeCategoryKind(kind string) string {
	switch kind {
	case "expense", "income", "transfer":
		return kind
	default:
		return "expense"
	}
}

// WorkspaceCategories 返回可见账本中的分类及交易数。
func (s *Service) WorkspaceCategories(
	ctx context.Context, userID string, filter WorkspaceListFilter,
) ([]WorkspaceCategoryOut, error) {
	limit, err := resolveLimit(filter.Limit, 500, 5000)
	if err != nil {
		return nil, err
	}
	if err := validateOffset(filter.Offset); err != nil {
		return nil, err
	}
	offset := filter.Offset
	out := make([]WorkspaceCategoryOut, 0)
	err = s.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		_, ledgerIDs, err := s.loadVisibleLedgerIDs(ctx, tx, userID, filter.LedgerID)
		if err != nil {
			return err
		}
		if len(ledgerIDs) == 0 {
			return nil
		}
		lastChangeID, err := userScopeChangeTx(ctx, tx, userID, "category")
		if err != nil {
			return err
		}
		targetEmail, err := loadUserEmailTx(ctx, tx, userID)
		if err != nil {
			return err
		}
		txCountByCategory := make(map[string]int)
		countArgs := make([]any, 0, len(ledgerIDs))
		for _, id := range ledgerIDs {
			countArgs = append(countArgs, id)
		}
		countRows, err := tx.QueryContext(ctx, `
			SELECT category_sync_id, COUNT(*) FROM read_tx_projection
			WHERE ledger_id IN (`+placeholders(len(ledgerIDs))+`) AND category_sync_id IS NOT NULL
			GROUP BY category_sync_id`, countArgs...)
		if err != nil {
			return fmt.Errorf("查询分类交易计数：%w", err)
		}
		for countRows.Next() {
			var categoryID sql.NullString
			var count int
			if err := countRows.Scan(&categoryID, &count); err != nil {
				_ = countRows.Close()
				return fmt.Errorf("扫描分类交易计数：%w", err)
			}
			if categoryID.String != "" {
				txCountByCategory[categoryID.String] += count
			}
		}
		if err := countRows.Err(); err != nil {
			_ = countRows.Close()
			return fmt.Errorf("读分类交易计数：%w", err)
		}
		if err := countRows.Close(); err != nil {
			return fmt.Errorf("关闭分类计数游标：%w", err)
		}

		query := `
			SELECT sync_id, name, kind, level, sort_order, icon, icon_type,
				custom_icon_path, icon_cloud_file_id, icon_cloud_sha256, parent_name, parent_sync_id
			FROM user_category_projection WHERE user_id = ?`
		args := []any{userID}
		if filter.Q != "" {
			query += ` AND LOWER(COALESCE(name, '')) LIKE LOWER(?)`
			args = append(args, likePattern(filter.Q))
		}
		query += ` ORDER BY sync_id ASC`
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("查询 workspace 分类：%w", err)
		}
		records := make([]WorkspaceCategoryOut, 0)
		for rows.Next() {
			var (
				syncID, name, kind, icon, iconType, customPath, iconFileID, iconSHA sql.NullString
				parentName, parentSyncID                                            sql.NullString
				level, sortOrder                                                    sql.NullInt64
			)
			if err := rows.Scan(&syncID, &name, &kind, &level, &sortOrder, &icon, &iconType,
				&customPath, &iconFileID, &iconSHA, &parentName, &parentSyncID); err != nil {
				_ = rows.Close()
				return fmt.Errorf("扫描 workspace 分类：%w", err)
			}
			displayName := strings.TrimSpace(name.String)
			if displayName == "" {
				continue
			}
			kindText := "expense"
			if kind.Valid && kind.String != "" {
				kindText = normalizeCategoryKind(kind.String)
			}
			levelValue := 1
			if level.Valid && level.Int64 != 0 {
				levelValue = int(level.Int64)
			}
			sortValue := 0
			if sortOrder.Valid {
				sortValue = int(sortOrder.Int64)
			}
			empty := ""
			userIDCopy := userID
			records = append(records, WorkspaceCategoryOut{
				ID:              syncID.String,
				Name:            displayName,
				Kind:            kindText,
				Level:           levelValue,
				SortOrder:       sortValue,
				Icon:            nullableString(icon),
				IconType:        nullableString(iconType),
				CustomIconPath:  nullableString(customPath),
				IconCloudFileID: nullableString(iconFileID),
				IconCloudSHA256: nullableString(iconSHA),
				ParentName:      nullableString(parentName),
				ParentSyncID:    nullableString(parentSyncID),
				LastChangeID:    lastChangeID,
				LedgerID:        &empty,
				LedgerName:      &empty,
				CreatedByUserID: &userIDCopy,
				CreatedByEmail:  targetEmail,
				TxCount:         txCountByCategory[syncID.String],
			})
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("读 workspace 分类：%w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("关闭 workspace 分类游标：%w", err)
		}
		sort.SliceStable(records, func(i, j int) bool {
			if records[i].Kind != records[j].Kind {
				return records[i].Kind < records[j].Kind
			}
			if records[i].SortOrder != records[j].SortOrder {
				return records[i].SortOrder < records[j].SortOrder
			}
			return strings.ToLower(records[i].Name) < strings.ToLower(records[j].Name)
		})
		if offset < len(records) {
			end := min(offset+limit, len(records))
			out = records[offset:end]
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// WorkspaceTags 返回可见账本中的标签及交易统计。
func (s *Service) WorkspaceTags(
	ctx context.Context, userID string, filter WorkspaceListFilter,
) ([]WorkspaceTagOut, error) {
	if err := s.requireServerAggregation(); err != nil {
		return nil, err
	}
	limit, err := resolveLimit(filter.Limit, 500, 5000)
	if err != nil {
		return nil, err
	}
	if err := validateOffset(filter.Offset); err != nil {
		return nil, err
	}
	offset := filter.Offset
	out := make([]WorkspaceTagOut, 0)
	err = s.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		_, ledgerIDs, err := s.loadVisibleLedgerIDs(ctx, tx, userID, filter.LedgerID)
		if err != nil {
			return err
		}
		lastChangeID, err := userScopeChangeTx(ctx, tx, userID, "tag")
		if err != nil {
			return err
		}
		targetEmail, err := loadUserEmailTx(ctx, tx, userID)
		if err != nil {
			return err
		}
		query := `SELECT sync_id, name, color FROM user_tag_projection WHERE user_id = ?`
		args := []any{userID}
		if filter.Q != "" {
			query += ` AND LOWER(COALESCE(name, '')) LIKE LOWER(?)`
			args = append(args, likePattern(filter.Q))
		}
		query += ` ORDER BY sync_id ASC`
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("查询 workspace 标签：%w", err)
		}
		records := make([]WorkspaceTagOut, 0)
		refs := make([]aggregate.TagRef, 0)
		for rows.Next() {
			var syncID, name, color sql.NullString
			if err := rows.Scan(&syncID, &name, &color); err != nil {
				_ = rows.Close()
				return fmt.Errorf("扫描 workspace 标签：%w", err)
			}
			displayName := strings.TrimSpace(name.String)
			if displayName == "" {
				continue
			}
			empty := ""
			userIDCopy := userID
			records = append(records, WorkspaceTagOut{
				ID:              syncID.String,
				Name:            displayName,
				Color:           nullableString(color),
				LastChangeID:    lastChangeID,
				LedgerID:        &empty,
				LedgerName:      &empty,
				CreatedByUserID: &userIDCopy,
				CreatedByEmail:  targetEmail,
			})
			if syncID.String != "" {
				refs = append(refs, aggregate.TagRef{ID: syncID.String, Name: displayName})
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("读 workspace 标签：%w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("关闭 workspace 标签游标：%w", err)
		}
		statsAcc := aggregate.NewTagStatsAccumulator(refs)
		if len(ledgerIDs) > 0 {
			txArgs := make([]any, 0, len(ledgerIDs))
			for _, id := range ledgerIDs {
				txArgs = append(txArgs, id)
			}
			txRows, err := tx.QueryContext(ctx, `
				SELECT tx_type, amount, native_amount, exclude_from_stats, tag_sync_ids_json, tags_csv
				FROM read_tx_projection WHERE ledger_id IN (`+placeholders(len(ledgerIDs))+`)
				  AND exclude_from_stats = 0`, txArgs...)
			if err != nil {
				return fmt.Errorf("查询标签统计交易：%w", err)
			}
			for txRows.Next() {
				var (
					txType                  string
					amount                  float64
					nativeAmount            sql.NullFloat64
					excludeFromStats        int64
					tagSyncIDsJSON, tagsCSV sql.NullString
				)
				if err := txRows.Scan(&txType, &amount, &nativeAmount, &excludeFromStats, &tagSyncIDsJSON, &tagsCSV); err != nil {
					_ = txRows.Close()
					return fmt.Errorf("扫描标签统计交易：%w", err)
				}
				statsAcc.Add(aggregate.Transaction{
					TxType: txType, Amount: amount, NativeAmount: nullableFloat(nativeAmount),
					ExcludeFromStats: excludeFromStats != 0,
					TagSyncIDsJSON:   tagSyncIDsJSON.String, TagsCSV: tagsCSV.String,
				})
			}
			if err := txRows.Err(); err != nil {
				_ = txRows.Close()
				return fmt.Errorf("读标签统计交易：%w", err)
			}
			if err := txRows.Close(); err != nil {
				return fmt.Errorf("关闭标签统计游标：%w", err)
			}
		}
		stats := statsAcc.Finish()
		for i := range records {
			stat := stats[records[i].ID]
			records[i].TxCount = stat.Count
			records[i].ExpenseTotal = stat.ExpenseTotal
			records[i].IncomeTotal = stat.IncomeTotal
		}
		sort.SliceStable(records, func(i, j int) bool {
			return strings.ToLower(records[i].Name) < strings.ToLower(records[j].Name)
		})
		if offset < len(records) {
			end := min(offset+limit, len(records))
			out = records[offset:end]
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// WorkspaceLedgerCounts 返回可见账本的交易数量与活跃天数。
func (s *Service) WorkspaceLedgerCounts(
	ctx context.Context, userID string, filter LedgerCountsFilter,
) (WorkspaceLedgerCountsOut, error) {
	if err := s.requireServerAggregation(); err != nil {
		return WorkspaceLedgerCountsOut{}, err
	}
	var out WorkspaceLedgerCountsOut
	now := s.now()
	err := s.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		_, ledgerIDs, err := s.loadVisibleLedgerIDs(ctx, tx, userID, filter.LedgerID)
		if err != nil {
			return err
		}
		if len(ledgerIDs) == 0 {
			return nil
		}
		args := make([]any, 0, len(ledgerIDs))
		for _, id := range ledgerIDs {
			args = append(args, id)
		}
		var firstRaw sql.NullString
		if err := tx.QueryRowContext(ctx, `
			SELECT COUNT(*), MIN(happened_at) FROM read_tx_projection
			WHERE ledger_id IN (`+placeholders(len(ledgerIDs))+`)`, args...,
		).Scan(&out.TxCount, &firstRaw); err != nil {
			return fmt.Errorf("统计 ledger counts：%w", err)
		}
		if out.TxCount == 0 {
			return nil
		}
		if firstRaw.Valid && firstRaw.String != "" {
			first, err := parseStoredTime(firstRaw.String)
			if err != nil {
				return err
			}
			out.FirstTxAt = timePtrFormatted(&first)
			firstDay := time.Date(first.Year(), first.Month(), first.Day(), 0, 0, 0, 0, time.UTC)
			nowUTC := now.UTC()
			today := time.Date(nowUTC.Year(), nowUTC.Month(), nowUTC.Day(), 0, 0, 0, 0, time.UTC)
			out.DaysSinceFirstTx = int(today.Sub(firstDay).Hours()/24) + 1
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT happened_at FROM read_tx_projection
			WHERE ledger_id IN (`+placeholders(len(ledgerIDs))+`)`, args...)
		if err != nil {
			return fmt.Errorf("查询记账日期：%w", err)
		}
		days := make(map[string]struct{})
		for rows.Next() {
			var raw sql.NullString
			if err := rows.Scan(&raw); err != nil {
				_ = rows.Close()
				return fmt.Errorf("扫描记账日期：%w", err)
			}
			if !raw.Valid || raw.String == "" {
				continue
			}
			parsed, err := parseStoredTime(raw.String)
			if err != nil {
				_ = rows.Close()
				return err
			}
			days[parsed.UTC().Format("2006-01-02")] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("读记账日期：%w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("关闭记账日期游标：%w", err)
		}
		out.DistinctDays = len(days)
		return nil
	})
	if err != nil {
		return WorkspaceLedgerCountsOut{}, err
	}
	return out, nil
}

// NetWorthHistory 返回可见账本中账户的净值历史。
func (s *Service) NetWorthHistory(
	ctx context.Context, userID string, filter NetWorthFilter,
) (NetWorthHistoryOut, error) {
	if err := s.requireServerAggregation(); err != nil {
		return NetWorthHistoryOut{}, err
	}
	if err := validateTZOffsetMinutes(filter.TZOffsetMinutes); err != nil {
		return NetWorthHistoryOut{}, err
	}
	now := s.now()
	out := NetWorthHistoryOut{Series: []NetWorthHistorySeriesItemOut{}}
	err := s.db.WithReadTx(ctx, func(tx *sql.Tx) error {
		ledgers, ledgerIDs, err := s.loadVisibleLedgerIDs(ctx, tx, userID, filter.LedgerID)
		if err != nil {
			return err
		}
		if filter.LedgerID == "" {
			owned := ledgerIDs[:0]
			for _, ledger := range ledgers {
				if ledger.UserID == userID {
					owned = append(owned, ledger.ID)
				}
			}
			ledgerIDs = owned
		}
		if len(ledgerIDs) == 0 {
			return nil
		}
		accounts := make([]aggregate.Account, 0)
		accountRows, err := tx.QueryContext(ctx, `
			SELECT sync_id, account_type, currency, initial_balance
			FROM user_account_projection WHERE user_id = ? AND exclude_from_total = 0`, userID)
		if err != nil {
			return fmt.Errorf("查询净值账户：%w", err)
		}
		currencies := make(map[string]struct{})
		for accountRows.Next() {
			var (
				syncID, accountType, currency sql.NullString
				initialBalance                sql.NullFloat64
			)
			if err := accountRows.Scan(&syncID, &accountType, &currency, &initialBalance); err != nil {
				_ = accountRows.Close()
				return fmt.Errorf("扫描净值账户：%w", err)
			}
			accounts = append(accounts, aggregate.Account{
				SyncID:         syncID.String,
				AccountType:    accountType.String,
				Currency:       currency.String,
				InitialBalance: initialBalance.Float64,
			})
			currencyCode := strings.ToUpper(strings.TrimSpace(currency.String))
			if currencyCode == "" {
				currencyCode = "CNY"
			}
			currencies[currencyCode] = struct{}{}
		}
		if err := accountRows.Err(); err != nil {
			_ = accountRows.Close()
			return fmt.Errorf("读净值账户：%w", err)
		}
		if err := accountRows.Close(); err != nil {
			return fmt.Errorf("关闭净值账户游标：%w", err)
		}

		var primaryCurrency sql.NullString
		err = tx.QueryRowContext(ctx,
			`SELECT primary_currency FROM user_profiles WHERE user_id = ?`, userID,
		).Scan(&primaryCurrency)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("读主币种：%w", err)
		}
		base := strings.ToUpper(strings.TrimSpace(primaryCurrency.String))
		if base == "" && len(currencies) == 1 {
			for currency := range currencies {
				base = currency
			}
		}
		var cachePayload map[string]any
		if s.rateCache != nil && base != "" {
			cachePayload, err = s.rateCache(ctx, tx, base)
			if err != nil {
				return err
			}
		}

		overrides := make([]aggregate.ExchangeRateOverride, 0)
		overrideRows, err := tx.QueryContext(ctx, `
			SELECT base_currency, quote_currency, rate
			FROM user_exchange_rate_projection WHERE user_id = ?`, userID)
		if err != nil {
			return fmt.Errorf("查询汇率覆盖：%w", err)
		}
		for overrideRows.Next() {
			var baseCurrency, quoteCurrency, rate string
			if err := overrideRows.Scan(&baseCurrency, &quoteCurrency, &rate); err != nil {
				_ = overrideRows.Close()
				return fmt.Errorf("扫描汇率覆盖：%w", err)
			}
			overrides = append(overrides, aggregate.ExchangeRateOverride{
				BaseCurrency: baseCurrency, QuoteCurrency: quoteCurrency, Rate: rate,
			})
		}
		if err := overrideRows.Err(); err != nil {
			_ = overrideRows.Close()
			return fmt.Errorf("读汇率覆盖：%w", err)
		}
		if err := overrideRows.Close(); err != nil {
			return fmt.Errorf("关闭汇率覆盖游标：%w", err)
		}

		netAcc := aggregate.NewNetWorthAccumulator(aggregate.NetWorthInput{
			Now:             now,
			TZOffsetMinutes: filter.TZOffsetMinutes,
			BaseCurrency:    strings.ToUpper(strings.TrimSpace(primaryCurrency.String)),
			CachePayload:    cachePayload,
			Overrides:       overrides,
			Accounts:        accounts,
		})
		txArgs := make([]any, 0, len(ledgerIDs))
		for _, id := range ledgerIDs {
			txArgs = append(txArgs, id)
		}
		txRows, err := tx.QueryContext(ctx, `
			SELECT tx_type, amount, happened_at, account_sync_id,
				from_account_sync_id, to_account_sync_id
			FROM read_tx_projection WHERE ledger_id IN (`+placeholders(len(ledgerIDs))+`)
			ORDER BY happened_at ASC`, txArgs...)
		if err != nil {
			return fmt.Errorf("查询净值交易：%w", err)
		}
		for txRows.Next() {
			var (
				txType                  string
				amount                  float64
				happenedAtRaw           string
				accountID, fromID, toID sql.NullString
			)
			if err := txRows.Scan(&txType, &amount, &happenedAtRaw, &accountID, &fromID, &toID); err != nil {
				_ = txRows.Close()
				return fmt.Errorf("扫描净值交易：%w", err)
			}
			happenedAt, err := parseStoredTime(happenedAtRaw)
			if err != nil {
				_ = txRows.Close()
				return err
			}
			netAcc.Add(aggregate.Transaction{
				TxType: txType, Amount: amount, HappenedAt: happenedAt,
				AccountSyncID: accountID.String, FromAccountSyncID: fromID.String,
				ToAccountSyncID: toID.String,
			})
		}
		if err := txRows.Err(); err != nil {
			_ = txRows.Close()
			return fmt.Errorf("读净值交易：%w", err)
		}
		if err := txRows.Close(); err != nil {
			return fmt.Errorf("关闭净值交易游标：%w", err)
		}
		out = netAcc.Finish()
		return nil
	})
	if err != nil {
		return NetWorthHistoryOut{}, err
	}
	if out.Series == nil {
		out.Series = []NetWorthHistorySeriesItemOut{}
	}
	return out, nil
}
