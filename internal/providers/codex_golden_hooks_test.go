package providers

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	llm "github.com/gurcuff91/harness/internal/providers/llm"
	"github.com/gurcuff91/harness/types"
)

// The two seams the golden tests go through: the shared Responses dialect with
// Codex's own options (the same bytes and results Codex produced before the
// dialect was moved out of codex_oauth.go).
func codexBodyForGolden(req *types.Request) ([]byte, error) {
	b, err := llm.ResponsesBody(codexResponsesRequest(req, "sess-1"))
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, b, "", "  "); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

func codexParseForGolden(ctx context.Context, body *strings.Reader, cb types.StreamCallback) (*types.Response, error) {
	return llm.ParseResponsesStream(ctx, body, "codex-oauth", cb)
}
