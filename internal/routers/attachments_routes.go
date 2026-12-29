package routers

import (
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/attach"
	"github.com/fishdivinity/beehive/internal/config"
	"github.com/fishdivinity/beehive/internal/contract"
	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/loggingring"
)

// Attachments 是附件端点的运行时。
type Attachments struct {
	auth        *Auth
	hub         *WSHub
	svc         *attach.Service
	logger      *slog.Logger
	uploadScope contract.ScopeExpr
	readScope   contract.ScopeExpr
}

// AttachmentsOption 配置 Attachments 构造。
type AttachmentsOption func(*Attachments)

// WithAttachmentsService 注入附件服务（测试/自定义根目录）。
func WithAttachmentsService(svc *attach.Service) AttachmentsOption {
	return func(a *Attachments) {
		if svc != nil {
			a.svc = svc
		}
	}
}

// WithAttachmentsLogger 注入日志。
func WithAttachmentsLogger(logger *slog.Logger) AttachmentsOption {
	return func(a *Attachments) {
		if logger != nil {
			a.logger = logger
		}
	}
}

// NewAttachments 构造附件路由运行时。
func NewAttachments(a *Auth, hub *WSHub, cfg *config.Config, opts ...AttachmentsOption) (*Attachments, error) {
	if a == nil || a.st == nil {
		return nil, errors.New("附件服务缺少认证/存储依赖")
	}
	if cfg == nil {
		cfg = a.cfg
	}
	if hub == nil {
		hub = NewWSHub(nil)
	}
	uploadScope, err := contract.ParseScope("any(app_write,web_write)")
	if err != nil {
		return nil, err
	}
	readScope, err := contract.ParseScope("any(app_write,web_read,web_write)")
	if err != nil {
		return nil, err
	}
	logger := loggingring.Named(a.logger, loggingring.NameAttachments)
	root := "./data/attachments"
	maxBytes := int64(0)
	if cfg != nil {
		if strings.TrimSpace(cfg.AttachmentStorageDir) != "" {
			root = cfg.AttachmentStorageDir
		}
		maxBytes = cfg.AttachmentMaxUploadBytes
	}
	svc := attach.New(a.st,
		attach.WithRoot(root),
		attach.WithMaxUploadBytes(maxBytes),
		attach.WithClock(a.now),
		attach.WithLogger(logger))
	out := &Attachments{
		auth:        a,
		hub:         hub,
		svc:         svc,
		logger:      logger,
		uploadScope: uploadScope,
		readScope:   readScope,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(out)
		}
	}
	return out, nil
}

// Register 注册 4 条附件契约端点。
func (a *Attachments) Register(r *Registrar) error {
	entries := []struct {
		id      string
		guard   contract.ScopeExpr
		handler fiber.Handler
	}{
		{"POST /api/v1/attachments/upload", a.uploadScope, a.upload},
		{"POST /api/v1/attachments/batch-exists", a.uploadScope, a.batchExists},
		{"POST /api/v1/attachments/category-icons/upload", a.uploadScope, a.uploadCategoryIcon},
		{"GET /api/v1/attachments/{file_id}/thumbnail", a.readScope, a.thumbnail},
		{"GET /api/v1/attachments/{file_id}", a.readScope, a.download},
	}
	for _, entry := range entries {
		if err := r.Handle(entry.id, a.auth.protectedScope(entry.guard, entry.handler)); err != nil {
			return err
		}
	}
	return nil
}

func (a *Attachments) mapError(err error) error {
	if err == nil {
		return nil
	}
	if apiErr, ok := errors.AsType[*httpx.APIError](err); ok {
		return apiErr
	}
	switch {
	case errors.Is(err, attach.ErrLedgerNotFound):
		return httpx.NewError(http.StatusNotFound, "Ledger not found")
	case errors.Is(err, attach.ErrFileEmpty):
		return httpx.NewError(http.StatusBadRequest, "Attachment file is empty")
	case errors.Is(err, attach.ErrUploadTooLarge):
		return httpx.NewError(http.StatusRequestEntityTooLarge, "Attachment upload too large")
	case errors.Is(err, attach.ErrNotFound):
		return httpx.NewError(http.StatusNotFound, "Attachment not found")
	case errors.Is(err, attach.ErrAccessForbidden):
		return httpx.NewError(http.StatusForbidden, "Attachment access forbidden")
	case errors.Is(err, attach.ErrFileMissing):
		return httpx.NewError(http.StatusNotFound, "Attachment file missing")
	case errors.Is(err, attach.ErrCannotPreview):
		return httpx.NewError(http.StatusUnsupportedMediaType, "Attachment format cannot be previewed")
	}
	if a.logger != nil {
		a.logger.Error("附件端点内部错误", "error", err)
	}
	return httpx.NewError(http.StatusInternalServerError, "Internal server error")
}

func parseMultipart(c fiber.Ctx) (*multipart.Form, *httpx.APIError) {
	form, err := c.MultipartForm()
	if err != nil {
		return nil, validationError("body", "Input should be a valid multipart form")
	}
	return form, nil
}

func formFile(form *multipart.Form, field string) (*multipart.FileHeader, *httpx.APIError) {
	files := form.File[field]
	if len(files) == 0 || files[0] == nil {
		return nil, validationError(field, "Field required")
	}
	return files[0], nil
}

// readUploadFileLimited reads at most limit bytes of a multipart file. A file
// whose declared size already exceeds the limit is rejected without opening it,
// and the read itself is bounded to limit+1 bytes so an oversized upload is
// never buffered in full. A non-positive limit reads without a bound.
func readUploadFileLimited(fh *multipart.FileHeader, limit int64) ([]byte, bool, *httpx.APIError) {
	if fh == nil {
		return nil, false, validationError("file", "Input should be a valid file")
	}
	if limit > 0 && fh.Size > limit {
		return nil, true, nil
	}
	f, err := fh.Open()
	if err != nil {
		return nil, false, validationError("file", "Input should be a valid file")
	}
	defer f.Close()
	var reader io.Reader = f
	if limit > 0 {
		reader = io.LimitReader(f, limit+1)
	}
	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, false, validationError("file", "Input should be a valid file")
	}
	if limit > 0 && int64(len(data)) > limit {
		return nil, true, nil
	}
	return data, false, nil
}

func formString(form *multipart.Form, field string) (string, bool) {
	values, ok := form.Value[field]
	if !ok || len(values) == 0 {
		return "", false
	}
	return values[0], true
}

func attachmentUploadBody(row *attach.Attachment, ledgerExternal string) map[string]any {
	var mimeType any
	if row.MimeType.Valid {
		mimeType = row.MimeType.String
	}
	var fileName any
	if row.FileName.Valid {
		fileName = row.FileName.String
	}
	return map[string]any{
		"file_id":    row.ID,
		"ledger_id":  ledgerExternal,
		"sha256":     row.SHA256,
		"size":       row.SizeBytes,
		"mime_type":  mimeType,
		"file_name":  fileName,
		"created_at": httpx.FormatTime(row.CreatedAt),
	}
}

func (a *Attachments) upload(c fiber.Ctx) error {
	form, apiErr := parseMultipart(c)
	if apiErr != nil {
		return apiErr
	}
	ledgerID, ok := formString(form, "ledger_id")
	if !ok {
		return validationError("ledger_id", "Field required")
	}
	fh, apiErr := formFile(form, "file")
	if apiErr != nil {
		return apiErr
	}
	data, tooLarge, apiErr := readUploadFileLimited(fh, a.svc.MaxUploadBytes())
	if apiErr != nil {
		return apiErr
	}
	if tooLarge {
		return a.mapError(attach.ErrUploadTooLarge)
	}
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	row, err := a.svc.Upload(c.Context(), authCtx.User.ID, ledgerID, fh.Filename,
		fh.Header.Get("Content-Type"), data)
	if err != nil {
		return a.mapError(err)
	}
	return httpx.JSON(c, http.StatusOK, attachmentUploadBody(row, ledgerID))
}

func (a *Attachments) uploadCategoryIcon(c fiber.Ctx) error {
	form, apiErr := parseMultipart(c)
	if apiErr != nil {
		return apiErr
	}
	fh, apiErr := formFile(form, "file")
	if apiErr != nil {
		return apiErr
	}
	data, tooLarge, apiErr := readUploadFileLimited(fh, a.svc.MaxUploadBytes())
	if apiErr != nil {
		return apiErr
	}
	if tooLarge {
		return a.mapError(attach.ErrUploadTooLarge)
	}
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	row, err := a.svc.UploadCategoryIcon(c.Context(), authCtx.User.ID, fh.Filename,
		fh.Header.Get("Content-Type"), data)
	if err != nil {
		return a.mapError(err)
	}
	return httpx.JSON(c, http.StatusOK, attachmentUploadBody(row, ""))
}

func (a *Attachments) batchExists(c fiber.Ctx) error {
	var body map[string]any
	if apiErr := decodeJSONBody(c, &body, false); apiErr != nil {
		return apiErr
	}
	rawLedger, ok := body["ledger_id"]
	if !ok {
		return validationError("ledger_id", "Field required")
	}
	ledgerID, ok := rawLedger.(string)
	if !ok {
		return validationError("ledger_id", "Input should be a valid string")
	}
	var shaList []string
	if rawList, ok := body["sha256_list"]; ok {
		if rawList == nil {
			return validationError("sha256_list", "Input should be a valid list")
		}
		list, ok := rawList.([]any)
		if !ok {
			return validationError("sha256_list", "Input should be a valid list")
		}
		for i, raw := range list {
			s, ok := raw.(string)
			if !ok {
				return validationError("sha256_list", "Input should be a valid string")
			}
			_ = i
			shaList = append(shaList, s)
		}
	}
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	items, err := a.svc.BatchExists(c.Context(), authCtx.User.ID, ledgerID, shaList)
	if err != nil {
		return a.mapError(err)
	}
	return httpx.JSON(c, http.StatusOK, map[string]any{"items": items})
}

func (a *Attachments) download(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	fileID := c.Params("file_id")
	dl, err := a.svc.DownloadAuthorized(c.Context(), authCtx.User, fileID)
	if err != nil {
		return a.mapError(err)
	}
	f, err := os.Open(dl.Path)
	if err != nil {
		return a.mapError(attach.ErrFileMissing)
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		_ = f.Close()
		return a.mapError(attach.ErrFileMissing)
	}
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": dl.FileName})
	if disposition == "" {
		disposition = `attachment; filename="attachment.bin"`
	}
	c.Set(fiber.HeaderContentType, dl.MimeType)
	c.Set(fiber.HeaderContentDisposition, disposition)
	c.Set(fiber.HeaderContentLength, strconvFormatInt(info.Size()))
	c.Status(http.StatusOK)
	return c.SendStream(&closingReader{f: f}, int(info.Size()))
}

func (a *Attachments) thumbnail(c fiber.Ctx) error {
	authCtx, ok := CurrentAuth(c)
	if !ok || authCtx.User == nil {
		return unauthenticatedError()
	}
	data, err := a.svc.Thumbnail(c.Context(), authCtx.User, c.Params("file_id"))
	if err != nil {
		return a.mapError(err)
	}
	c.Set(fiber.HeaderContentType, "image/jpeg")
	c.Set("Cache-Control", "private, no-store")
	c.Status(http.StatusOK)
	return c.Send(data)
}

// closingReader 在读到 EOF/错误时关闭底层文件：SendStream 在 handler 返回后
// 才被写出，不能在这里 defer Close。
type closingReader struct{ f *os.File }

func (r *closingReader) Read(p []byte) (int, error) {
	n, err := r.f.Read(p)
	if err != nil {
		_ = r.f.Close()
	}
	return n, err
}

func strconvFormatInt(v int64) string {
	const digits = "0123456789"
	if v == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := v < 0
	if neg {
		v = -v
	}
	for v > 0 {
		i--
		buf[i] = digits[v%10]
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

var _ = time.Now
