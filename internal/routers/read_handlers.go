package routers

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"regexp"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/rates"
	"github.com/fishdivinity/beehive/internal/read"
)

var exchangeRateBasePattern = regexp.MustCompile(`^[A-Za-z]{3,8}$`)

func (r *Read) listLedgers(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	out, err := r.svc.ListLedgers(c.Context(), userID)
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) getLedger(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	out, err := r.svc.GetLedger(c.Context(), userID, c.Params("ledger_external_id"))
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) getLedgerStats(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	out, err := r.svc.GetLedgerStats(c.Context(), userID, c.Params("ledger_external_id"))
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) listTransactions(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	filter := read.LedgerTransactionFilter{
		TxType: readQueryString(c, "tx_type"),
		Q:      readQueryString(c, "q"),
	}
	var apiErr *httpx.APIError
	if filter.StartAt, apiErr = readQueryDateTime(c, "start_at"); apiErr != nil {
		return apiErr
	}
	if filter.EndAt, apiErr = readQueryDateTime(c, "end_at"); apiErr != nil {
		return apiErr
	}
	if filter.Limit, apiErr = readQueryLimit(c); apiErr != nil {
		return apiErr
	}
	if filter.Offset, apiErr = readQueryOffset(c); apiErr != nil {
		return apiErr
	}
	out, err := r.svc.ListTransactions(c.Context(), userID, c.Params("ledger_external_id"), filter)
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) listAccounts(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	out, err := r.svc.ListAccounts(c.Context(), userID, c.Params("ledger_external_id"))
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) listCategories(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	out, err := r.svc.ListCategories(c.Context(), userID, c.Params("ledger_external_id"))
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) listTags(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	out, err := r.svc.ListTags(c.Context(), userID, c.Params("ledger_external_id"))
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) listBudgets(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	out, err := r.svc.ListBudgets(c.Context(), userID, c.Params("ledger_external_id"))
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) getBudgetUsage(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	out, err := r.svc.GetBudgetUsage(c.Context(), userID, c.Params("ledger_external_id"))
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) getSummary(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	if !readQueryHas(c, "ledger_id") {
		return readQueryValidationError("ledger_id", "Field required")
	}
	ledgerID := readQueryString(c, "ledger_id")
	if ledgerID == "" {
		return readQueryValidationError("ledger_id", "String should have at least 1 character")
	}
	out, err := r.svc.GetSummary(c.Context(), userID, ledgerID)
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func readListFilter(c fiber.Ctx) (read.WorkspaceListFilter, *httpx.APIError) {
	filter := read.WorkspaceListFilter{
		LedgerID: readQueryString(c, "ledger_id"),
		UserID:   readQueryString(c, "user_id"),
		Q:        readQueryString(c, "q"),
	}
	var apiErr *httpx.APIError
	if filter.Limit, apiErr = readQueryLimit(c); apiErr != nil {
		return filter, apiErr
	}
	if filter.Offset, apiErr = readQueryOffset(c); apiErr != nil {
		return filter, apiErr
	}
	return filter, nil
}

func (r *Read) workspaceTransactions(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	filter, apiErr := readQueryWorkspaceTransactionFilter(c)
	if apiErr != nil {
		return apiErr
	}
	out, err := r.svc.WorkspaceTransactions(c.Context(), userID, filter)
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) workspaceTransactionsCSV(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	filter, apiErr := readQueryWorkspaceTransactionFilter(c)
	if apiErr != nil {
		return apiErr
	}
	if filter.Limit != nil && (*filter.Limit < 1 || *filter.Limit > 2000) {
		return readQueryValidationError("limit", "Input should be within range")
	}
	if filter.Offset < 0 {
		return readQueryValidationError("offset", "Input should be greater than or equal to 0")
	}
	filter.TXIDs = readQueryStringList(c, "tx_ids")
	tzOffset, apiErr := readQueryTZOffset(c)
	if apiErr != nil {
		return apiErr
	}
	options := read.CSVOptions{
		Lang:            readQueryString(c, "lang"),
		TZOffsetMinutes: tzOffset,
		DateFromRaw:     readQueryString(c, "date_from"),
		DateToRaw:       readQueryString(c, "date_to"),
	}
	export, err := r.svc.PrepareWorkspaceCSV(c.Context(), userID, filter, options)
	if err != nil {
		return r.readError(err)
	}
	meta := export.Meta()
	c.Set("Content-Type", meta.ContentType)
	c.Set("Content-Disposition", meta.ContentDisposition)
	c.Set("Cache-Control", meta.CacheControl)
	c.Status(http.StatusOK)
	writeCtx := context.WithoutCancel(c.Context())
	if err := c.SendStreamWriter(func(w *bufio.Writer) {
		if err := export.WriteTo(writeCtx, w); err != nil {
			r.logger.Error("CSV 流式写出失败", "error", err)
		}
		if err := w.Flush(); err != nil {
			r.logger.Error("CSV 刷出失败", "error", err)
		}
	}); err != nil {
		return r.readError(err)
	}
	return nil
}

func (r *Read) workspaceAccounts(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	filter, apiErr := readListFilter(c)
	if apiErr != nil {
		return apiErr
	}
	out, err := r.svc.WorkspaceAccounts(c.Context(), userID, filter)
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) workspaceCategories(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	filter, apiErr := readListFilter(c)
	if apiErr != nil {
		return apiErr
	}
	out, err := r.svc.WorkspaceCategories(c.Context(), userID, filter)
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) workspaceTags(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	filter, apiErr := readListFilter(c)
	if apiErr != nil {
		return apiErr
	}
	out, err := r.svc.WorkspaceTags(c.Context(), userID, filter)
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) workspaceLedgerCounts(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	out, err := r.svc.WorkspaceLedgerCounts(c.Context(), userID, read.LedgerCountsFilter{
		LedgerID: readQueryString(c, "ledger_id"),
		UserID:   readQueryString(c, "user_id"),
	})
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) workspaceAnalytics(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	scope := "month"
	if readQueryHas(c, "scope") {
		scope = readQueryString(c, "scope")
		if scope == "" {
			return readQueryValidationError("scope", "Input should be 'month', 'year' or 'all'")
		}
	}
	metric := "expense"
	if readQueryHas(c, "metric") {
		metric = readQueryString(c, "metric")
		if metric == "" {
			return readQueryValidationError("metric", "Input should be 'expense', 'income' or 'balance'")
		}
	}
	tzOffset, apiErr := readQueryTZOffset(c)
	if apiErr != nil {
		return apiErr
	}
	naturalMonth, apiErr := readQueryBool(c, "natural_month")
	if apiErr != nil {
		return apiErr
	}
	out, err := r.svc.WorkspaceAnalytics(c.Context(), userID, read.AnalyticsFilter{
		Scope:           scope,
		Metric:          metric,
		Period:          readQueryString(c, "period"),
		LedgerID:        readQueryString(c, "ledger_id"),
		UserID:          readQueryString(c, "user_id"),
		TZOffsetMinutes: tzOffset,
		NaturalMonth:    naturalMonth,
	})
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) workspaceNetWorthHistory(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	tzOffset, apiErr := readQueryTZOffset(c)
	if apiErr != nil {
		return apiErr
	}
	out, err := r.svc.NetWorthHistory(c.Context(), userID, read.NetWorthFilter{
		LedgerID:        readQueryString(c, "ledger_id"),
		UserID:          readQueryString(c, "user_id"),
		TZOffsetMinutes: tzOffset,
	})
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) exchangeRateOverrides(c fiber.Ctx) error {
	userID, err := r.currentUserID(c)
	if err != nil {
		return err
	}
	out, err := r.svc.ListExchangeRateOverrides(c.Context(), userID)
	if err != nil {
		return r.readError(err)
	}
	return httpx.JSON(c, http.StatusOK, out)
}

func (r *Read) exchangeRatesHandler(c fiber.Ctx) error {
	if _, err := r.currentUserID(c); err != nil {
		return err
	}
	if !readQueryHas(c, "base") {
		return readQueryValidationError("base", "Field required")
	}
	base := readQueryString(c, "base")
	if !exchangeRateBasePattern.MatchString(base) {
		return readQueryValidationError("base", "String should match pattern '^[A-Za-z]{3,8}$'")
	}
	if (r.auth.cfg != nil && !r.auth.cfg.ExchangeRateProxyEnabled) || r.exchangeRates == nil {
		return httpx.NewError(http.StatusNotFound, "exchange rate proxy disabled")
	}
	body, err := r.exchangeRates(c.Context(), base)
	if err != nil {
		if upstreamErr, ok := errors.AsType[*rates.UpstreamError](err); ok {
			return httpx.NewError(http.StatusServiceUnavailable, upstreamErr.Error())
		}
		var apiErr *httpx.APIError
		if errors.As(err, &apiErr) && (apiErr.Status == http.StatusNotFound || apiErr.Status == http.StatusServiceUnavailable) {
			return apiErr
		}
		r.logger.Error("汇率代理错误", "error", err)
		return httpx.NewError(http.StatusServiceUnavailable, "exchange rate proxy unavailable")
	}
	return httpx.JSON(c, http.StatusOK, body)
}
