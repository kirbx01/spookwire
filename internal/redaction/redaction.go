package redaction

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
)

const Mask = "[REDACTED]"

const PlaceholderPrefix = "{{secret:"

func Placeholder(name string) string {
	name = strings.ToUpper(strings.TrimSpace(name))
	name = strings.NewReplacer("-", "_", " ", "_", ".", "_").Replace(name)
	if name == "" {
		name = "VALUE"
	}
	return PlaceholderPrefix + name + "}}"
}

var (
	DefaultHeaders = []string{"Authorization", "Proxy-Authorization", "Cookie", "Set-Cookie", "X-Api-Key", "X-Auth-Token"}
	DefaultFields  = []string{"password", "passwd", "secret", "token", "access_token", "refresh_token", "id_token", "api_key", "apikey", "client_secret", "authorization"}
	DefaultQuery   = []string{"token", "access_token", "api_key", "apikey", "key", "signature", "password"}
)

type Redactor struct {
	headers map[string]struct{}
	fields  map[string]struct{}
	query   map[string]struct{}
}

func New(headers, fields, query []string) *Redactor {
	return &Redactor{headers: toSet(headers), fields: toSet(fields), query: toSet(query)}
}

func Default() *Redactor {
	return New(DefaultHeaders, DefaultFields, DefaultQuery)
}

func toSet(items []string) map[string]struct{} {
	set := make(map[string]struct{}, len(items))
	for _, item := range items {
		item = strings.ToLower(strings.TrimSpace(item))
		if item != "" {
			set[item] = struct{}{}
		}
	}
	return set
}

func (r *Redactor) IsSensitiveHeader(name string) bool {
	_, ok := r.headers[strings.ToLower(name)]
	return ok
}

func (r *Redactor) Headers(h http.Header) http.Header {
	out := make(http.Header, len(h))
	for name, values := range h {
		copied := make([]string, len(values))
		if r.IsSensitiveHeader(name) {
			for i := range copied {
				copied[i] = Mask
			}
		} else {
			copy(copied, values)
		}
		out[name] = copied
	}
	return out
}

func (r *Redactor) Query(raw string) string {
	if raw == "" || len(r.query) == 0 {
		return raw
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return Mask
	}
	changed := false
	for key, vs := range values {
		if _, ok := r.query[strings.ToLower(key)]; ok {
			for i := range vs {
				vs[i] = Mask
			}
			changed = true
		}
	}
	if !changed {
		return raw
	}
	return values.Encode()
}

func (r *Redactor) Body(contentType string, body []byte) []byte {
	if len(body) == 0 || len(r.fields) == 0 {
		return body
	}
	mt := mediaType(contentType)
	jsonType := isJSONType(mt)
	if jsonType || looksJSON(body) {
		value, err := decode(body)
		if err != nil {
			return []byte(Mask)
		}
		if !r.redactValue(value) {
			return body
		}
		out, err := encode(value)
		if err != nil {
			return []byte(Mask)
		}
		return out
	}
	if mt == "application/x-www-form-urlencoded" {
		values, err := url.ParseQuery(string(body))
		if err != nil {
			return []byte(Mask)
		}
		for key, vs := range values {
			if _, ok := r.fields[strings.ToLower(key)]; ok {
				for i := range vs {
					vs[i] = Mask
				}
			}
		}
		return []byte(values.Encode())
	}
	return body
}

func (r *Redactor) redactValue(v any) bool {
	changed := false
	switch t := v.(type) {
	case map[string]any:
		for key, child := range t {
			if _, ok := r.fields[strings.ToLower(key)]; ok {
				t[key] = Mask
				changed = true
				continue
			}
			if r.redactValue(child) {
				changed = true
			}
		}
	case []any:
		for _, child := range t {
			if r.redactValue(child) {
				changed = true
			}
		}
	}
	return changed
}

func mediaType(contentType string) string {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		mt = strings.ToLower(strings.TrimSpace(strings.SplitN(contentType, ";", 2)[0]))
	}
	return mt
}

func isJSONType(mt string) bool {
	return mt == "application/json" || strings.HasSuffix(mt, "/json") || strings.HasSuffix(mt, "+json")
}

func looksJSON(body []byte) bool {
	trimmed := bytes.TrimLeft(body, " \t\r\n")
	return len(trimmed) > 0 && (trimmed[0] == '{' || trimmed[0] == '[')
}

func decode(body []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after JSON value")
	}
	return v, nil
}

func encode(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func (r *Redactor) PlaceholderHeaders(h http.Header) http.Header {
	out := make(http.Header, len(h))
	for name, values := range h {
		copied := make([]string, len(values))
		if r.IsSensitiveHeader(name) {
			for i := range copied {
				copied[i] = Placeholder(name)
			}
		} else {
			copy(copied, values)
		}
		out[name] = copied
	}
	return out
}

func (r *Redactor) PlaceholderQuery(raw string) string {
	if raw == "" || len(r.query) == 0 {
		return raw
	}
	values, err := url.ParseQuery(raw)
	if err != nil {
		return Placeholder("QUERY")
	}
	for key, vs := range values {
		if _, ok := r.query[strings.ToLower(key)]; ok {
			for i := range vs {
				vs[i] = Placeholder(key)
			}
		}
	}
	return values.Encode()
}

func (r *Redactor) PlaceholderBody(contentType string, body []byte) []byte {
	if len(body) == 0 || len(r.fields) == 0 {
		return body
	}
	mt := mediaType(contentType)
	if isJSONType(mt) || looksJSON(body) {
		value, err := decode(body)
		if err != nil {
			return []byte(Mask)
		}
		if !r.placeholderValue(value) {
			return body
		}
		out, err := encode(value)
		if err != nil {
			return []byte(Mask)
		}
		return out
	}
	if mt == "application/x-www-form-urlencoded" {
		values, err := url.ParseQuery(string(body))
		if err != nil {
			return []byte(Mask)
		}
		for key, vs := range values {
			if _, ok := r.fields[strings.ToLower(key)]; ok {
				for i := range vs {
					vs[i] = Placeholder(key)
				}
			}
		}
		return []byte(values.Encode())
	}
	return body
}

func (r *Redactor) placeholderValue(v any) bool {
	changed := false
	switch t := v.(type) {
	case map[string]any:
		for key, child := range t {
			if _, ok := r.fields[strings.ToLower(key)]; ok {
				t[key] = Placeholder(key)
				changed = true
				continue
			}
			if r.placeholderValue(child) {
				changed = true
			}
		}
	case []any:
		for _, child := range t {
			if r.placeholderValue(child) {
				changed = true
			}
		}
	}
	return changed
}

func ResolvePlaceholders(input []byte, lookup func(string) (string, bool)) ([]byte, error) {
	if lookup == nil {
		lookup = func(string) (string, bool) { return "", false }
	}
	text := string(input)
	var out strings.Builder
	for pos := 0; pos < len(text); {
		startRel := strings.Index(text[pos:], PlaceholderPrefix)
		if startRel < 0 {
			out.WriteString(text[pos:])
			break
		}
		start := pos + startRel
		out.WriteString(text[pos:start])
		endRel := strings.Index(text[start+len(PlaceholderPrefix):], "}}")
		if endRel < 0 {
			return nil, errors.New("malformed secret placeholder: missing closing braces")
		}
		end := start + len(PlaceholderPrefix) + endRel
		name := strings.TrimSpace(text[start+len(PlaceholderPrefix) : end])
		if name == "" {
			return nil, errors.New("malformed secret placeholder: empty name")
		}
		for _, c := range name {
			if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
				return nil, errors.New("malformed secret placeholder: invalid name")
			}
		}
		value, ok := lookup(name)
		if !ok || value == "" {
			return nil, fmt.Errorf("missing runtime secret %q", name)
		}
		out.WriteString(value)
		pos = end + 2
	}
	return []byte(out.String()), nil
}
