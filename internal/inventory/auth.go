package inventory

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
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

	ExternalID      *string // identity.externalId, nil when the key has no identity.
	MetaWorkspaceID *string // source.key.meta.workspaceId, nil when it is not set.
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

// optionalString reads parent[object][field]. It returns nil when either is
// absent, and false when the object or field has the wrong type.
func optionalString(parent map[string]any, object, field string) (*string, bool) {
	raw, present := parent[object]
	if !present {
		return nil, true
	}
	o, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	v, present := o[field]
	if !present {
		return nil, true
	}
	s, ok := v.(string)
	return &s, ok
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
	externalID, ok1 := optionalString(body, "identity", "externalId")
	if externalID != nil && *externalID == "" {
		ok1 = false
	}
	metaWorkspaceID, ok2 := optionalString(key, "meta", "workspaceId")
	if !ok1 || !ok2 {
		return Principal{}, bad
	}
	return Principal{ExternalID: externalID, MetaWorkspaceID: metaWorkspaceID, Subject: subject, KeyID: keyID, KeySpaceID: keySpaceID, Roles: roles, Permissions: perms}, nil
}

// authenticateKey returns the caller for an API request under /v1/. It fails
// closed: without the header that the Unkey Key Auth policy adds, the request is
// rejected. Session cookies are never read here.
func (s *Server) authenticateKey(r *http.Request, permission string) (caller, error) {
	values := r.Header.Values("X-Unkey-Principal")
	if len(values) == 0 {
		return caller{}, unauthorized("X-Unkey-Principal is missing")
	}
	if len(values) != 1 {
		return caller{}, unauthorized("X-Unkey-Principal is malformed")
	}
	p, err := parsePrincipal(values[0])
	if err != nil {
		return caller{}, err
	}
	if !slices.Contains(p.Permissions, permission) {
		return caller{}, problem(http.StatusForbidden, "forbidden", "Missing permission "+permission)
	}
	workspaceID, err := p.workspaceID()
	if err != nil {
		return caller{}, err
	}
	exists, err := workspaceExists(r.Context(), s.db, workspaceID)
	if err != nil {
		return caller{}, err
	}
	if !exists {
		return caller{}, workspaceForbidden("The API key's workspace does not exist")
	}
	actor := p.Subject
	if p.ExternalID != nil {
		// The subject is the workspace ID here, which doesn't say who made a change.
		actor = p.KeyID
	}
	return caller{workspaceID: workspaceID, actor: actor, scope: []string{"key", p.KeySpaceID, p.Subject}}, nil
}

func workspaceForbidden(detail string) *Problem {
	return problem(http.StatusForbidden, "workspace_forbidden", detail)
}

// workspaceID returns the workspace that the API key was issued for: the external
// ID of its Unkey identity, or workspaceId in its metadata. There is no default.
// A key that names no workspace, or two different ones, is rejected.
func (p Principal) workspaceID() (string, error) {
	var id string
	for _, v := range []*string{p.ExternalID, p.MetaWorkspaceID} {
		if v == nil {
			continue
		}
		if !compiled(uuidSchema()["pattern"].(string)).MatchString(*v) {
			return "", workspaceForbidden("The API key's external ID or meta.workspaceId is not a workspace ID")
		}
		next := strings.ToLower(*v)
		if id != "" && id != next {
			return "", workspaceForbidden("The API key's external ID and meta.workspaceId name different workspaces")
		}
		id = next
	}
	if id == "" {
		return "", workspaceForbidden("The API key has no workspace. Set its external ID or meta.workspaceId to a workspace ID")
	}
	return id, nil
}

func workspaceExists(ctx context.Context, db queryer, id string) (bool, error) {
	var exists bool
	err := db.QueryRow(ctx, "SELECT EXISTS (SELECT FROM workspaces WHERE id = $1::uuid)", id).Scan(&exists)
	return exists, err
}
