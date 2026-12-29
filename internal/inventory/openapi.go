package inventory

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"
)

func responseSchema(t reflect.Type, components map[string]any) any {
	if t == reflect.TypeFor[time.Time]() {
		return schema{"type": "string", "format": "date-time"}
	}
	switch t.Kind() {
	case reflect.Pointer:
		return map[string]any{"anyOf": []any{responseSchema(t.Elem(), components), schema{"type": "null"}}}
	case reflect.Slice:
		return schema{"type": "array", "items": responseSchema(t.Elem(), components)}
	case reflect.String:
		return schema{"type": "string"}
	case reflect.Bool:
		return schema{"type": "boolean"}
	case reflect.Int, reflect.Int64:
		return schema{"type": "integer", "format": "int64"}
	case reflect.Struct:
		name := t.Name()
		// Generic page types need distinct component names.
		if strings.Contains(name, "[") {
			name = name[:strings.Index(name, "[")] + t.Field(0).Type.Elem().Name()
		}
		ref := map[string]string{"$ref": "#/components/schemas/" + name}
		if _, exists := components[name]; exists {
			return ref
		}
		components[name] = schema{}
		props := map[string]any{}
		required := []string{}
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			tag := strings.Split(f.Tag.Get("json"), ",")[0]
			if !f.IsExported() || tag == "-" || tag == "" {
				continue
			}
			props[tag] = responseSchema(f.Type, components)
			required = append(required, tag)
		}
		components[name] = schema{"type": "object", "properties": props, "required": required}
		return ref
	default:
		panic(fmt.Sprintf("unsupported response type %s", t))
	}
}

func (s *Server) buildOpenAPI() ([]byte, error) {
	components := map[string]any{}
	paths := map[string]any{}
	jsonContent := func(sc any) any {
		return map[string]any{"application/json": map[string]any{"schema": sc}}
	}
	add := func(path, method string, op map[string]any) {
		if _, exists := paths[path]; !exists {
			paths[path] = map[string]any{}
		}
		paths[path].(map[string]any)[strings.ToLower(method)] = op
	}
	for _, rt := range s.routes {
		params := []any{}
		if strings.Contains(rt.path, "{id}") {
			params = append(params, map[string]any{"name": "id", "in": "path", "required": true, "schema": uuidSchema()})
		}
		for _, p := range rt.query {
			params = append(params, map[string]any{"name": p.name, "in": "query", "required": false, "description": p.description, "schema": p.schema})
		}
		if rt.idempotent {
			params = append(params, map[string]any{
				"name": "Idempotency-Key", "in": "header", "required": false,
				"description": "Retry a request safely. The same caller and key return the original successful response.",
				"schema":      pattern(1, 128, "^[A-Za-z0-9._:-]{1,128}$"),
			})
		}
		success := map[string]any{"description": http.StatusText(rt.status)}
		switch {
		case rt.status == 204:
		case rt.response == nil:
			success["content"] = map[string]any{"text/csv": map[string]any{"schema": schema{"type": "string"}}}
		default:
			success["content"] = jsonContent(responseSchema(reflect.TypeOf(rt.response), components))
		}
		responses := map[string]any{strconv.Itoa(rt.status): success}
		for _, code := range []int{400, 401, 403, 404, 409, 413, 415, 422, 500, 503} {
			responses[strconv.Itoa(code)] = map[string]any{"$ref": "#/components/responses/Error" + strconv.Itoa(code)}
		}
		op := map[string]any{
			"operationId": rt.operationID,
			"summary":     rt.summary,
			"description": "Requires the " + rt.permission + " permission.",
			"tags":        []string{rt.tag},
			"security":    []any{map[string]any{"bearerAuth": []string{}}},
			"parameters":  params,
			"responses":   responses,
		}
		if rt.input != nil {
			op["requestBody"] = map[string]any{"required": true, "content": jsonContent(rt.input)}
		}
		add("/v1"+rt.path, rt.method, op)
	}
	public := func(path, id, summary string, content any) {
		add(path, "GET", map[string]any{
			"operationId": id, "summary": summary, "tags": []string{"Meta"}, "security": []any{},
			"responses": map[string]any{"200": map[string]any{"description": "OK", "content": content}},
		})
	}
	public("/healthz", "health", "Process health and database status", jsonContent(responseSchema(reflect.TypeFor[Health](), components)))
	public("/", "dashboard", "Stockroom dashboard", map[string]any{"text/html": map[string]any{"schema": schema{"type": "string"}}})
	sharedErrors := map[string]any{}
	for _, code := range []int{400, 401, 403, 404, 409, 413, 415, 422, 500, 503} {
		sharedErrors["Error"+strconv.Itoa(code)] = map[string]any{
			"description": http.StatusText(code),
			"content": map[string]any{"application/problem+json": map[string]any{
				"schema": responseSchema(reflect.TypeFor[ProblemBody](), components),
			}},
		}
	}
	doc := map[string]any{
		"openapi": "3.1.0",
		"info": map[string]any{
			"title":       "Stockroom Inventory API",
			"version":     Version,
			"description": "Products, warehouses, stock transfers, and order reservations. All prices are in US cents. The Unkey gateway verifies API keys. Each key reads and changes one workspace, named by its external ID or meta.workspaceId.",
		},
		"paths": paths,
		"components": map[string]any{
			"schemas":         components,
			"responses":       sharedErrors,
			"securitySchemes": map[string]any{"bearerAuth": map[string]any{"type": "http", "scheme": "bearer", "description": "An Unkey API key verified by the gateway."}},
		},
	}
	b, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
