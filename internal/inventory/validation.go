package inventory

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"
)

type schema map[string]any

const maxBodyBytes = 100 * 1024

func str(lower, upper int) schema {
	return schema{"type": "string", "minLength": lower, "maxLength": upper}
}
func pattern(lower, upper int, p string) schema {
	s := str(lower, upper)
	s["pattern"] = p
	return s
}
func integer(lower, upper int64) schema {
	return schema{"type": "integer", "minimum": lower, "maximum": upper}
}
func boolean() schema { return schema{"type": "boolean"} }
func enum(values ...string) schema {
	return schema{"type": "string", "enum": values}
}
func uuidSchema() schema {
	return schema{"type": "string", "format": "uuid", "pattern": "^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$"}
}
func array(items schema, lower, upper int) schema {
	return schema{"type": "array", "items": items, "minItems": lower, "maxItems": upper}
}
func object(required []string, props map[string]schema) schema {
	if required == nil {
		required = []string{}
	}
	return schema{"type": "object", "properties": props, "required": required, "additionalProperties": false}
}
func patchObject(props map[string]schema) schema {
	s := object(nil, props)
	s["minProperties"] = 1
	return s
}
func withDefault(s schema, v any) schema {
	s["default"] = v
	return s
}

var regexCache sync.Map

func compiled(p string) *regexp.Regexp {
	if v, ok := regexCache.Load(p); ok {
		return v.(*regexp.Regexp)
	}
	re := regexp.MustCompile(p)
	regexCache.Store(p, re)
	return re
}

func number(v any) float64 {
	switch n := v.(type) {
	case int:
		return float64(n)
	case int64:
		return float64(n)
	case float64:
		return n
	default:
		panic(fmt.Sprintf("unsupported schema number %T", v))
	}
}

// validate checks a decoded value against the subset of JSON Schema used by
// the API. The same schema objects are published in the OpenAPI document.
func validate(s schema, v any, path string, out *[]FieldError) {
	fail := func(msg string) { *out = append(*out, FieldError{Path: path, Message: msg}) }
	switch s["type"] {
	case "string":
		x, ok := v.(string)
		if !ok {
			fail("must be a string")
			return
		}
		n := float64(utf8.RuneCountInString(x))
		if m, ok := s["minLength"]; ok && n < number(m) {
			fail(fmt.Sprintf("must contain at least %v characters", m))
		}
		if m, ok := s["maxLength"]; ok && n > number(m) {
			fail(fmt.Sprintf("must contain at most %v characters", m))
		}
		if p, ok := s["pattern"].(string); ok && !compiled(p).MatchString(x) {
			fail("has an invalid format")
		}
		if strings.ContainsRune(x, 0) {
			fail("must not contain NUL characters")
		}
		if b, _ := s["x-nonblank"].(bool); b {
			if strings.TrimSpace(x) == "" {
				fail("must not be blank")
			}
		}
		if e, ok := s["enum"].([]string); ok && !slices.Contains(e, x) {
			fail("must be one of: " + strings.Join(e, ", "))
		}
	case "integer":
		var f float64
		switch x := v.(type) {
		case json.Number:
			var err error
			f, err = strconv.ParseFloat(string(x), 64)
			if err != nil {
				fail("must be an integer")
				return
			}
		default:
			fail("must be an integer")
			return
		}
		if math.IsNaN(f) || math.IsInf(f, 0) || math.Trunc(f) != f {
			fail("must be an integer")
			return
		}
		// Reject fractional values hidden by floating point rounding.
		if !compiled("^-?(0|[1-9][0-9]*)$").MatchString(string(v.(json.Number))) {
			fail("must be an integer written without a fraction or exponent")
			return
		}
		if m, ok := s["minimum"]; ok && f < number(m) {
			fail(fmt.Sprintf("must be at least %v", m))
		}
		if m, ok := s["maximum"]; ok && f > number(m) {
			fail(fmt.Sprintf("must be at most %v", m))
		}
	case "boolean":
		if _, ok := v.(bool); !ok {
			fail("must be a boolean")
		}
	case "array":
		a, ok := v.([]any)
		if !ok {
			fail("must be an array")
			return
		}
		if m, ok := s["minItems"]; ok && float64(len(a)) < number(m) {
			fail(fmt.Sprintf("must contain at least %v items", m))
		}
		if m, ok := s["maxItems"]; ok && float64(len(a)) > number(m) {
			fail(fmt.Sprintf("must contain at most %v items", m))
			return
		}
		for i, item := range a {
			validate(s["items"].(schema), item, fmt.Sprintf("%s[%d]", path, i), out)
		}
	case "object":
		o, ok := v.(map[string]any)
		if !ok {
			fail("must be an object")
			return
		}
		props := s["properties"].(map[string]schema)
		for _, k := range s["required"].([]string) {
			if _, ok := o[k]; !ok {
				*out = append(*out, FieldError{Path: childPath(path, k), Message: "is required"})
			}
		}
		if m, ok := s["minProperties"]; ok && float64(len(o)) < number(m) {
			fail(fmt.Sprintf("must contain at least %v fields", m))
		}
		keys := make([]string, 0, len(o))
		for k := range o {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			ps, ok := props[k]
			if !ok {
				*out = append(*out, FieldError{Path: childPath(path, k), Message: "is not a recognized field"})
				continue
			}
			validate(ps, o[k], childPath(path, k), out)
		}
	default:
		panic(fmt.Sprintf("unsupported schema type %v", s["type"]))
	}
}

func text(lower, upper int) schema {
	s := str(lower, upper)
	s["x-nonblank"] = true
	return s
}

func childPath(parent, key string) string {
	if parent == "" || parent == "body" {
		return key
	}
	return parent + "." + key
}

type rawBody struct {
	data   []byte
	fields map[string]any
}

func readBody(w http.ResponseWriter, r *http.Request) (rawBody, error) {
	ct := r.Header.Get("Content-Type")
	mt, params, err := mime.ParseMediaType(ct)
	if err != nil || mt != "application/json" || (params["charset"] != "" && !strings.EqualFold(params["charset"], "utf-8")) {
		return rawBody{}, problem(http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return rawBody{}, problem(http.StatusRequestEntityTooLarge, "payload_too_large", "The request body exceeds 100 KB")
		}
		return rawBody{}, badRequest("Could not read the request body")
	}
	if !utf8.Valid(data) || !json.Valid(data) {
		return rawBody{}, badRequest("The request body must be valid JSON")
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := checkDuplicates(dec); err != nil {
		return rawBody{}, badRequest(err.Error())
	}
	dec = json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return rawBody{}, badRequest("The request body must be valid JSON")
	}
	o, _ := v.(map[string]any)
	return rawBody{data: data, fields: o}, nil
}

func checkDuplicates(dec *json.Decoder) error {
	tok, err := dec.Token()
	if err != nil {
		return errors.New("the request body must be valid JSON")
	}
	d, ok := tok.(json.Delim)
	if !ok {
		return nil
	}
	switch d {
	case '{':
		seen := map[string]bool{}
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				return errors.New("the request body must be valid JSON")
			}
			key, _ := k.(string)
			if seen[key] {
				return errors.New("the request body contains a duplicate field")
			}
			seen[key] = true
			if err := checkDuplicates(dec); err != nil {
				return err
			}
		}
	case '[':
		for dec.More() {
			if err := checkDuplicates(dec); err != nil {
				return err
			}
		}
	}
	_, err = dec.Token()
	return err
}

// decode merges a validated body or patch onto dst.
func decode(ctxBody rawBody, dst any) error {
	if err := json.Unmarshal(ctxBody.data, dst); err != nil {
		return badRequest("The request body could not be decoded")
	}
	return nil
}
