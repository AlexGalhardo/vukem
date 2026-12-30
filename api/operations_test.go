package api_test

import (
	"encoding/json"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/AlexGalhardo/vukem/api"
	"github.com/AlexGalhardo/vukem/openapi"
	"github.com/AlexGalhardo/vukem/router"
	"github.com/AlexGalhardo/vukem/web"
)

func TestOperationsAndOpenAPIExtensions(t *testing.T) {
	t.Parallel()

	type in struct {
		Text string `json:"text"`
	}
	type out struct {
		OK bool `json:"ok"`
	}

	r := router.New(nil)
	api.Register(r, "POST /api/v1/tools/qr", api.Op{
		Name:      "tools.qr",
		Summary:   "Generate QR code",
		Scopes:    []string{"qr:write"},
		Offline:   true,
		MCPExpose: true,
	}, func(_ *web.Ctx, _ in) (out, error) {
		return out{OK: true}, nil
	})
	r.Get("/health", func(c *web.Ctx) error { return c.String(200, "ok") })

	ops := api.Operations(r)
	if len(ops) != 1 {
		t.Fatalf("Operations() len = %d, want 1", len(ops))
	}
	if diff := cmp.Diff([]string{"qr:write"}, ops[0].Scopes); diff != "" {
		t.Errorf("Scopes (-want +got):\n%s", diff)
	}
	if !ops[0].Offline || !ops[0].MCPExpose {
		t.Errorf("Offline=%v MCPExpose=%v, want true/true", ops[0].Offline, ops[0].MCPExpose)
	}

	doc, err := openapi.Build(r.Routes(), openapi.Info{Title: "Test", Version: "1.0.0", PathPrefix: "/api"})
	if err != nil {
		t.Fatalf("openapi.Build() = %v", err)
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		t.Fatalf("json.Marshal(doc) = %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(doc) = %v", err)
	}

	paths := decoded["paths"].(map[string]any)
	post := paths["/api/v1/tools/qr"].(map[string]any)["post"].(map[string]any)
	if got := post["x-offline"]; got != true {
		t.Errorf("x-offline = %v, want true", got)
	}
	if got := post["x-mcp-expose"]; got != true {
		t.Errorf("x-mcp-expose = %v, want true", got)
	}
	if diff := cmp.Diff([]any{"qr:write"}, post["x-scopes"]); diff != "" {
		t.Errorf("x-scopes (-want +got):\n%s", diff)
	}
}
