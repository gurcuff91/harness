package providers

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/gurcuff91/harness/types"
)

// The two seams the golden tests go through; after the refactor they point at
// the shared dialect with Codex's options.
func codexBodyForGolden(req *types.Request) ([]byte, error) {
	r, err := buildCodexRequest(req, "sess-1")
	if err != nil {
		return nil, err
	}
	return json.MarshalIndent(r, "", "  ")
}

func codexParseForGolden(ctx context.Context, body *strings.Reader, cb types.StreamCallback) (*types.Response, error) {
	return parseCodexStream(ctx, body, cb)
}
