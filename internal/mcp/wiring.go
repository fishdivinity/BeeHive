package mcp

// RegisterDefaultHandlers 把全部 55 个 tool 接到真实业务 handler。
// 生产装配（routers.Build / 集成测试 harness）必须调用；New 本身不自动注入，
// 以便协议层单测仍能验证“未接线 tool”的错误路径。
func (s *Service) RegisterDefaultHandlers() error {
	handlers := map[string]ToolHandler{
		// 基础读 11
		"list_ledgers":          s.toolListLedgers,
		"get_active_ledger":     s.toolGetActiveLedger,
		"list_transactions":     s.toolListTransactions,
		"get_transaction":       s.toolGetTransaction,
		"list_categories":       s.toolListCategories,
		"list_accounts":         s.toolListAccounts,
		"list_tags":             s.toolListTags,
		"list_budgets":          s.toolListBudgets,
		"get_ledger_stats":      s.toolGetLedgerStats,
		"get_analytics_summary": s.toolGetAnalyticsSummary,
		"search":                s.toolSearch,
		// 基础写 8
		"upload_attachment":          s.toolUploadAttachment,
		"create_transaction":         s.toolCreateTransaction,
		"create_transactions":        s.toolCreateTransactions,
		"update_transaction":         s.toolUpdateTransaction,
		"delete_transaction":         s.toolDeleteTransaction,
		"create_category":            s.toolCreateCategory,
		"update_budget":              s.toolUpdateBudget,
		"parse_and_create_from_text": s.toolParseAndCreateFromText,
		// capability 读 7
		"get_bookkeeping_context": s.toolGetBookkeepingContext,
		"get_operation":           s.toolGetOperation,
		"list_operations":         s.toolListOperations,
		"list_changes":            s.toolListChanges,
		"get_account_balances":    s.toolGetAccountBalances,
		"get_net_worth_history":   s.toolGetNetWorthHistory,
		"list_ledger_members":     s.toolListLedgerMembers,
		// capability 写 6
		"manage_account":  s.toolManageAccount,
		"manage_category": s.toolManageCategory,
		"manage_tag":      s.toolManageTag,
		"manage_budget":   s.toolManageBudget,
		"manage_ledger":   s.toolManageLedger,
		"retry_operation": s.toolRetryOperation,
		// 分析 1
		"analyze_transactions": s.toolAnalyzeTransactions,
		// 文件读 3
		"read_attachment":     s.toolReadAttachment,
		"list_attachments":    s.toolListAttachments,
		"export_transactions": s.toolExportTransactions,
		// 文件写 3
		"parse_receipt":             s.toolParseReceipt,
		"preview_text_transactions": s.toolPreviewTextTransactions,
		"preview_import_file":       s.toolPreviewImportFile,
		// 规则写 6
		"save_review_item":               s.toolSaveReviewItem,
		"save_classification_rule":       s.toolSaveClassificationRule,
		"apply_classification_rule":      s.toolApplyClassificationRule,
		"execute_classification_preview": s.toolExecuteClassificationPreview,
		"manage_recurring_rule":          s.toolManageRecurringRule,
		"run_due_recurring_rules":        s.toolRunDueRecurringRules,
		// 工作流读 4
		"list_workflow_records":    s.toolListWorkflowRecords,
		"get_workflow_record":      s.toolGetWorkflowRecord,
		"list_transaction_sources": s.toolListTransactionSources,
		"reconcile_account":        s.toolReconcileAccount,
		// 工作流写 6
		"link_transaction_source":        s.toolLinkTransactionSource,
		"unlink_transaction_source":      s.toolUnlinkTransactionSource,
		"preview_import":                 s.toolPreviewImport,
		"execute_import_plan":            s.toolExecuteImportPlan,
		"undo_import_plan":               s.toolUndoImportPlan,
		"save_reconciliation_checkpoint": s.toolSaveReconciliationCheckpoint,
	}
	for name, handler := range handlers {
		if err := s.SetHandler(name, handler); err != nil {
			return err
		}
	}
	return nil
}

// WiredTools 返回已注入业务 handler 的 tool 名集合（测试/诊断用）。
func (s *Service) WiredTools() map[string]bool {
	out := make(map[string]bool, len(s.handlers))
	for name := range s.handlers {
		out[name] = true
	}
	return out
}
