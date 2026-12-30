package importdata

import "github.com/fishdivinity/beehive/internal/httpx"

// 导入域业务错误码（顶层 error_code；信封与状态码由路由层用 APIError 输出）。
const (
	CodeEmptyFile          = "IMPORT_EMPTY_FILE"
	CodeFileTooLarge       = "IMPORT_FILE_TOO_LARGE"
	CodePayloadTooLarge    = "IMPORT_PAYLOAD_TOO_LARGE"
	CodeParseLimitExceeded = "IMPORT_PARSE_LIMIT_EXCEEDED"
	CodeXLSXParseFailed    = "IMPORT_XLSX_PARSE_FAILED"
	CodeDecodeFailed       = "IMPORT_DECODE_FAILED"
	CodeNoRows             = "IMPORT_NO_ROWS"
	CodeTooManyRows        = "IMPORT_TOO_MANY_ROWS"
	CodeLedgerNotFound     = "IMPORT_LEDGER_NOT_FOUND"
	CodeTokenExpired       = "IMPORT_TOKEN_EXPIRED"
	CodeNoTargetLedger     = "IMPORT_NO_TARGET_LEDGER"

	CodeParseMappingIncomplete = "PARSE_MAPPING_INCOMPLETE"
	CodeParseMissingRequired   = "PARSE_MISSING_REQUIRED"
	CodeParseInvalidField      = "PARSE_INVALID_FIELD"
	CodeWriteAccountFailed     = "WRITE_ACCOUNT_FAILED"
	CodeWriteCategoryFailed    = "WRITE_CATEGORY_FAILED"
	CodeWriteTagFailed         = "WRITE_TAG_FAILED"
	CodeWriteTxFailed          = "WRITE_TX_FAILED"
	CodeWriteUnknown           = "WRITE_UNKNOWN"
)

// APIError 构造上游 HTTPException(detail={"error_code": ...}) 等价错误：
// 无 message → 信封 message "Request failed"，其余键（error_code/limit_*）平铺顶层。
func APIError(status int, errorCode string, extras ...any) *httpx.APIError {
	e := &httpx.APIError{Status: status}
	e = e.WithExtra("error_code", errorCode)
	for i := 0; i+1 < len(extras); i += 2 {
		if key, ok := extras[i].(string); ok {
			e = e.WithExtra(key, extras[i+1])
		}
	}
	return e
}

// ErrUploadEmptyFile 等常用响应（路由层可复用，也可自行构造）。
func ErrUploadEmptyFile() *httpx.APIError {
	return APIError(400, CodeEmptyFile)
}

// ErrUploadFileTooLarge 返回文件超过上传上限的错误响应。
func ErrUploadFileTooLarge() *httpx.APIError {
	return APIError(413, CodeFileTooLarge, "limit_bytes", MaxFileBytes)
}

// ErrUploadPayloadTooLarge 表示解析后的导入数据超出 token 缓存预算，limit 为对应字节上限。
func ErrUploadPayloadTooLarge(limit int64) *httpx.APIError {
	return APIError(413, CodePayloadTooLarge, "limit_bytes", limit)
}

// ErrUploadParseLimitExceeded 表示 CSV 解析的列/单元格/字段/单行资源上限被超过。
func ErrUploadParseLimitExceeded(kind string, limit int) *httpx.APIError {
	return APIError(413, CodeParseLimitExceeded, "limit_kind", kind, "limit", limit)
}

// ErrUploadDecodeFailed 返回上传内容无法解码的错误响应。
func ErrUploadDecodeFailed() *httpx.APIError {
	return APIError(400, CodeDecodeFailed)
}

// ErrUploadNoRows 返回文件没有可导入行的错误响应。
func ErrUploadNoRows() *httpx.APIError {
	return APIError(400, CodeNoRows)
}

// ErrUploadTooManyRows 返回导入行数超过上限的错误响应。
func ErrUploadTooManyRows() *httpx.APIError {
	return APIError(413, CodeTooManyRows, "limit_rows", MaxRowCount)
}

// ErrImportLedgerNotFound 返回目标账本不存在的错误响应。
func ErrImportLedgerNotFound() *httpx.APIError {
	return APIError(404, CodeLedgerNotFound)
}

// ErrImportTokenExpired 返回导入令牌已过期的错误响应。
func ErrImportTokenExpired() *httpx.APIError {
	return APIError(410, CodeTokenExpired)
}

// ErrImportNoTargetLedger 返回未指定目标账本的错误响应。
func ErrImportNoTargetLedger() *httpx.APIError {
	return APIError(400, CodeNoTargetLedger)
}
