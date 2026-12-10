package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestRewriteCatalogBodyRewritesSolutionIcons(t *testing.T) {
	proxy := newIconProxy()
	body := []byte(`{
		"extensions": [{"name":"one","icon":"https://example.test/extension.svg"}],
		"solutions": [{"name":"stack","icon":"https://example.test/solution.svg"}]
	}`)

	rewritten := proxy.rewriteCatalogBody(body)
	var doc struct {
		Extensions []struct {
			Icon string `json:"icon"`
		} `json:"extensions"`
		Solutions []struct {
			Icon string `json:"icon"`
		} `json:"solutions"`
	}
	if err := json.Unmarshal(rewritten, &doc); err != nil {
		t.Fatalf("decode rewritten catalog: %v", err)
	}
	if got := doc.Extensions[0].Icon; !strings.HasPrefix(got, "api/icon/") {
		t.Fatalf("extension icon was not proxied: %q", got)
	}
	if got := doc.Solutions[0].Icon; !strings.HasPrefix(got, "api/icon/") {
		t.Fatalf("solution icon was not proxied: %q", got)
	}
}
