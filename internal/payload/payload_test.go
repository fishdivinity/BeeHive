package payload

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestCurrentInfo(t *testing.T) {
	info := CurrentInfo()
	if info.Mode != ModePlaintext || info.EnvelopeVersion != EnvelopeVersion {
		t.Fatalf("CurrentInfo = %+v", info)
	}
	if got := Identity().Info(); got != info {
		t.Fatalf("Identity info = %+v, want %+v", got, info)
	}
}

func TestDecodeIdentity(t *testing.T) {
	codec := Identity()
	cases := []struct {
		name string
		raw  string
	}{
		{name: "empty", raw: ""},
		{name: "space", raw: " \n\t"},
		{name: "null", raw: "null"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			view, err := codec.Decode([]byte(tc.raw))
			if err != nil {
				t.Fatalf("Decode(%q): %v", tc.raw, err)
			}
			if view.Mode() != ModePlaintext || view.EnvelopeVersion() != EnvelopeVersion {
				t.Fatalf("view info = %+v", view.Info())
			}
			if len(view.Fields()) != 0 {
				t.Fatalf("Decode(%q) fields = %v, want empty", tc.raw, view.Fields())
			}
		})
	}
}

func TestDecodePreservesNumbersAndEncodeMatchesWire(t *testing.T) {
	codec := Identity()
	input := `{"amount": 38.0, "count": 3, "exp": 1e+16, "note": "中文<&>", "none": null, "tags": ["a", "b"]}`
	view, err := codec.Decode([]byte(input))
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	fields := view.Fields()
	for _, key := range []string{"amount", "count", "exp"} {
		if _, ok := fields[key].(json.Number); !ok {
			t.Fatalf("%s type = %T, want json.Number", key, fields[key])
		}
	}
	raw, err := codec.Encode(view)
	if err != nil {
		t.Fatalf("Encode: %v", err)
	}
	want := `{"amount": 38.0, "count": 3, "exp": 1e+16, "none": null, "note": "\u4e2d\u6587<&>", "tags": ["a", "b"]}`
	if string(raw) != want {
		t.Fatalf("Encode bytes:\n got %s\nwant %s", raw, want)
	}
	// 再解码再编码不得改变字节。
	again, err := codec.Decode(raw)
	if err != nil {
		t.Fatalf("Decode(encoded): %v", err)
	}
	raw2, err := codec.Encode(again)
	if err != nil {
		t.Fatalf("Encode(decoded): %v", err)
	}
	if string(raw2) != string(raw) {
		t.Fatalf("re-encode changed bytes:\n first %s\nsecond %s", raw, raw2)
	}
}

func TestDecodeRejectsInvalidPayload(t *testing.T) {
	for _, raw := range []string{"{", `[1, 2]`, `"text"`} {
		_, err := Identity().Decode([]byte(raw))
		if !errors.Is(err, ErrMalformed) {
			t.Fatalf("Decode(%q) error = %v, want ErrMalformed", raw, err)
		}
	}
}

func TestStrictDecodeMatchesCallSiteSemantics(t *testing.T) {
	codec := Identity()
	withTrailing := []byte(`{"ledgerName": "A"} trailing`)
	// 同步入口只解第一个 JSON 值；读取/MCP 的严格入口必须拒绝尾随数据。
	if _, err := codec.Decode(withTrailing); err != nil {
		t.Fatalf("loose Decode must accept the leading JSON value: %v", err)
	}
	if _, err := DecodeStrictObject(codec, withTrailing); !errors.Is(err, ErrMalformed) {
		t.Fatalf("strict object decode error = %v, want ErrMalformed", err)
	}
	if _, err := DecodeStrictObject(codec, []byte("  ")); !errors.Is(err, ErrMalformed) {
		t.Fatalf("strict object decode of blank input = %v, want ErrMalformed", err)
	}
	view, err := DecodeStrictObject(codec, []byte(`{"ledgerName": "A"}`))
	if err != nil || view.Fields()["ledgerName"] != "A" {
		t.Fatalf("strict object decode = %v, %v", view.Fields(), err)
	}

	// MCP 的通用值解码保留 null、数组与数字词法，并拒绝尾随数据/空输入。
	if v, err := DecodeValue(codec, []byte("null")); err != nil || v != nil {
		t.Fatalf("DecodeValue(null) = %#v, %v", v, err)
	}
	v, err := DecodeValue(codec, []byte(`[1, 2.5]`))
	if err != nil {
		t.Fatalf("DecodeValue(array): %v", err)
	}
	arr, ok := v.([]any)
	if !ok || len(arr) != 2 || arr[0].(json.Number).String() != "1" || arr[1].(json.Number).String() != "2.5" {
		t.Fatalf("DecodeValue(array) = %#v", v)
	}
	if _, err := DecodeValue(codec, withTrailing); !errors.Is(err, ErrMalformed) {
		t.Fatalf("DecodeValue(trailing) error = %v, want ErrMalformed", err)
	}
	if _, err := DecodeValue(codec, []byte("")); !errors.Is(err, ErrMalformed) {
		t.Fatalf("DecodeValue(empty) error = %v, want ErrMalformed", err)
	}
}

func TestEncodeFieldsNilAndEmpty(t *testing.T) {
	raw, err := EncodeFields(nil)
	if err != nil {
		t.Fatalf("EncodeFields(nil): %v", err)
	}
	if string(raw) != "{}" {
		t.Fatalf("EncodeFields(nil) = %q, want {}", raw)
	}
}

func TestEncodeRejectsUnknownModeAndVersion(t *testing.T) {
	codec := &PlaintextCodec{}
	view, _ := codec.FromFields(map[string]any{"a": 1})
	view.info.Mode = "ciphertext"
	if _, err := codec.Encode(view); !errors.Is(err, ErrUnsupportedMode) {
		t.Fatalf("unknown mode error = %v, want ErrUnsupportedMode", err)
	}
	view, _ = codec.FromFields(map[string]any{"a": 1})
	view.info.EnvelopeVersion = 99
	if _, err := codec.Encode(view); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("unknown version error = %v, want ErrUnsupportedVersion", err)
	}
}

func TestClassify(t *testing.T) {
	cases := []struct {
		err  error
		want Result
	}{
		{nil, ResultOK},
		{ErrMalformed, ResultInvalid},
		{ErrUnsupportedMode, ResultUnsupported},
		{ErrUnsupportedVersion, ResultUnsupported},
		{errors.New("other"), ResultError},
	}
	for _, tc := range cases {
		if got := Classify(tc.err); got != tc.want {
			t.Fatalf("Classify(%v) = %s, want %s", tc.err, got, tc.want)
		}
	}
}

func TestRequireAggregable(t *testing.T) {
	if err := RequireAggregable(ModePlaintext); err != nil {
		t.Fatalf("plaintext must be aggregable: %v", err)
	}
	for _, mode := range []Mode{"", "ciphertext"} {
		err := RequireAggregable(mode)
		if !errors.Is(err, ErrEncryptedAggregationUnsupported) {
			t.Fatalf("RequireAggregable(%q) error = %v", mode, err)
		}
		if !strings.Contains(err.Error(), ReasonEncryptedAggregationUnsupported) {
			t.Fatalf("error %q must carry reason code %s", err, ReasonEncryptedAggregationUnsupported)
		}
	}
}
