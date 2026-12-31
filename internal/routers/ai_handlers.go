package routers

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/ai"
	"github.com/fishdivinity/beehive/internal/httpx"
)

var aiLocalePattern = regexp.MustCompile(`^(zh|zh-CN|zh-TW|en)$`)

func withValidationLoc(apiErr *httpx.APIError, loc ...any) *httpx.APIError {
	if apiErr == nil || len(apiErr.Validation) == 0 {
		return apiErr
	}
	if item, ok := apiErr.Validation[0].(map[string]any); ok {
		item["loc"] = loc
	}
	return apiErr
}

func aiParseOptionalString(raw json.RawMessage, field string) (*string, *httpx.APIError) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	value, apiErr := parseDTOString(raw, field, fieldSpec{}, false)
	if apiErr != nil {
		return nil, apiErr
	}
	s := value.(string)
	return &s, nil
}

func (a *AI) docsIndexStatus(c fiber.Ctx) error {
	user, err := aiCurrentUser(c)
	if err != nil {
		return err
	}
	checkLatest, apiErr := adminQueryBool(c, "check_latest", false)
	if apiErr != nil {
		return apiErr
	}
	status, apiErr := a.svc.DocsIndexStatus(c.Context(), checkLatest)
	if apiErr != nil {
		return apiErr
	}
	_ = user
	return httpx.JSON(c, http.StatusOK, status)
}

func (a *AI) parseAskRequest(c fiber.Ctx) (ai.AskRequest, *httpx.APIError) {
	body, apiErr := decodeWriteObject(c)
	if apiErr != nil {
		return ai.AskRequest{}, apiErr
	}
	queryRaw, ok := body["query"]
	if !ok {
		return ai.AskRequest{}, validationError("query", "Field required")
	}
	queryValue, apiErr := parseDTOString(queryRaw, "query", fieldSpec{minLen: 1, maxLen: 1000}, false)
	if apiErr != nil {
		return ai.AskRequest{}, apiErr
	}
	locale := "zh"
	if raw, ok := body["locale"]; ok {
		value, apiErr := parseDTOString(raw, "locale", fieldSpec{}, false)
		if apiErr != nil {
			return ai.AskRequest{}, apiErr
		}
		locale = value.(string)
		if !aiLocalePattern.MatchString(locale) {
			return ai.AskRequest{}, validationError("locale", "String should match pattern '^(zh|zh-CN|zh-TW|en)$'")
		}
	}
	req := ai.AskRequest{Query: queryValue.(string), Locale: locale}
	if raw, ok := body["thinking_mode"]; ok {
		value, apiErr := aiParseOptionalString(raw, "thinking_mode")
		if apiErr != nil {
			return ai.AskRequest{}, apiErr
		}
		if value != nil {
			switch *value {
			case "off", "followModel", "on":
				req.ThinkingMode = value
			default:
				return ai.AskRequest{}, validationError("thinking_mode", "Input should be 'off', 'followModel' or 'on'")
			}
		}
	}
	if raw, ok := body["thinking_effort"]; ok {
		value, apiErr := aiParseOptionalString(raw, "thinking_effort")
		if apiErr != nil {
			return ai.AskRequest{}, apiErr
		}
		if value != nil {
			switch *value {
			case "low", "high", "max":
				req.ThinkingEffort = value
			default:
				return ai.AskRequest{}, validationError("thinking_effort", "Input should be 'low', 'high' or 'max'")
			}
		}
	}
	return req, nil
}

func (a *AI) ask(c fiber.Ctx) error {
	user, err := aiCurrentUser(c)
	if err != nil {
		return err
	}
	req, apiErr := a.parseAskRequest(c)
	if apiErr != nil {
		return apiErr
	}
	run, apiErr := a.svc.PrepareAsk(c.Context(), user.ID, req)
	if apiErr != nil {
		return apiErr
	}
	transferred := false
	defer func() {
		if !transferred {
			run.Close()
		}
	}()
	c.Set("Content-Type", "text/event-stream; charset=utf-8")
	c.Set("Cache-Control", "no-store, no-transform")
	c.Set("X-Accel-Buffering", "no")
	c.Status(http.StatusOK)
	ctx := c.Context()
	streamErr := c.SendStreamWriter(func(w *bufio.Writer) {
		defer run.Close()
		err := run.Run(ctx, func(frame []byte) error {
			if _, werr := w.Write(frame); werr != nil {
				return werr
			}
			return w.Flush()
		})
		if err != nil && a.logger != nil {
			a.logger.Warn("ai.ask stream failed", "error", err)
		}
		_ = w.Flush()
	})
	if streamErr != nil {
		run.Close()
		return streamErr
	}
	transferred = true
	return nil
}

func (a *AI) parseTxImage(c fiber.Ctx) error {
	user, err := aiCurrentUser(c)
	if err != nil {
		return err
	}
	form, apiErr := parseMultipart(c)
	if apiErr != nil {
		return apiErr
	}
	fh, apiErr := formFile(form, "image")
	if apiErr != nil {
		return apiErr
	}
	var ledgerID *string
	if value, ok := formString(form, "ledger_id"); ok {
		v := value
		ledgerID = &v
	}
	locale := "zh"
	if value, ok := formString(form, "locale"); ok {
		locale = value
	}
	data, tooLarge, apiErr := readUploadFileLimited(fh, httpx.DefaultAIImageUploadMax)
	if apiErr != nil {
		return apiErr
	}
	if tooLarge {
		size := fh.Size
		if size <= httpx.DefaultAIImageUploadMax {
			size = httpx.DefaultAIImageUploadMax + 1
		}
		return httpx.NewError(http.StatusRequestEntityTooLarge,
			fmt.Sprintf("image size %d exceeds 5MB", size)).WithExtra("error_code", "AI_IMAGE_TOO_LARGE")
	}
	result, apiErr := a.svc.ParseTxImage(c.Context(), user.ID, ai.ParseTxImageInput{
		ImageBytes:  data,
		ContentType: fh.Header.Get("Content-Type"),
		LedgerID:    ledgerID,
		Locale:      locale,
	})
	if apiErr != nil {
		return apiErr
	}
	return httpx.JSON(c, http.StatusOK, result)
}

func (a *AI) parseTxText(c fiber.Ctx) error {
	user, err := aiCurrentUser(c)
	if err != nil {
		return err
	}
	body, apiErr := decodeWriteObject(c)
	if apiErr != nil {
		return apiErr
	}
	textRaw, ok := body["text"]
	if !ok {
		return validationError("text", "Field required")
	}
	textValue, apiErr := parseDTOString(textRaw, "text", fieldSpec{minLen: 1, maxLen: 5000}, false)
	if apiErr != nil {
		return apiErr
	}
	var ledgerID *string
	if raw, ok := body["ledger_id"]; ok {
		ledgerID, apiErr = aiParseOptionalString(raw, "ledger_id")
		if apiErr != nil {
			return apiErr
		}
	}
	locale := "zh"
	if raw, ok := body["locale"]; ok {
		value, apiErr := parseDTOString(raw, "locale", fieldSpec{}, false)
		if apiErr != nil {
			return apiErr
		}
		locale = value.(string)
		if !aiLocalePattern.MatchString(locale) {
			return validationError("locale", "String should match pattern '^(zh|zh-CN|zh-TW|en)$'")
		}
	}
	result, apiErr := a.svc.ParseTxText(c.Context(), user.ID, ai.ParseTxTextInput{
		Text:     textValue.(string),
		LedgerID: ledgerID,
		Locale:   locale,
	})
	if apiErr != nil {
		return apiErr
	}
	return httpx.JSON(c, http.StatusOK, result)
}

func (a *AI) decodeTestProviderRequest(c fiber.Ctx) (*ai.TestProviderRequest, *httpx.APIError) {
	body, apiErr := decodeWriteObject(c)
	if apiErr != nil {
		return nil, apiErr
	}
	req := &ai.TestProviderRequest{}
	providerRaw, ok := body["provider"]
	if !ok {
		return nil, validationError("provider", "Field required")
	}
	trimmedProvider := bytes.TrimSpace(providerRaw)
	if len(trimmedProvider) == 0 || trimmedProvider[0] != '{' {
		return nil, validationError("provider", "Input should be a valid dictionary or instance of TestProviderProvider")
	}
	var providerFields map[string]json.RawMessage
	if err := json.Unmarshal(trimmedProvider, &providerFields); err != nil {
		return nil, validationError("provider", "Input should be a valid dictionary or instance of TestProviderProvider")
	}
	providerErr := func(field string, err *httpx.APIError) *httpx.APIError {
		return withValidationLoc(err, "body", "provider", field)
	}
	if raw, ok := providerFields["id"]; ok {
		value, apiErr := aiParseOptionalString(raw, "id")
		if apiErr != nil {
			return nil, providerErr("id", apiErr)
		}
		req.Provider.ID = value
	}
	if raw, ok := providerFields["name"]; ok {
		value, apiErr := aiParseOptionalString(raw, "name")
		if apiErr != nil {
			return nil, providerErr("name", apiErr)
		}
		req.Provider.Name = value
	}
	if raw, ok := providerFields["isBuiltIn"]; ok {
		value, apiErr := parseDTOBool(raw, "isBuiltIn", fieldSpec{}, false)
		if apiErr != nil {
			return nil, providerErr("isBuiltIn", apiErr)
		}
		req.Provider.IsBuiltIn = value.(bool)
	}
	strFields := []struct {
		key string
		dst *string
	}{
		{"apiKey", &req.Provider.APIKey},
		{"baseUrl", &req.Provider.BaseURL},
		{"textModel", &req.Provider.TextModel},
		{"visionModel", &req.Provider.VisionModel},
		{"audioModel", &req.Provider.AudioModel},
	}
	for _, item := range strFields {
		raw, ok := providerFields[item.key]
		if !ok {
			continue
		}
		value, apiErr := parseDTOString(raw, item.key, fieldSpec{}, false)
		if apiErr != nil {
			return nil, providerErr(item.key, apiErr)
		}
		*item.dst = value.(string)
	}
	for _, item := range []struct {
		key string
		dst **string
	}{
		{"templateId", &req.Provider.TemplateID},
		{"protocol", &req.Provider.Protocol},
	} {
		raw, ok := providerFields[item.key]
		if !ok {
			continue
		}
		value, apiErr := aiParseOptionalString(raw, item.key)
		if apiErr != nil {
			return nil, providerErr(item.key, apiErr)
		}
		*item.dst = value
	}
	if raw, ok := providerFields["savedModels"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		var entries []json.RawMessage
		if err := json.Unmarshal(raw, &entries); err != nil {
			return nil, providerErr("savedModels", validationError("savedModels", "Input should be a valid list"))
		}
		models := make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			var item map[string]any
			if err := json.Unmarshal(entry, &item); err != nil || item == nil {
				return nil, providerErr("savedModels", validationError("savedModels", "Input should be a valid dictionary or instance of dict"))
			}
			models = append(models, item)
		}
		req.Provider.SavedModels = models
	}
	capabilityRaw, ok := body["capability"]
	if !ok {
		return nil, validationError("capability", "Field required")
	}
	capabilityValue, apiErr := parseDTOString(capabilityRaw, "capability", fieldSpec{}, false)
	if apiErr != nil {
		return nil, validationError("capability", "Input should be 'chat', 'text', 'vision' or 'speech'")
	}
	capability := capabilityValue.(string)
	if capability != "chat" && capability != "text" && capability != "vision" && capability != "speech" {
		return nil, validationError("capability", "Input should be 'chat', 'text', 'vision' or 'speech'")
	}
	req.Capability = capability
	if raw, ok := body["model"]; ok {
		value, apiErr := aiParseOptionalString(raw, "model")
		if apiErr != nil {
			return nil, apiErr
		}
		if value != nil {
			req.Model = *value
		}
	}
	return req, nil
}

func (a *AI) discoverModels(c fiber.Ctx) error {
	user, err := aiCurrentUser(c)
	if err != nil {
		return err
	}
	body, apiErr := decodeWriteObject(c)
	if apiErr != nil {
		return apiErr
	}
	req := ai.DiscoverModelsRequest{}
	for _, field := range []struct {
		key string
		dst *string
	}{
		{"baseUrl", &req.BaseURL},
		{"apiKey", &req.APIKey},
	} {
		raw, ok := body[field.key]
		if !ok {
			continue
		}
		value, apiErr := parseDTOString(raw, field.key, fieldSpec{}, false)
		if apiErr != nil {
			return apiErr
		}
		*field.dst = value.(string)
	}
	for _, field := range []struct {
		key string
		dst *string
	}{
		{"templateId", &req.TemplateID},
		{"protocol", &req.Protocol},
		{"providerId", &req.ProviderID},
	} {
		raw, ok := body[field.key]
		if !ok {
			continue
		}
		value, apiErr := aiParseOptionalString(raw, field.key)
		if apiErr != nil {
			return apiErr
		}
		if value != nil {
			*field.dst = *value
		}
	}
	resp, apiErr := a.svc.DiscoverModels(c.Context(), user.ID, req)
	if apiErr != nil {
		return apiErr
	}
	return httpx.JSON(c, http.StatusOK, resp)
}

func (a *AI) testProvider(c fiber.Ctx) error {
	user, err := aiCurrentUser(c)
	if err != nil {
		return err
	}
	req, apiErr := a.decodeTestProviderRequest(c)
	if apiErr != nil {
		return apiErr
	}
	resp, apiErr := a.svc.TestProvider(c.Context(), user.ID, req)
	if apiErr != nil {
		return apiErr
	}
	return httpx.JSON(c, http.StatusOK, resp)
}
