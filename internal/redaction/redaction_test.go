package redaction_test

import (
	"net/http"
	"strings"
	"testing"

	"github.com/kirbx01/spookwire/internal/redaction"
)

func TestHeadersAreMaskedCaseInsensitively(t *testing.T) {
	r := redaction.New([]string{"authorization", "X-Secret"}, nil, nil)
	in := http.Header{}
	in.Add("Authorization", "Bearer abc")
	in.Add("X-Secret", "s1")
	in.Add("X-Secret", "s2")
	in.Add("Accept", "application/json")

	out := r.Headers(in)

	if got := out.Get("Authorization"); got != redaction.Mask {
		t.Fatalf("Authorization = %q, want mask", got)
	}
	if got := out.Values("X-Secret"); len(got) != 2 || got[0] != redaction.Mask || got[1] != redaction.Mask {
		t.Fatalf("X-Secret = %v, want two masked values", got)
	}
	if got := out.Get("Accept"); got != "application/json" {
		t.Fatalf("Accept = %q, want unchanged", got)
	}
	if in.Get("Authorization") != "Bearer abc" {
		t.Fatal("input header was mutated")
	}
}

func TestJSONBodyRedactsNestedFields(t *testing.T) {
	r := redaction.New(nil, []string{"password", "token"}, nil)
	body := []byte(`{"user":"ada","password":"hunter2","nested":{"Token":"t-1","items":[{"token":"t-2","id":7}]},"n":1.50}`)

	out := string(r.Body("application/json", body))

	for _, secret := range []string{"hunter2", "t-1", "t-2"} {
		if strings.Contains(out, secret) {
			t.Fatalf("output still contains %q: %s", secret, out)
		}
	}
	for _, keep := range []string{`"user":"ada"`, `"id":7`, `1.50`} {
		if !strings.Contains(out, keep) {
			t.Fatalf("output lost %q: %s", keep, out)
		}
	}
	if strings.Count(out, redaction.Mask) != 3 {
		t.Fatalf("expected three masked values: %s", out)
	}
}

func TestJSONBodyRedactsFieldsInNestedArrays(t *testing.T) {
	r := redaction.New(nil, []string{"token"}, nil)
	body := []byte(`[[{"token":"nested-array-secret","keep":"a"}], [{"keep":"b","token":"second-secret"}]]`)

	out := string(r.Body("application/json", body))
	for _, secret := range []string{"nested-array-secret", "second-secret"} {
		if strings.Contains(out, secret) {
			t.Fatal("redacted nested array output retained a sensitive value")
		}
	}
	for _, keep := range []string{`"keep":"a"`, `"keep":"b"`} {
		if !strings.Contains(out, keep) {
			t.Fatalf("nested array output lost non-sensitive field %s", keep)
		}
	}
}

func TestJSONBodyRedactsCaseVariantsAndEmptyValues(t *testing.T) {
	r := redaction.New(nil, []string{"password", "token"}, nil)
	cases := []struct {
		name string
		body string
	}{
		{name: "empty string", body: `{"PASSWORD":"","keep":"ok"}`},
		{name: "null", body: `{"Token":null,"keep":"ok"}`},
		{name: "missing sensitive value", body: `{"password":,"keep":"ok"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := string(r.Body("application/json", []byte(tc.body)))
			if tc.name == "missing sensitive value" {
				if out != redaction.Mask {
					t.Fatal("malformed sensitive field was not fully masked")
				}
				return
			}
			if strings.Contains(out, `"PASSWORD":""`) || strings.Contains(out, `"Token":null`) {
				t.Fatal("sensitive field value was not masked")
			}
			if !strings.Contains(out, `"keep":"ok"`) {
				t.Fatal("non-sensitive field was lost")
			}
		})
	}
}

func TestJSONBodyRedactsMultipleSecretsInLargePayload(t *testing.T) {
	r := redaction.New(nil, []string{"password", "token"}, nil)
	body := []byte(`{"password":"first-large-secret","padding":"` + strings.Repeat("x", 2<<20) + `","TOKEN":"last-large-secret"}`)

	out := string(r.Body("application/json", body))
	for _, secret := range []string{"first-large-secret", "last-large-secret"} {
		if strings.Contains(out, secret) {
			t.Fatal("redacted large payload retained a sensitive value")
		}
	}
	if !strings.Contains(out, `"padding":"`) || !strings.Contains(out, `"TOKEN":"[REDACTED]"`) {
		t.Fatal("large payload was not preserved with its sensitive field redacted")
	}
}

func TestUnparseableJSONIsFullyMasked(t *testing.T) {
	r := redaction.New(nil, []string{"password"}, nil)
	out := string(r.Body("application/json", []byte(`{"password":"hunter2"`)))
	if out != redaction.Mask {
		t.Fatalf("got %q, want full mask", out)
	}
}

func TestMalformedJSONLookingBodyFailsClosedForAnyContentType(t *testing.T) {
	r := redaction.New(nil, []string{"password"}, nil)
	body := []byte(`{"password":"malformed-secret"`)

	for _, contentType := range []string{"application/json", "text/plain"} {
		out := string(r.Body(contentType, body))
		if out != redaction.Mask {
			t.Fatalf("malformed JSON body with %s content type was not fully masked", contentType)
		}
	}

	validOutput := string(r.Body("text/plain", []byte(`{"password":"valid-secret"}`)))
	if strings.Contains(validOutput, "valid-secret") {
		t.Fatal("valid JSON-looking body should already be redacted")
	}
	ordinary := []byte("plain text password=ordinary-value")
	if got := r.Body("text/plain", ordinary); string(got) != string(ordinary) {
		t.Fatal("ordinary non-JSON text should remain unchanged")
	}
}

func TestNonJSONBodyIsUnchanged(t *testing.T) {
	r := redaction.New(nil, []string{"password"}, nil)
	body := []byte("plain text with password=abc")
	if out := r.Body("text/plain", body); string(out) != string(body) {
		t.Fatalf("got %q", out)
	}
}

func TestFormBodyRedaction(t *testing.T) {
	r := redaction.New(nil, []string{"password"}, nil)
	out := string(r.Body("application/x-www-form-urlencoded", []byte("user=ada&password=hunter2")))
	if strings.Contains(out, "hunter2") || !strings.Contains(out, "user=ada") {
		t.Fatalf("unexpected form output %q", out)
	}
}

func TestQueryRedaction(t *testing.T) {
	r := redaction.New(nil, nil, []string{"token"})
	out := r.Query("page=2&token=abc")
	if strings.Contains(out, "abc") || !strings.Contains(out, "page=2") {
		t.Fatalf("unexpected query %q", out)
	}
	if got := r.Query("page=2"); got != "page=2" {
		t.Fatalf("untouched query changed to %q", got)
	}
}

func TestEmptyConfigurationKeepsBodies(t *testing.T) {
	r := redaction.New(nil, nil, nil)
	body := []byte(`{"password":"x"}`)
	if out := r.Body("application/json", body); string(out) != string(body) {
		t.Fatalf("got %q", out)
	}
}

func TestBodyWithoutSensitiveFieldsIsReturnedByteForByte(t *testing.T) {
	r := redaction.New(nil, []string{"password"}, nil)
	body := []byte("{ \"b\": 1,\n  \"a\": [1.0, 2] }")
	if out := r.Body("application/json", body); string(out) != string(body) {
		t.Fatalf("body was rewritten: %q", out)
	}
}

func TestPlaceholderBodyDoesNotRetainSecrets(t *testing.T) {
	r := redaction.New(nil, []string{"password", "token"}, nil)
	body := []byte(`{"password":"secret-one","nested":{"token":"secret-two"},"keep":"ok"}`)
	out := r.PlaceholderBody("application/json", body)
	text := string(out)
	for _, secret := range []string{"secret-one", "secret-two"} {
		if strings.Contains(text, secret) {
			t.Fatalf("placeholder body retained %q: %s", secret, text)
		}
	}
	if !strings.Contains(text, redaction.Placeholder("password")) || !strings.Contains(text, redaction.Placeholder("token")) {
		t.Fatalf("placeholder body missing placeholders: %s", text)
	}
}

func TestPlaceholderQueryAndHeaders(t *testing.T) {
	r := redaction.New([]string{"Authorization"}, nil, []string{"token"})
	query := r.PlaceholderQuery("token=abc&page=1")
	if strings.Contains(query, "abc") || !strings.Contains(query, "TOKEN") {
		t.Fatalf("query placeholder = %q", query)
	}
	h := make(http.Header)
	h.Set("Authorization", "Bearer secret")
	out := r.PlaceholderHeaders(h)
	if got := out.Get("Authorization"); got != redaction.Placeholder("Authorization") {
		t.Fatalf("header placeholder = %q", got)
	}
}

func TestResolvePlaceholders(t *testing.T) {
	lookup := func(name string) (string, bool) {
		values := map[string]string{"API_TOKEN": "runtime-value", "SECOND": "second-value"}
		v, ok := values[name]
		return v, ok
	}
	got, err := redaction.ResolvePlaceholders([]byte(`{"token":"{{secret:API_TOKEN}}","other":"{{secret:SECOND}}"}`), lookup)
	if err != nil {
		t.Fatal(err)
	}
	text := string(got)
	for _, secret := range []string{"runtime-value", "second-value"} {
		if !strings.Contains(text, secret) {
			t.Fatalf("resolved text missing secret value: %s", text)
		}
	}
	if strings.Contains(text, "{{secret:") {
		t.Fatalf("resolved text retained placeholder: %s", text)
	}
}

func TestResolvePlaceholdersFailsSafely(t *testing.T) {
	for _, tc := range []struct {
		name   string
		input  string
		lookup func(string) (string, bool)
		want   string
	}{
		{name: "missing", input: "{{secret:MISSING}}", lookup: func(string) (string, bool) { return "", false }, want: "missing runtime secret"},
		{name: "empty", input: "{{secret:EMPTY}}", lookup: func(string) (string, bool) { return "", true }, want: "missing runtime secret"},
		{name: "malformed closing", input: "{{secret:API_TOKEN", lookup: func(string) (string, bool) { return "x", true }, want: "malformed secret placeholder"},
		{name: "malformed name", input: "{{secret:bad-name}}", lookup: func(string) (string, bool) { return "x", true }, want: "malformed secret placeholder"},
	} {
		got, err := redaction.ResolvePlaceholders([]byte(tc.input), tc.lookup)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: got %v, want %q", tc.name, err, tc.want)
		}
		if got != nil {
			t.Fatalf("%s: resolved output returned on error", tc.name)
		}
	}
}
