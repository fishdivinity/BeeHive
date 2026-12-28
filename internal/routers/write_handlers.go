package routers

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/write"
)

var (
	writeOwnerRoles = []string{"owner"}
	writeTxRoles    = []string{"owner", "editor"}
)

func decodeWriteOrErr(c fiber.Ctx, fields []fieldSpec, mode string) (map[string]any, error) {
	dto, apiErr := decodeWriteDTO(c, fields, mode)
	if apiErr != nil {
		return nil, apiErr
	}
	return dto, nil
}

func (w *Write) scopeFor(c fiber.Ctx, ledgerID string, roles []string, dto map[string]any, fingerprint any) (write.Scope, error) {
	sc, err := w.baseScope(c, ledgerID, roles, dto, fingerprint)
	if err != nil {
		return write.Scope{}, err
	}
	return sc, nil
}

func (w *Write) createLedger(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, ledgerCreateFields(), "full")
	if err != nil {
		return err
	}
	sc, err := w.scopeFor(c, "", nil, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.CreateLedger(c.Context(), sc, dto)
	if err != nil {
		return w.writeError(err)
	}
	if !meta.IdempotencyReplayed {
		w.broadcastLedger(c, sc.UserID, meta.LedgerID, meta.NewChangeID, meta.ServerTimestamp)
	}
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) updateLedgerMeta(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, ledgerMetaFields(), "unset")
	if err != nil {
		return err
	}
	// 归一化先于可见性/幂等查找，指纹使用归一化后的 DTO（与上游一致）。
	if _, ok := dto["ledger_name"]; ok {
		name, nerr := write.NormalizeLedgerName(dto["ledger_name"])
		if nerr != nil {
			return w.writeError(nerr)
		}
		dto["ledger_name"] = name
	}
	if v, ok := dto["currency"]; ok {
		dto["currency"] = write.NormalizeLedgerCurrency(v)
	}
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.UpdateLedgerMeta(c.Context(), sc, dto)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "ledger", "upsert")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) deleteLedger(c fiber.Ctx) error {
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, nil, nil)
	if err != nil {
		return err
	}
	sc.BaseChangeID = 0
	sc.IdempotencyKey = ""
	formerMembers, _ := w.engine.LedgerMemberUserIDs(c.Context(), sc.UserID, sc.LedgerExternalID)
	meta, err := w.engine.DeleteLedger(c.Context(), sc)
	if err != nil {
		return w.writeError(err)
	}
	if !meta.IdempotencyReplayed {
		if w.hub != nil {
			_ = w.hub.BroadcastToUser(sc.UserID, map[string]any{
				"type":            "sync_change",
				"ledgerId":        meta.LedgerID,
				"serverCursor":    meta.NewChangeID,
				"serverTimestamp": meta.ServerTimestamp,
			})
			targets := map[string]bool{sc.UserID: true}
			for _, id := range formerMembers {
				targets[id] = true
			}
			for userID := range targets {
				_ = w.hub.BroadcastToUser(userID, map[string]any{
					"type":       "member_change",
					"ledgerId":   meta.LedgerID,
					"changeType": "removed",
					"userId":     userID,
					"reason":     "ledger_deleted",
				})
			}
		}
	}
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) createTransaction(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, txCreateFields(), "full")
	if err != nil {
		return err
	}
	sc, err := w.scopeFor(c, c.Params("id"), writeTxRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.CreateTransaction(c.Context(), sc, dto)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "transaction", "upsert")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) updateTransaction(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, txUpdateFields(), "unset")
	if err != nil {
		return err
	}
	txID := c.Params("tx_id")
	sc, err := w.scopeFor(c, c.Params("id"), writeTxRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.UpdateTransaction(c.Context(), sc, txID, dto)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "transaction", "upsert")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) deleteTransaction(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, txDeleteFields(), "full")
	if err != nil {
		return err
	}
	if v, ok := dto["expected_revision"]; ok && v == nil {
		delete(dto, "expected_revision")
	}
	txID := c.Params("tx_id")
	sc, err := w.scopeFor(c, c.Params("id"), writeTxRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.DeleteTransaction(c.Context(), sc, txID, dto)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "transaction", "delete")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) batchCreateTransactions(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, batchCreateFields(), "full")
	if err != nil {
		return err
	}
	sc, err := w.scopeFor(c, c.Params("id"), writeTxRoles, dto, dto)
	if err != nil {
		return err
	}
	res, err := w.engine.BatchCreateTransactions(c.Context(), sc, dto)
	if err != nil {
		return w.writeError(err)
	}
	if !res.IdempotencyReplayed {
		w.broadcastLedger(c, sc.UserID, res.LedgerID, res.NewChangeID, res.ServerTimestamp)
	}
	return httpx.JSON(c, http.StatusOK, res)
}

func (w *Write) batchDeleteTransactions(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, batchDeleteFields(), "full")
	if err != nil {
		return err
	}
	sc, err := w.scopeFor(c, c.Params("id"), writeTxRoles, dto, dto)
	if err != nil {
		return err
	}
	res, err := w.engine.BatchDeleteTransactions(c.Context(), sc, dto)
	if err != nil {
		return w.writeError(err)
	}
	if !res.IdempotencyReplayed && len(res.DeletedTxIDs) > 0 {
		w.broadcastLedger(c, sc.UserID, res.LedgerID, res.NewChangeID, res.ServerTimestamp)
	}
	return httpx.JSON(c, http.StatusOK, res)
}

func (w *Write) createAccount(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, accountCreateFields(), "full")
	if err != nil {
		return err
	}
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.CreateAccount(c.Context(), sc, dto)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "account", "upsert")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) updateAccount(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, accountUpdateFields(), "unset")
	if err != nil {
		return err
	}
	id := c.Params("account_id")
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.UpdateAccount(c.Context(), sc, id, dto)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "account", "upsert")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) deleteAccount(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, w.entityDeleteFields(), "full")
	if err != nil {
		return err
	}
	id := c.Params("account_id")
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.DeleteAccount(c.Context(), sc, id)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "account", "delete")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) createCategory(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, categoryCreateFields(), "full")
	if err != nil {
		return err
	}
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.CreateCategory(c.Context(), sc, dto)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "category", "upsert")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) updateCategory(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, categoryUpdateFields(), "unset")
	if err != nil {
		return err
	}
	id := c.Params("category_id")
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.UpdateCategory(c.Context(), sc, id, dto)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "category", "upsert")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) deleteCategory(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, w.entityDeleteFields(), "full")
	if err != nil {
		return err
	}
	id := c.Params("category_id")
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.DeleteCategory(c.Context(), sc, id)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "category", "delete")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) createTag(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, tagCreateFields(), "full")
	if err != nil {
		return err
	}
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.CreateTag(c.Context(), sc, dto)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "tag", "upsert")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) updateTag(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, tagUpdateFields(), "unset")
	if err != nil {
		return err
	}
	id := c.Params("tag_id")
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.UpdateTag(c.Context(), sc, id, dto)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "tag", "upsert")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) deleteTag(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, w.entityDeleteFields(), "full")
	if err != nil {
		return err
	}
	id := c.Params("tag_id")
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.DeleteTag(c.Context(), sc, id)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "tag", "delete")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) createBudget(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, budgetCreateFields(), "full")
	if err != nil {
		return err
	}
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.CreateBudget(c.Context(), sc, dto)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "budget", "upsert")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) updateBudget(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, budgetUpdateFields(), "unset")
	if err != nil {
		return err
	}
	id := c.Params("budget_id")
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.UpdateBudget(c.Context(), sc, id, dto)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "budget", "upsert")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) deleteBudget(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, w.entityDeleteFields(), "full")
	if err != nil {
		return err
	}
	id := c.Params("budget_id")
	sc, err := w.scopeFor(c, c.Params("id"), writeOwnerRoles, dto, dto)
	if err != nil {
		return err
	}
	meta, err := w.engine.DeleteBudget(c.Context(), sc, id)
	if err != nil {
		return w.writeError(err)
	}
	w.afterCommit(c, sc, meta, "budget", "delete")
	return httpx.JSON(c, http.StatusOK, meta)
}

func (w *Write) putExchangeRateOverride(c fiber.Ctx) error {
	dto, err := decodeWriteOrErr(c, exchangeOverridePutFields(), "full")
	if err != nil {
		return err
	}
	base := dto["base_currency"].(string)
	quote := dto["quote_currency"].(string)
	rate := dto["rate"].(string)
	if strings.EqualFold(base, quote) {
		return httpx.NewError(http.StatusUnprocessableEntity, "base and quote must differ")
	}
	rateVal, parseErr := strconv.ParseFloat(strings.TrimSpace(rate), 64)
	if parseErr != nil {
		return httpx.NewError(http.StatusUnprocessableEntity, "rate must be a number")
	}
	if !(rateVal > 0.000001 && rateVal < 1e9) {
		return httpx.NewError(http.StatusUnprocessableEntity, "rate out of range")
	}
	sc, err := w.scopeFor(c, "", nil, nil, nil)
	if err != nil {
		return err
	}
	out, err := w.engine.PutExchangeRateOverride(c.Context(), sc, base, quote, rate)
	if err != nil {
		return w.writeError(err)
	}
	w.broadcastUserGlobal(c, sc.UserID, out.Cursor, httpx.FormatTime(w.auth.now()))
	return httpx.JSON(c, http.StatusOK, out)
}

func (w *Write) deleteExchangeRateOverride(c fiber.Ctx) error {
	if !readQueryHas(c, "base_currency") {
		return readQueryValidationError("base_currency", "Field required")
	}
	if !readQueryHas(c, "quote_currency") {
		return readQueryValidationError("quote_currency", "Field required")
	}
	base := readQueryString(c, "base_currency")
	quote := readQueryString(c, "quote_currency")
	sc, err := w.scopeFor(c, "", nil, nil, nil)
	if err != nil {
		return err
	}
	out, err := w.engine.DeleteExchangeRateOverride(c.Context(), sc, base, quote)
	if err != nil {
		return w.writeError(err)
	}
	w.broadcastUserGlobal(c, sc.UserID, out.Cursor, httpx.FormatTime(w.auth.now()))
	return httpx.JSON(c, http.StatusOK, out)
}
