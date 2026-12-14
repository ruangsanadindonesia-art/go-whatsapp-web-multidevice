// Package csai describes the client GOWA uses to reach the hermes-cs-bridge
// settings API (the /cs-ai page) on behalf of the MCP tools.
package csai

import (
	"context"
	"encoding/json"
)

// IAdminClient calls the bridge settings API as the MCP source. Every call is
// tagged so the bridge keeps MCP changes in a draft that an admin applies on
// the /cs-ai page.
type IAdminClient interface {
	// Call sends a JSON request to a path under /cs-ai/ (e.g. "api/draft")
	// and returns the response body. body may be nil.
	Call(ctx context.Context, method, path string, body any) (json.RawMessage, error)
	// Text is Call for endpoints that answer with plain text.
	Text(ctx context.Context, path string) (string, error)
	// UploadDraftImage downloads a public image and adds it to the draft
	// gallery under code.
	UploadDraftImage(ctx context.Context, code, imageURL, description, caption string) (json.RawMessage, error)
}
