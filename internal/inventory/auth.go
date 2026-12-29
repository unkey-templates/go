package inventory

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
)

// PermRead and PermWrite are the Unkey permissions required by the API.
const (
	PermRead  = "inventory.read"
	PermWrite = "inventory.write"
)

// Principal is the caller verified by the Unkey gateway.
type Principal struct {
	Subject     string
	KeyID       string
	KeySpaceID  string
	Roles       []string
	Permissions []string
}

type principalKey struct{}

func principalFrom(ctx context.Context) Principal {
	p, _ := ctx.Value(principalKey{}).(Principal)
	return p
}

func stringList(v any, present bool) ([]string, bool) {
	if !present {
		return []string{}, true
	}
	a, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(a))
	for _, item := range a {
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

func parsePrincipal(raw string) (Principal, error) {
	bad := unauthorized("X-Unkey-Principal is malformed")
	if len(raw) > 16384 {
		return Principal{}, bad
	}
	var body map[string]any
	if err := json.NewDecoder(bytes.NewBufferString(raw)).Decode(&body); err != nil || body == nil || !json.Valid([]byte(raw)) {
		return Principal{}, bad
	}
	version, _ := body["version"].(string)
	subject, _ := body["subject"].(string)
	source, _ := body["source"].(map[string]any)
	key, _ := source["key"].(map[string]any)
	keyID, _ := key["keyId"].(string)
	keySpaceID, _ := key["keySpaceId"].(string)
	if version != "v1" || subject == "" || keyID == "" || keySpaceID == "" {
		return Principal{}, bad
	}
	if t, ok := body["type"]; ok && t != "API_KEY" {
		return Principal{}, bad
	}
	if n, ok := key["name"]; ok && n != nil {
		if _, ok := n.(string); !ok {
			return Principal{}, bad
		}
	}
	rv, rp := key["roles"]
	pv, pp := key["permissions"]
	roles, ok1 := stringList(rv, rp)
	perms, ok2 := stringList(pv, pp)
	if !ok1 || !ok2 {
		return Principal{}, bad
	}
	return Principal{Subject: subject, KeyID: keyID, KeySpaceID: keySpaceID, Roles: roles, Permissions: perms}, nil
}

func authenticate(r *http.Request, permission string) (Principal, error) {
	values := r.Header.Values("X-Unkey-Principal")
	if len(values) == 0 {
		return Principal{}, unauthorized("X-Unkey-Principal is missing")
	}
	if len(values) != 1 {
		return Principal{}, unauthorized("X-Unkey-Principal is malformed")
	}
	p, err := parsePrincipal(values[0])
	if err != nil {
		return Principal{}, err
	}
	if !slices.Contains(p.Permissions, permission) {
		return Principal{}, problem(http.StatusForbidden, "forbidden", "Missing permission "+permission)
	}
	return p, nil
}
