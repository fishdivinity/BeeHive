package routers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gofiber/fiber/v3"

	"github.com/fishdivinity/beehive/internal/httpx"
	"github.com/fishdivinity/beehive/internal/pyjson"
)

type fieldSpec struct {
	name       string
	typ        string // str,int,float,bool,literal,tags,strlist,attachlist,batchitems,datetime
	required   bool
	hasDefault bool
	def        any
	nullable   bool
	minInt     *int64
	maxInt     *int64
	gtZero     bool
	minLen     int
	maxLen     int
	minItems   int
	maxItems   int
	enum       []string
	pattern    *regexp.Regexp
}

//go:fix inline
func intPtrSpec(v int64) *int64 { return new(v) }

func decodeWriteObject(c fiber.Ctx) (map[string]json.RawMessage, *httpx.APIError) {
	raw := bytes.TrimSpace(c.Body())
	if len(raw) == 0 {
		return nil, validationError("body", "Field required")
	}
	if raw[0] != '{' {
		return nil, validationError("body", "Input should be a valid JSON object")
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, validationError("body", "Invalid JSON body")
	}
	return body, nil
}

func validationErr(field, msg string) *httpx.APIError {
	return validationError(field, msg)
}

func decodeNumber(raw json.RawMessage) (json.Number, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return "", false
	}
	n, ok := v.(json.Number)
	return n, ok
}

func parseDTOLiteral(raw json.RawMessage, field string, spec fieldSpec, allowNull bool) (any, *httpx.APIError) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if allowNull {
			return nil, nil
		}
		return nil, validationErr(field, "Input should be a valid string")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, validationErr(field, "Input should be a valid string")
	}
	if slices.Contains(spec.enum, s) {
		return s, nil
	}
	quoted := make([]string, len(spec.enum))
	for i, v := range spec.enum {
		quoted[i] = "'" + v + "'"
	}
	msg := "Input should be "
	if len(quoted) == 1 {
		msg += quoted[0]
	} else {
		msg += strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1]
	}
	return nil, validationErr(field, msg)
}

func parseDTOString(raw json.RawMessage, field string, spec fieldSpec, allowNull bool) (any, *httpx.APIError) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if allowNull {
			return nil, nil
		}
		return nil, validationErr(field, "Input should be a valid string")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, validationErr(field, "Input should be a valid string")
	}
	n := utf8.RuneCountInString(s)
	if spec.minLen > 0 && n < spec.minLen {
		return nil, validationErr(field, fmt.Sprintf("String should have at least %d character", spec.minLen))
	}
	if spec.maxLen > 0 && n > spec.maxLen {
		return nil, validationErr(field, fmt.Sprintf("String should have at most %d characters", spec.maxLen))
	}
	if spec.pattern != nil && !spec.pattern.MatchString(s) {
		return nil, validationErr(field, fmt.Sprintf("String should match pattern '%s'", spec.pattern.String()))
	}
	return s, nil
}

func parseDTOInt(raw json.RawMessage, field string, spec fieldSpec, allowNull bool) (any, *httpx.APIError) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		if allowNull {
			return nil, nil
		}
		return nil, validationErr(field, "Input should be a valid integer")
	}
	num, ok := decodeNumber(raw)
	if !ok {
		return nil, validationErr(field, "Input should be a valid integer")
	}
	rawNum := num.String()
	var i int64
	if strings.ContainsAny(rawNum, ".eE") {
		f, err := num.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			return nil, validationErr(field, "Input should be a valid integer")
		}
		i = int64(f)
	} else {
		parsed, err := strconv.ParseInt(rawNum, 10, 64)
		if err != nil {
			return nil, validationErr(field, "Input should be a valid integer")
		}
		i = parsed
	}
	if spec.minInt != nil && i < *spec.minInt {
		return nil, validationErr(field, fmt.Sprintf("Input should be greater than or equal to %d", *spec.minInt))
	}
	if spec.maxInt != nil && i > *spec.maxInt {
		return nil, validationErr(field, fmt.Sprintf("Input should be less than or equal to %d", *spec.maxInt))
	}
	return i, nil
}

func parseDTOFloat(raw json.RawMessage, field string, spec fieldSpec, allowNull bool) (any, *httpx.APIError) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if allowNull {
			return nil, nil
		}
		return nil, validationErr(field, "Input should be a valid number")
	}
	num, ok := decodeNumber(raw)
	if !ok {
		return nil, validationErr(field, "Input should be a valid number")
	}
	f, err := num.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, validationErr(field, "Input should be a valid number")
	}
	if spec.gtZero && !(f > 0) {
		return nil, validationErr(field, "Input should be greater than 0")
	}
	return f, nil
}

func parseDTOBool(raw json.RawMessage, field string, spec fieldSpec, allowNull bool) (any, *httpx.APIError) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if allowNull {
			return nil, nil
		}
		return nil, validationErr(field, "Input should be a valid boolean")
	}
	// Pydantic v2 lax bool：JSON 布尔、字符串 token（大小写不敏感、不 trim）、数值 0/1。
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, validationErr(field, "Input should be a valid boolean")
	}
	switch value := v.(type) {
	case bool:
		return value, nil
	case string:
		switch strings.ToLower(value) {
		case "1", "on", "t", "true", "y", "yes":
			return true, nil
		case "0", "off", "f", "false", "n", "no":
			return false, nil
		}
	case json.Number:
		if f, err := value.Float64(); err == nil {
			if f == 1 {
				return true, nil
			}
			if f == 0 {
				return false, nil
			}
		}
	}
	return nil, validationErr(field, "Input should be a valid boolean")
}

func parseDTOStringList(raw json.RawMessage, field string, spec fieldSpec, allowNull bool) (any, *httpx.APIError) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		if allowNull {
			return nil, nil
		}
		return nil, validationErr(field, "Input should be a valid list")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, validationErr(field, "Input should be a valid list")
	}
	if spec.minItems > 0 && len(items) < spec.minItems {
		return nil, validationErr(field, fmt.Sprintf("List should have at least %d item after validation", spec.minItems))
	}
	if spec.maxItems > 0 && len(items) > spec.maxItems {
		return nil, validationErr(field, fmt.Sprintf("List should have at most %d items after validation", spec.maxItems))
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		if bytes.Equal(bytes.TrimSpace(item), []byte("null")) {
			return nil, validationErr(field, "Input should be a valid string")
		}
		var s string
		if err := json.Unmarshal(item, &s); err != nil {
			return nil, validationErr(field, "Input should be a valid string")
		}
		out = append(out, s)
	}
	return out, nil
}

func parseDTOTags(raw json.RawMessage, field string, spec fieldSpec, allowNull bool) (any, *httpx.APIError) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		if allowNull {
			return nil, nil
		}
		return nil, validationErr(field, "Input should be a valid string")
	}
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, validationErr(field, "Input should be a valid string")
		}
		return s, nil
	}
	if len(trimmed) > 0 && trimmed[0] == '[' {
		return parseDTOStringList(raw, field, fieldSpec{}, false)
	}
	return nil, validationErr(field, "Input should be a valid string or list")
}

func parseDTOAttachments(raw json.RawMessage, field string, spec fieldSpec, allowNull bool) (any, *httpx.APIError) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		if allowNull {
			return nil, nil
		}
		return nil, validationErr(field, "Input should be a valid list")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, validationErr(field, "Input should be a valid list")
	}
	out := make([]any, 0, len(items))
	for _, item := range items {
		itemTrim := bytes.TrimSpace(item)
		if len(itemTrim) == 0 || itemTrim[0] != '{' {
			return nil, validationErr(field, "Input should be a valid dictionary")
		}
		// 保序对象：附件内层键序与数字类型原样贯穿到 wire/投影列。
		decoded, err := pyjson.DecodeOrdered(item)
		obj, ok := decoded.(pyjson.Object)
		if err != nil || !ok {
			return nil, validationErr(field, "Input should be a valid dictionary")
		}
		out = append(out, obj)
	}
	return out, nil
}

func parseDTODateTime(raw json.RawMessage, field string, spec fieldSpec, allowNull bool) (any, *httpx.APIError) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if allowNull {
			return nil, nil
		}
		return nil, validationErr(field, "Input should be a valid datetime")
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, validationErr(field, "Input should be a valid datetime")
	}
	trimmed := strings.TrimSpace(s)
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}
	if strings.HasSuffix(trimmed, "Z") {
		if _, err := time.Parse(time.RFC3339Nano, trimmed); err != nil {
			return nil, validationErr(field, "Input should be a valid datetime")
		}
		return trimmed, nil
	}
	for _, layout := range layouts {
		if _, err := time.Parse(layout, trimmed); err == nil {
			return s, nil
		}
	}
	return nil, validationErr(field, "Input should be a valid datetime")
}

func parseDTOBatchItems(raw json.RawMessage, field string, spec fieldSpec, allowNull bool) (any, *httpx.APIError) {
	trimmed := bytes.TrimSpace(raw)
	if bytes.Equal(trimmed, []byte("null")) {
		if allowNull {
			return nil, nil
		}
		return nil, validationErr(field, "Input should be a valid list")
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, validationErr(field, "Input should be a valid list")
	}
	if spec.minItems > 0 && len(items) < spec.minItems {
		return nil, validationErr(field, fmt.Sprintf("List should have at least %d item after validation", spec.minItems))
	}
	if spec.maxItems > 0 && len(items) > spec.maxItems {
		return nil, validationErr(field, fmt.Sprintf("List should have at most %d items after validation", spec.maxItems))
	}
	fields := batchItemFields()
	out := make([]any, 0, len(items))
	for idx, item := range items {
		itemTrim := bytes.TrimSpace(item)
		if len(itemTrim) == 0 || itemTrim[0] != '{' {
			return nil, validationErr(field, fmt.Sprintf("Input should be a valid dictionary at index %d", idx))
		}
		var body map[string]json.RawMessage
		if err := json.Unmarshal(item, &body); err != nil {
			return nil, validationErr(field, "Input should be a valid dictionary")
		}
		decoded, apiErr := decodeDTOSchema(body, fields, "full")
		if apiErr != nil {
			return nil, apiErr
		}
		out = append(out, decoded)
	}
	return out, nil
}

// decodeDTOSchema validates input against spec. mode "full" mirrors
// model_dump(mode="json") (all defaults included); mode "unset" mirrors
// model_dump(mode="json", exclude_unset=True) (only supplied keys).
func decodeDTOSchema(body map[string]json.RawMessage, fields []fieldSpec, mode string) (map[string]any, *httpx.APIError) {
	full := mode == "full"
	out := make(map[string]any, len(fields))
	for _, f := range fields {
		raw, present := body[f.name]
		if !present {
			if !full {
				if f.required {
					return nil, validationErr(f.name, "Field required")
				}
				continue
			}
			if f.required {
				return nil, validationErr(f.name, "Field required")
			}
			if f.hasDefault {
				out[f.name] = f.def
			} else {
				out[f.name] = nil
			}
			continue
		}
		trimmed := bytes.TrimSpace(raw)
		isNull := bytes.Equal(trimmed, []byte("null"))
		if isNull && !f.nullable && f.typ != "batchitems" {
			switch f.typ {
			case "int":
				return nil, validationErr(f.name, "Input should be a valid integer")
			case "float":
				return nil, validationErr(f.name, "Input should be a valid number")
			case "bool":
				return nil, validationErr(f.name, "Input should be a valid boolean")
			case "strlist", "attachlist", "batchitems":
				return nil, validationErr(f.name, "Input should be a valid list")
			case "datetime":
				return nil, validationErr(f.name, "Input should be a valid datetime")
			default:
				return nil, validationErr(f.name, "Input should be a valid string")
			}
		}
		var (
			value  any
			apiErr *httpx.APIError
		)
		switch f.typ {
		case "str":
			value, apiErr = parseDTOString(raw, f.name, f, isNull && f.nullable)
			if apiErr == nil && value == nil && !f.nullable {
				apiErr = validationErr(f.name, "Input should be a valid string")
			}
		case "literal":
			value, apiErr = parseDTOLiteral(raw, f.name, f, isNull && f.nullable)
		case "int":
			value, apiErr = parseDTOInt(raw, f.name, f, isNull && f.nullable)
		case "float":
			value, apiErr = parseDTOFloat(raw, f.name, f, isNull && f.nullable)
		case "bool":
			value, apiErr = parseDTOBool(raw, f.name, f, isNull && f.nullable)
		case "strlist":
			value, apiErr = parseDTOStringList(raw, f.name, f, isNull && f.nullable)
		case "tags":
			value, apiErr = parseDTOTags(raw, f.name, f, isNull && f.nullable)
		case "attachlist":
			value, apiErr = parseDTOAttachments(raw, f.name, f, isNull && f.nullable)
		case "datetime":
			value, apiErr = parseDTODateTime(raw, f.name, f, isNull && f.nullable)
		case "batchitems":
			value, apiErr = parseDTOBatchItems(raw, f.name, f, isNull && f.nullable)
		default:
			apiErr = validationErr(f.name, "Unsupported field type")
		}
		if apiErr != nil {
			return nil, apiErr
		}
		out[f.name] = value
	}
	return out, nil
}

func decodeWriteDTO(c fiber.Ctx, fields []fieldSpec, mode string) (map[string]any, *httpx.APIError) {
	body, apiErr := decodeWriteObject(c)
	if apiErr != nil {
		return nil, apiErr
	}
	return decodeDTOSchema(body, fields, mode)
}

func baseFields() []fieldSpec {
	return []fieldSpec{
		{name: "base_change_id", typ: "int", required: true, minInt: new(int64(0))},
		{name: "request_id", typ: "str", nullable: true, hasDefault: true, def: nil, maxLen: 128},
	}
}

var exchangeCurrencyPattern = regexp.MustCompile(`^[A-Za-z]{3,8}$`)

func ledgerCreateFields() []fieldSpec {
	return []fieldSpec{
		{name: "ledger_id", typ: "str", nullable: true, hasDefault: true, def: nil, minLen: 3, maxLen: 128},
		{name: "ledger_name", typ: "str", required: true, minLen: 1, maxLen: 255},
		{name: "currency", typ: "str", hasDefault: true, def: "CNY", minLen: 1, maxLen: 16},
		{name: "month_start_day", typ: "int", hasDefault: true, def: int64(1), minInt: new(int64(1)), maxInt: new(int64(28))},
	}
}

func ledgerMetaFields() []fieldSpec {
	fields := baseFields()
	fields = append(fields,
		fieldSpec{name: "ledger_name", typ: "str", nullable: true, hasDefault: true, def: nil, minLen: 1, maxLen: 255},
		fieldSpec{name: "currency", typ: "str", nullable: true, hasDefault: true, def: nil, minLen: 1, maxLen: 16},
		fieldSpec{name: "month_start_day", typ: "int", nullable: true, hasDefault: true, def: nil, minInt: new(int64(1)), maxInt: new(int64(28))},
	)
	return fields
}

func txCreateFields() []fieldSpec {
	fields := baseFields()
	fields = append(fields,
		fieldSpec{name: "tx_type", typ: "literal", hasDefault: true, def: "expense", enum: []string{"expense", "income", "transfer"}},
		fieldSpec{name: "amount", typ: "float", required: true},
		fieldSpec{name: "happened_at", typ: "datetime", required: true},
		fieldSpec{name: "note", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "category_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "category_kind", typ: "literal", nullable: true, hasDefault: true, def: nil, enum: []string{"expense", "income", "transfer"}},
		fieldSpec{name: "account_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "from_account_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "to_account_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "category_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "account_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "from_account_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "to_account_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "tags", typ: "tags", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "tag_ids", typ: "strlist", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "attachments", typ: "attachlist", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "exclude_from_stats", typ: "bool", hasDefault: true, def: false},
		fieldSpec{name: "exclude_from_budget", typ: "bool", hasDefault: true, def: false},
		fieldSpec{name: "currency_code", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "native_amount", typ: "float", nullable: true, hasDefault: true, def: nil},
	)
	return fields
}

func txUpdateFields() []fieldSpec {
	fields := baseFields()
	fields = append(fields,
		fieldSpec{name: "expected_revision", typ: "int", nullable: true, hasDefault: true, def: nil, minInt: new(int64(0))},
		fieldSpec{name: "tx_type", typ: "literal", nullable: true, hasDefault: true, def: nil, enum: []string{"expense", "income", "transfer"}},
		fieldSpec{name: "amount", typ: "float", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "happened_at", typ: "datetime", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "note", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "category_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "category_kind", typ: "literal", nullable: true, hasDefault: true, def: nil, enum: []string{"expense", "income", "transfer"}},
		fieldSpec{name: "account_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "from_account_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "to_account_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "category_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "account_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "from_account_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "to_account_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "tags", typ: "tags", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "tag_ids", typ: "strlist", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "attachments", typ: "attachlist", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "exclude_from_stats", typ: "bool", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "exclude_from_budget", typ: "bool", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "currency_code", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "native_amount", typ: "float", nullable: true, hasDefault: true, def: nil},
	)
	return fields
}

func txDeleteFields() []fieldSpec {
	fields := baseFields()
	fields = append(fields,
		fieldSpec{name: "expected_revision", typ: "int", nullable: true, hasDefault: true, def: nil, minInt: new(int64(0))},
	)
	return fields
}

func accountCreateFields() []fieldSpec {
	fields := baseFields()
	fields = append(fields,
		fieldSpec{name: "name", typ: "str", required: true, minLen: 1, maxLen: 255},
		fieldSpec{name: "account_type", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "currency", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "initial_balance", typ: "float", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "note", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "credit_limit", typ: "float", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "billing_day", typ: "int", nullable: true, hasDefault: true, def: nil, minInt: new(int64(1)), maxInt: new(int64(31))},
		fieldSpec{name: "payment_due_day", typ: "int", nullable: true, hasDefault: true, def: nil, minInt: new(int64(1)), maxInt: new(int64(31))},
		fieldSpec{name: "billing_day_rule", typ: "literal", nullable: true, hasDefault: true, def: nil, enum: []string{"next_cycle", "current_cycle"}},
		fieldSpec{name: "bank_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "card_last_four", typ: "str", nullable: true, hasDefault: true, def: nil, maxLen: 8},
		fieldSpec{name: "hidden", typ: "bool", hasDefault: true, def: false},
		fieldSpec{name: "exclude_from_total", typ: "bool", hasDefault: true, def: false},
	)
	return fields
}

func accountUpdateFields() []fieldSpec {
	fields := baseFields()
	fields = append(fields,
		fieldSpec{name: "name", typ: "str", nullable: true, hasDefault: true, def: nil, minLen: 1, maxLen: 255},
		fieldSpec{name: "account_type", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "currency", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "initial_balance", typ: "float", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "note", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "credit_limit", typ: "float", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "billing_day", typ: "int", nullable: true, hasDefault: true, def: nil, minInt: new(int64(1)), maxInt: new(int64(31))},
		fieldSpec{name: "payment_due_day", typ: "int", nullable: true, hasDefault: true, def: nil, minInt: new(int64(1)), maxInt: new(int64(31))},
		fieldSpec{name: "billing_day_rule", typ: "literal", nullable: true, hasDefault: true, def: nil, enum: []string{"next_cycle", "current_cycle"}},
		fieldSpec{name: "bank_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "card_last_four", typ: "str", nullable: true, hasDefault: true, def: nil, maxLen: 8},
		fieldSpec{name: "hidden", typ: "bool", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "exclude_from_total", typ: "bool", nullable: true, hasDefault: true, def: nil},
	)
	return fields
}

func categoryCreateFields() []fieldSpec {
	fields := baseFields()
	fields = append(fields,
		fieldSpec{name: "name", typ: "str", required: true, minLen: 1, maxLen: 255},
		fieldSpec{name: "kind", typ: "literal", required: true, enum: []string{"expense", "income", "transfer"}},
		fieldSpec{name: "level", typ: "int", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "sort_order", typ: "int", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "icon", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "icon_type", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "custom_icon_path", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "icon_cloud_file_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "icon_cloud_sha256", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "parent_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "parent_sync_id", typ: "str", nullable: true, hasDefault: true, def: nil},
	)
	return fields
}

func categoryUpdateFields() []fieldSpec {
	fields := baseFields()
	fields = append(fields,
		fieldSpec{name: "name", typ: "str", nullable: true, hasDefault: true, def: nil, minLen: 1, maxLen: 255},
		fieldSpec{name: "kind", typ: "literal", nullable: true, hasDefault: true, def: nil, enum: []string{"expense", "income", "transfer"}},
		fieldSpec{name: "level", typ: "int", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "sort_order", typ: "int", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "icon", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "icon_type", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "custom_icon_path", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "icon_cloud_file_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "icon_cloud_sha256", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "parent_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "parent_sync_id", typ: "str", nullable: true, hasDefault: true, def: nil},
	)
	return fields
}

func tagCreateFields() []fieldSpec {
	fields := baseFields()
	fields = append(fields,
		fieldSpec{name: "name", typ: "str", required: true, minLen: 1, maxLen: 255},
		fieldSpec{name: "color", typ: "str", nullable: true, hasDefault: true, def: nil},
	)
	return fields
}

func tagUpdateFields() []fieldSpec {
	fields := baseFields()
	fields = append(fields,
		fieldSpec{name: "name", typ: "str", nullable: true, hasDefault: true, def: nil, minLen: 1, maxLen: 255},
		fieldSpec{name: "color", typ: "str", nullable: true, hasDefault: true, def: nil},
	)
	return fields
}

func budgetCreateFields() []fieldSpec {
	fields := baseFields()
	fields = append(fields,
		fieldSpec{name: "type", typ: "literal", required: true, enum: []string{"total", "category"}},
		fieldSpec{name: "category_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		fieldSpec{name: "amount", typ: "float", required: true, gtZero: true},
		fieldSpec{name: "period", typ: "literal", hasDefault: true, def: "monthly", enum: []string{"monthly", "weekly", "yearly"}},
		fieldSpec{name: "start_day", typ: "int", hasDefault: true, def: int64(1), minInt: new(int64(1)), maxInt: new(int64(28))},
		fieldSpec{name: "enabled", typ: "bool", hasDefault: true, def: true},
	)
	return fields
}

func budgetUpdateFields() []fieldSpec {
	fields := baseFields()
	fields = append(fields,
		fieldSpec{name: "amount", typ: "float", nullable: true, hasDefault: true, def: nil, gtZero: true},
		fieldSpec{name: "period", typ: "literal", nullable: true, hasDefault: true, def: nil, enum: []string{"monthly", "weekly", "yearly"}},
		fieldSpec{name: "start_day", typ: "int", nullable: true, hasDefault: true, def: nil, minInt: new(int64(1)), maxInt: new(int64(28))},
		fieldSpec{name: "enabled", typ: "bool", nullable: true, hasDefault: true, def: nil},
	)
	return fields
}

func batchItemFields() []fieldSpec {
	return []fieldSpec{
		{name: "tx_type", typ: "str", hasDefault: true, def: "expense"},
		{name: "amount", typ: "float", required: true},
		{name: "happened_at", typ: "datetime", required: true},
		{name: "note", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "category_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "category_kind", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "account_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "from_account_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "to_account_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "category_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "account_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "from_account_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "to_account_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "tags", typ: "strlist", nullable: true, hasDefault: true, def: nil},
		{name: "currency_code", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "native_amount", typ: "float", nullable: true, hasDefault: true, def: nil},
		{name: "tag_ids", typ: "strlist", nullable: true, hasDefault: true, def: nil},
		{name: "attachments", typ: "attachlist", nullable: true, hasDefault: true, def: nil},
		{name: "exclude_from_stats", typ: "bool", hasDefault: true, def: false},
		{name: "exclude_from_budget", typ: "bool", hasDefault: true, def: false},
	}
}

func batchCreateFields() []fieldSpec {
	return []fieldSpec{
		{name: "base_change_id", typ: "int", hasDefault: true, def: int64(0), minInt: new(int64(0))},
		{name: "transactions", typ: "batchitems", required: true, minItems: 1, maxItems: 50},
		{name: "auto_ai_tag", typ: "bool", hasDefault: true, def: true},
		{name: "extra_tag_name", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "attach_image_id", typ: "str", nullable: true, hasDefault: true, def: nil},
		{name: "locale", typ: "str", hasDefault: true, def: "zh"},
	}
}

func batchDeleteFields() []fieldSpec {
	return []fieldSpec{
		{name: "tx_ids", typ: "strlist", required: true, minItems: 1, maxItems: 200},
		{name: "base_change_id", typ: "int", hasDefault: true, def: int64(0), minInt: new(int64(0))},
	}
}

func exchangeOverridePutFields() []fieldSpec {
	return []fieldSpec{
		{name: "base_currency", typ: "str", required: true, minLen: 3, maxLen: 8, pattern: exchangeCurrencyPattern},
		{name: "quote_currency", typ: "str", required: true, minLen: 3, maxLen: 8, pattern: exchangeCurrencyPattern},
		{name: "rate", typ: "str", required: true, minLen: 1, maxLen: 32},
	}
}
