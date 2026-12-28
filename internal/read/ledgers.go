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

func buildReadLedgerOut(view ledgerView, totals aggregate.LedgerTotals, nowText string) ReadLedgerOut {
	return ReadLedgerOut{
		LedgerID:         view.ExternalID,
		LedgerName:       view.Name,
		Currency:         view.Currency,
		MonthStartDay:    view.MonthStartDay,
		TransactionCount: totals.TransactionCount,
		IncomeTotal:      totals.IncomeTotal,
		ExpenseTotal:     totals.ExpenseTotal,
		Balance:          totals.Balance,
		ExportedAt:       nowText,
		UpdatedAt:        nowText,
		Role:             view.Role,
		IsShared:         view.MemberCount > 1,
		MemberCount:      view.MemberCount,
	}
}

func (s *Service) ListLedgers(ctx context.Context, userID string) ([]ReadLedgerOut, error) {
	if err := s.requireServerAggregation(); err != nil {
		return nil, err
	}
	out := make([]ReadLedgerOut, 0)
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		ledgers, err := s.loadLedgerViewsTx(ctx, tx, userID, "")
		if err != nil {
			return err
		}
		nowText := formatTime(s.now())
		for _, ledger := range ledgers {
			totals, err := ledgerTotalsTx(ctx, tx, ledger.ID)
			if err != nil {
				return err
			}
			out = append(out, buildReadLedgerOut(ledger, totals, nowText))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) GetLedger(ctx context.Context, userID, ledgerExternalID string) (*ReadLedgerDetailOut, error) {
	if err := s.requireServerAggregation(); err != nil {
		return nil, err
	}
	var out *ReadLedgerDetailOut
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := s.requireLedgerTx(ctx, tx, userID, ledgerExternalID)
		if err != nil {
			return err
		}
		totals, err := ledgerTotalsTx(ctx, tx, ledger.ID)
		if err != nil {
			return err
		}
		out = &ReadLedgerDetailOut{
			ReadLedgerOut:  buildReadLedgerOut(*ledger, totals, formatTime(s.now())),
			SourceChangeID: ledger.SourceChangeID,
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) GetLedgerStats(ctx context.Context, userID, ledgerExternalID string) (LedgerStatsOut, error) {
	if err := s.requireServerAggregation(); err != nil {
		return LedgerStatsOut{}, err
	}
	var out LedgerStatsOut
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := s.requireLedgerTx(ctx, tx, userID, ledgerExternalID)
		if err != nil {
			return err
		}
		count := func(query string, args ...any) (int, error) {
			var value int
			if err := tx.QueryRowContext(ctx, query, args...).Scan(&value); err != nil {
				return 0, fmt.Errorf("统计读投影：%w", err)
			}
			return value, nil
		}
		if out.TransactionCount, err = count(
			`SELECT COUNT(*) FROM read_tx_projection WHERE ledger_id = ?`, ledger.ID); err != nil {
			return err
		}
		if out.BudgetCount, err = count(
			`SELECT COUNT(*) FROM read_budget_projection WHERE ledger_id = ?`, ledger.ID); err != nil {
			return err
		}
		if out.TransactionTotal, err = count(`
			SELECT COUNT(*) FROM read_tx_projection
			WHERE ledger_id IN (SELECT ledger_id FROM ledger_members WHERE user_id = ?)`, userID); err != nil {
			return err
		}
		if out.BudgetTotal, err = count(`
			SELECT COUNT(*) FROM read_budget_projection
			WHERE ledger_id IN (SELECT ledger_id FROM ledger_members WHERE user_id = ?)`, userID); err != nil {
			return err
		}
		for _, item := range []struct {
			dest  *int
			table string
		}{
			{&out.AccountCount, "user_account_projection"},
			{&out.AccountTotal, "user_account_projection"},
			{&out.CategoryCount, "user_category_projection"},
			{&out.CategoryTotal, "user_category_projection"},
			{&out.TagCount, "user_tag_projection"},
			{&out.TagTotal, "user_tag_projection"},
		} {
			if *item.dest, err = count(
				`SELECT COUNT(DISTINCT sync_id) FROM `+item.table+` WHERE user_id = ?`, userID); err != nil {
				return err
			}
		}
		if out.AttachmentCount, err = count(`
			SELECT COUNT(*) FROM attachment_files
			WHERE ledger_id = ? AND attachment_kind = 'transaction'`, ledger.ID); err != nil {
			return err
		}
		if out.AttachmentTotal, err = count(`
			SELECT COUNT(*) FROM attachment_files
			WHERE ledger_id IN (SELECT ledger_id FROM ledger_members WHERE user_id = ?)
			  AND attachment_kind = 'transaction'`, userID); err != nil {
			return err
		}
		if out.CategoryAttachmentTotal, err = count(`
			SELECT COUNT(*) FROM attachment_files
			WHERE user_id = ? AND attachment_kind = 'category_icon'`, userID); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return LedgerStatsOut{}, err
	}
	return out, nil
}

func (s *Service) GetSummary(ctx context.Context, userID, ledgerExternalID string) (ReadSummaryOut, error) {
	if err := s.requireServerAggregation(); err != nil {
		return ReadSummaryOut{}, err
	}
	var out ReadSummaryOut
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := s.requireLedgerTx(ctx, tx, userID, ledgerExternalID)
		if err != nil {
			return err
		}
		totals, err := ledgerTotalsTx(ctx, tx, ledger.ID)
		if err != nil {
			return err
		}
		out = ReadSummaryOut{
			LedgerID:         ledger.ExternalID,
			TransactionCount: totals.TransactionCount,
			IncomeTotal:      totals.IncomeTotal,
			ExpenseTotal:     totals.ExpenseTotal,
			Balance:          totals.Balance,
			LatestHappenedAt: timePtrFormatted(totals.LatestHappenedAt),
		}
		return nil
	})
	if err != nil {
		return ReadSummaryOut{}, err
	}
	return out, nil
}

// ledgerTotalsTx 只读取原始交易投影行，所有统计公式统一落在 aggregate.SummarizeTransactions。
func ledgerTotalsTx(ctx context.Context, tx *sql.Tx, ledgerID string) (aggregate.LedgerTotals, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT tx_type, amount, native_amount, happened_at, exclude_from_stats
		FROM read_tx_projection WHERE ledger_id = ?`, ledgerID)
	if err != nil {
		return aggregate.LedgerTotals{}, fmt.Errorf("查询账本交易投影：%w", err)
	}
	defer rows.Close()
	transactions := make([]aggregate.Transaction, 0)
	for rows.Next() {
		var (
			txType           string
			amount           float64
			nativeAmount     sql.NullFloat64
			happenedAtRaw    string
			excludeFromStats int64
		)
		if err := rows.Scan(&txType, &amount, &nativeAmount, &happenedAtRaw, &excludeFromStats); err != nil {
			return aggregate.LedgerTotals{}, fmt.Errorf("扫描账本交易投影：%w", err)
		}
		happenedAt, err := parseStoredTime(happenedAtRaw)
		if err != nil {
			return aggregate.LedgerTotals{}, err
		}
		transactions = append(transactions, aggregate.Transaction{
			TxType:           txType,
			Amount:           amount,
			NativeAmount:     nullableFloat(nativeAmount),
			HappenedAt:       happenedAt,
			ExcludeFromStats: excludeFromStats != 0,
		})
	}
	if err := rows.Err(); err != nil {
		return aggregate.LedgerTotals{}, fmt.Errorf("读账本交易投影：%w", err)
	}
	// 出口舍入（上游 _projection_totals，issue #165）：内部聚合保留原始 float，
	// 仅在此输出边界按两位小数 HALF_UP 修整尾差并归一负零；账本列表/详情/汇总
	// 都经由本函数，规则一致。
	totals := aggregate.SummarizeTransactions(transactions)
	totals.IncomeTotal = roundCurrencyAmount(totals.IncomeTotal)
	totals.ExpenseTotal = roundCurrencyAmount(totals.ExpenseTotal)
	totals.Balance = roundCurrencyAmount(totals.Balance)
	return totals, nil
}

func likePattern(raw string) string {
	return "%" + raw + "%"
}

func (s *Service) ListTransactions(
	ctx context.Context, userID, ledgerExternalID string, filter LedgerTransactionFilter,
) ([]ReadTransactionOut, error) {
	limit, err := resolveLimit(filter.Limit, 20, 2000)
	if err != nil {
		return nil, err
	}
	if err := validateOffset(filter.Offset); err != nil {
		return nil, err
	}
	offset := filter.Offset
	out := make([]ReadTransactionOut, 0)
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := s.requireLedgerTx(ctx, tx, userID, ledgerExternalID)
		if err != nil {
			return err
		}
		owner, err := loadOwnerIdentityTx(ctx, tx, *ledger)
		if err != nil {
			return err
		}
		query := `SELECT ` + txProjectionColumns + ` FROM read_tx_projection WHERE ledger_id = ?`
		args := []any{ledger.ID}
		if filter.TxType != "" {
			query += ` AND tx_type = ?`
			args = append(args, filter.TxType)
		}
		if filter.StartAt != nil {
			query += ` AND happened_at >= ?`
			args = append(args, formatStoredTime(*filter.StartAt))
		}
		if filter.EndAt != nil {
			query += ` AND happened_at <= ?`
			args = append(args, formatStoredTime(*filter.EndAt))
		}
		if filter.Q != "" {
			pattern := likePattern(filter.Q)
			query += ` AND (
				LOWER(COALESCE(note, '')) LIKE LOWER(?) OR
				LOWER(COALESCE(category_name, '')) LIKE LOWER(?) OR
				LOWER(COALESCE(account_name, '')) LIKE LOWER(?) OR
				LOWER(COALESCE(from_account_name, '')) LIKE LOWER(?) OR
				LOWER(COALESCE(to_account_name, '')) LIKE LOWER(?) OR
				LOWER(COALESCE(tags_csv, '')) LIKE LOWER(?)
			)`
			for range 6 {
				args = append(args, pattern)
			}
		}
		query += ` ORDER BY happened_at DESC, tx_index DESC LIMIT ? OFFSET ?`
		args = append(args, limit, offset)
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return fmt.Errorf("查询账本交易：%w", err)
		}
		var projected []txProjectionRow
		for rows.Next() {
			row, err := scanTxProjectionRow(rows)
			if err != nil {
				_ = rows.Close()
				return fmt.Errorf("扫描账本交易：%w", err)
			}
			projected = append(projected, row)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("读账本交易：%w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("关闭交易游标：%w", err)
		}
		for _, row := range projected {
			dto := txProjectionToDTO(row, ledger.SourceChangeID, ledger.ExternalID, ledger.Name)
			applyOwnerIdentity(&dto, owner)
			out = append(out, dto)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// formatStoredTime 把查询边界转成与投影列一致的 UTC 落盘文本。
func formatStoredTime(t time.Time) string {
	return storeFormatTime(t.UTC())
}

func storeFormatTime(t time.Time) string {
	return t.UTC().Format("2006-01-02 15:04:05.000000")
}

func (s *Service) ListAccounts(ctx context.Context, userID, ledgerExternalID string) ([]ReadAccountOut, error) {
	out := make([]ReadAccountOut, 0)
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := s.requireLedgerTx(ctx, tx, userID, ledgerExternalID)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT sync_id, name, account_type, currency, initial_balance, note,
				credit_limit, billing_day, payment_due_day, billing_day_rule, bank_name, card_last_four, hidden,
				exclude_from_total
			FROM user_account_projection
			WHERE user_id = ?
			ORDER BY sync_id ASC`, userID)
		if err != nil {
			return fmt.Errorf("查询账户：%w", err)
		}
		records, err := func() ([]ReadAccountOut, error) {
			defer rows.Close()
			list := make([]ReadAccountOut, 0)
			for rows.Next() {
				var (
					syncID, name                          sql.NullString
					accountType, currency, note, bankName sql.NullString
					cardLastFour                          sql.NullString
					billingDayRule                        sql.NullString
					initialBalance, creditLimit           sql.NullFloat64
					billingDay, paymentDueDay             sql.NullInt64
					hidden, excludeFromTotal              int64
				)
				if err := rows.Scan(&syncID, &name, &accountType, &currency, &initialBalance,
					&note, &creditLimit, &billingDay, &paymentDueDay, &billingDayRule, &bankName, &cardLastFour, &hidden,
					&excludeFromTotal); err != nil {
					return nil, fmt.Errorf("扫描账户：%w", err)
				}
				accountTypeText := ""
				if accountType.Valid {
					accountTypeText = accountType.String
				}
				currencyText := ""
				if currency.Valid {
					currencyText = currency.String
				}
				initial := 0.0
				if initialBalance.Valid {
					initial = initialBalance.Float64
				}
				ledgerID := ledger.ExternalID
				ledgerName := ledger.Name
				list = append(list, ReadAccountOut{
					ID:               syncID.String,
					Name:             name.String,
					AccountType:      &accountTypeText,
					Currency:         &currencyText,
					InitialBalance:   &initial,
					LastChangeID:     ledger.SourceChangeID,
					LedgerID:         &ledgerID,
					LedgerName:       &ledgerName,
					Note:             nullableString(note),
					CreditLimit:      nullableFloat(creditLimit),
					BillingDay:       nullableInt(billingDay),
					PaymentDueDay:    nullableInt(paymentDueDay),
					BillingDayRule:   nullableString(billingDayRule),
					BankName:         nullableString(bankName),
					CardLastFour:     nullableString(cardLastFour),
					Hidden:           hidden != 0,
					ExcludeFromTotal: excludeFromTotal != 0,
				})
			}
			if err := rows.Err(); err != nil {
				return nil, fmt.Errorf("读账户：%w", err)
			}
			return list, nil
		}()
		if err != nil {
			return err
		}
		sort.SliceStable(records, func(i, j int) bool {
			return strings.ToLower(records[i].Name) < strings.ToLower(records[j].Name)
		})
		out = records
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) ListCategories(ctx context.Context, userID, ledgerExternalID string) ([]ReadCategoryOut, error) {
	out := make([]ReadCategoryOut, 0)
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := s.requireLedgerTx(ctx, tx, userID, ledgerExternalID)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT sync_id, name, kind, level, sort_order, icon, icon_type,
				custom_icon_path, icon_cloud_file_id, icon_cloud_sha256, parent_name, parent_sync_id
			FROM user_category_projection
			WHERE user_id = ?
			ORDER BY sync_id ASC`, userID)
		if err != nil {
			return fmt.Errorf("查询分类：%w", err)
		}
		records, err := func() ([]ReadCategoryOut, error) {
			defer rows.Close()
			list := make([]ReadCategoryOut, 0)
			for rows.Next() {
				var (
					syncID, name, kind, icon, iconType, customPath, iconFileID, iconSHA sql.NullString
					parentName, parentSyncID                                            sql.NullString
					level, sortOrder                                                    sql.NullInt64
				)
				if err := rows.Scan(&syncID, &name, &kind, &level, &sortOrder, &icon, &iconType,
					&customPath, &iconFileID, &iconSHA, &parentName, &parentSyncID); err != nil {
					return nil, fmt.Errorf("扫描分类：%w", err)
				}
				levelValue, sortValue := 0, 0
				if level.Valid {
					levelValue = int(level.Int64)
				}
				if sortOrder.Valid {
					sortValue = int(sortOrder.Int64)
				}
				kindText := ""
				if kind.Valid {
					kindText = kind.String
				}
				if kindText != "" {
					kindText = normalizeCategoryKind(kindText)
				}
				ledgerID := ledger.ExternalID
				ledgerName := ledger.Name
				list = append(list, ReadCategoryOut{
					ID:              syncID.String,
					Name:            name.String,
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
					LastChangeID:    ledger.SourceChangeID,
					LedgerID:        &ledgerID,
					LedgerName:      &ledgerName,
				})
			}
			if err := rows.Err(); err != nil {
				return nil, fmt.Errorf("读分类：%w", err)
			}
			return list, nil
		}()
		if err != nil {
			return err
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
		out = records
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) ListTags(ctx context.Context, userID, ledgerExternalID string) ([]ReadTagOut, error) {
	out := make([]ReadTagOut, 0)
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := s.requireLedgerTx(ctx, tx, userID, ledgerExternalID)
		if err != nil {
			return err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT sync_id, name, color FROM user_tag_projection
			WHERE user_id = ? ORDER BY sync_id ASC`, userID)
		if err != nil {
			return fmt.Errorf("查询标签：%w", err)
		}
		records, err := func() ([]ReadTagOut, error) {
			defer rows.Close()
			list := make([]ReadTagOut, 0)
			for rows.Next() {
				var syncID, name, color sql.NullString
				if err := rows.Scan(&syncID, &name, &color); err != nil {
					return nil, fmt.Errorf("扫描标签：%w", err)
				}
				ledgerID := ledger.ExternalID
				ledgerName := ledger.Name
				list = append(list, ReadTagOut{
					ID:           syncID.String,
					Name:         name.String,
					Color:        nullableString(color),
					LastChangeID: ledger.SourceChangeID,
					LedgerID:     &ledgerID,
					LedgerName:   &ledgerName,
				})
			}
			if err := rows.Err(); err != nil {
				return nil, fmt.Errorf("读标签：%w", err)
			}
			return list, nil
		}()
		if err != nil {
			return err
		}
		sort.SliceStable(records, func(i, j int) bool {
			return strings.ToLower(records[i].Name) < strings.ToLower(records[j].Name)
		})
		out = records
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func loadRawBudgetsTx(ctx context.Context, tx *sql.Tx, ledgerID string) ([]aggregate.Budget, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT sync_id, budget_type, category_sync_id, amount, period, start_day, enabled
		FROM read_budget_projection WHERE ledger_id = ?`, ledgerID)
	if err != nil {
		return nil, fmt.Errorf("查询预算：%w", err)
	}
	defer rows.Close()
	out := make([]aggregate.Budget, 0)
	for rows.Next() {
		var (
			syncID, btype, catID, period sql.NullString
			amount                       sql.NullFloat64
			startDay, enabled            sql.NullInt64
		)
		if err := rows.Scan(&syncID, &btype, &catID, &amount, &period, &startDay, &enabled); err != nil {
			return nil, fmt.Errorf("扫描预算：%w", err)
		}
		out = append(out, aggregate.Budget{
			SyncID:         syncID.String,
			Type:           btype.String,
			CategorySyncID: catID.String,
			Amount:         amount.Float64,
			Period:         period.String,
			StartDay:       int(startDay.Int64),
			Enabled:        enabled.Int64 != 0,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("读预算：%w", err)
	}
	return out, nil
}

func (s *Service) ListBudgets(ctx context.Context, userID, ledgerExternalID string) ([]ReadBudgetOut, error) {
	out := make([]ReadBudgetOut, 0)
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := s.requireLedgerTx(ctx, tx, userID, ledgerExternalID)
		if err != nil {
			return err
		}
		categoryNames := make(map[string]string)
		catRows, err := tx.QueryContext(ctx, `
			SELECT sync_id, name FROM user_category_projection
			WHERE user_id = ? ORDER BY sync_id ASC`, userID)
		if err != nil {
			return fmt.Errorf("查询预算分类名：%w", err)
		}
		for catRows.Next() {
			var syncID, name sql.NullString
			if err := catRows.Scan(&syncID, &name); err != nil {
				_ = catRows.Close()
				return fmt.Errorf("扫描预算分类名：%w", err)
			}
			if _, exists := categoryNames[syncID.String]; !exists {
				categoryNames[syncID.String] = strings.TrimSpace(name.String)
			}
		}
		if err := catRows.Err(); err != nil {
			_ = catRows.Close()
			return fmt.Errorf("读预算分类名：%w", err)
		}
		if err := catRows.Close(); err != nil {
			return fmt.Errorf("关闭预算分类名游标：%w", err)
		}
		rawBudgets, err := loadRawBudgetsTx(ctx, tx, ledger.ID)
		if err != nil {
			return err
		}
		for _, budget := range aggregate.DedupeBudgets(rawBudgets) {
			var categoryID, categoryName *string
			if budget.CategorySyncID != "" {
				categoryID = new(budget.CategorySyncID)
				if name, ok := categoryNames[budget.CategorySyncID]; ok {
					categoryName = new(name)
				}
			}
			period := budget.Period
			if period == "" {
				period = "monthly"
			}
			startDay := budget.StartDay
			if startDay == 0 {
				startDay = 1
			}
			ledgerID := ledger.ExternalID
			ledgerName := ledger.Name
			out = append(out, ReadBudgetOut{
				ID:           budget.SyncID,
				Type:         budget.Type,
				CategoryID:   categoryID,
				CategoryName: categoryName,
				Amount:       budget.Amount,
				Period:       period,
				StartDay:     startDay,
				Enabled:      budget.Enabled,
				LastChangeID: ledger.SourceChangeID,
				LedgerID:     &ledgerID,
				LedgerName:   &ledgerName,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) GetBudgetUsage(ctx context.Context, userID, ledgerExternalID string) (ReadBudgetUsageOut, error) {
	if err := s.requireServerAggregation(); err != nil {
		return ReadBudgetUsageOut{}, err
	}
	var out ReadBudgetUsageOut
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		ledger, err := s.requireLedgerTx(ctx, tx, userID, ledgerExternalID)
		if err != nil {
			return err
		}
		rawBudgets, err := loadRawBudgetsTx(ctx, tx, ledger.ID)
		if err != nil {
			return err
		}
		catRows, err := tx.QueryContext(ctx, `
			SELECT sync_id, parent_sync_id FROM user_category_projection
			WHERE user_id = ?`, ledger.UserID)
		if err != nil {
			return fmt.Errorf("查询预算子分类：%w", err)
		}
		categories := make([]aggregate.Category, 0)
		for catRows.Next() {
			var syncID, parentSyncID sql.NullString
			if err := catRows.Scan(&syncID, &parentSyncID); err != nil {
				_ = catRows.Close()
				return fmt.Errorf("扫描预算子分类：%w", err)
			}
			categories = append(categories, aggregate.Category{
				SyncID: syncID.String, ParentSyncID: parentSyncID.String,
			})
		}
		if err := catRows.Err(); err != nil {
			_ = catRows.Close()
			return fmt.Errorf("读预算子分类：%w", err)
		}
		if err := catRows.Close(); err != nil {
			return fmt.Errorf("关闭分类游标：%w", err)
		}
		now := s.now()
		start, end := aggregate.CurrentPeriodRange(ledger.MonthStartDay, now)
		txRows, err := tx.QueryContext(ctx, `
			SELECT tx_type, amount, native_amount, happened_at, category_sync_id, exclude_from_budget
			FROM read_tx_projection
			WHERE ledger_id = ? AND tx_type = 'expense'
			  AND happened_at >= ? AND happened_at < ?`, ledger.ID, formatStoredTime(start), formatStoredTime(end))
		if err != nil {
			return fmt.Errorf("查询预算周期交易：%w", err)
		}
		transactions := make([]aggregate.Transaction, 0)
		for txRows.Next() {
			var (
				txType            string
				amount            float64
				nativeAmount      sql.NullFloat64
				happenedAt        string
				categoryID        sql.NullString
				excludeFromBudget int64
			)
			if err := txRows.Scan(&txType, &amount, &nativeAmount, &happenedAt, &categoryID, &excludeFromBudget); err != nil {
				_ = txRows.Close()
				return fmt.Errorf("扫描预算周期交易：%w", err)
			}
			parsed, err := parseStoredTime(happenedAt)
			if err != nil {
				_ = txRows.Close()
				return err
			}
			transactions = append(transactions, aggregate.Transaction{
				TxType:            txType,
				Amount:            amount,
				NativeAmount:      nullableFloat(nativeAmount),
				HappenedAt:        parsed,
				CategorySyncID:    categoryID.String,
				ExcludeFromBudget: excludeFromBudget != 0,
			})
		}
		if err := txRows.Err(); err != nil {
			_ = txRows.Close()
			return fmt.Errorf("读预算周期交易：%w", err)
		}
		if err := txRows.Close(); err != nil {
			return fmt.Errorf("关闭预算交易游标：%w", err)
		}
		items := aggregate.BuildBudgetUsage(aggregate.BudgetUsageInput{
			Budgets:       rawBudgets,
			Categories:    categories,
			Transactions:  transactions,
			MonthStartDay: ledger.MonthStartDay,
			Now:           now,
		})
		// 出口舍入（上游 list_budgets_usage.used，issue #165）：SQL 聚合/浮点累加的
		// 分以下尾差按账本币种两位小数修整后返回；内部 BuildBudgetUsage 不改。
		for i := range items {
			items[i].Used = roundCurrencyAmount(items[i].Used)
		}
		out = ReadBudgetUsageOut{Items: items}
		return nil
	})
	if err != nil {
		return ReadBudgetUsageOut{}, err
	}
	if out.Items == nil {
		out.Items = []ReadBudgetUsageItemOut{}
	}
	return out, nil
}

func (s *Service) ListExchangeRateOverrides(ctx context.Context, userID string) ([]ExchangeRateOverrideOut, error) {
	out := make([]ExchangeRateOverrideOut, 0)
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx, `
			SELECT sync_id, base_currency, quote_currency, rate, updated_at
			FROM user_exchange_rate_projection
			WHERE user_id = ?
			ORDER BY quote_currency ASC, sync_id ASC`, userID)
		if err != nil {
			return fmt.Errorf("查询汇率覆盖：%w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var syncID, base, quote, rate string
			var updatedAt sql.NullString
			if err := rows.Scan(&syncID, &base, &quote, &rate, &updatedAt); err != nil {
				return fmt.Errorf("扫描汇率覆盖：%w", err)
			}
			updated := ""
			if updatedAt.Valid && updatedAt.String != "" {
				parsed, err := parseStoredTime(updatedAt.String)
				if err != nil {
					return err
				}
				updated = formatTime(parsed)
			}
			out = append(out, ExchangeRateOverrideOut{
				SyncID: syncID, BaseCurrency: base, QuoteCurrency: quote,
				Rate: rate, UpdatedAt: updated,
			})
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("读汇率覆盖：%w", err)
		}
		return nil
	})
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}
