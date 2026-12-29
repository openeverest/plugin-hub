package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testSVG     = "<svg/>"
	testSVGData = "data:image/svg+xml;base64,PHN2Zy8+"
)

func iconServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	serve := func(contentType, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", contentType)
			_, _ = w.Write([]byte(body))
		}
	}
	mux.HandleFunc("/ok.svg", serve("image/svg+xml; charset=utf-8", testSVG))
	mux.HandleFunc("/page.html", serve("text/html", "<html/>"))
	mux.HandleFunc("/huge.png", serve("image/png", strings.Repeat("x", iconMaxBytes+1)))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// The UI must never get a URL: it can load neither external images nor, in an
// <img>, the plugin's own authenticated routes.
func TestCatalogAndSummaryInlineIcons(t *testing.T) {
	srv := iconServer(t)
	index := strings.ReplaceAll(`{
		"extensions": [
			{"name":"ok","icon":"SRV/ok.svg","unknownField":1},
			{"name":"inline","icon":"data:image/png;base64,AA=="},
			{"name":"missing","icon":"SRV/missing.svg"},
			{"name":"not-an-image","icon":"SRV/page.html"},
			{"name":"too-big","icon":"SRV/huge.png"},
			{"name":"relative","icon":"api/icon/abc"},
			{"name":"none"}
		],
		"solutions": [{"name":"stack","icon":"SRV/ok.svg"}]
	}`, "SRV", srv.URL)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(index))
	}))
	t.Cleanup(hub.Close)

	want := map[string]string{"ok": testSVGData, "inline": "data:image/png;base64,AA==", "stack": testSVGData}
	cache := newCatalogCache(hub.URL, time.Minute)
	icons := newIconInliner()
	for name, handler := range map[string]http.HandlerFunc{
		"catalog": makeCatalogHandler(cache, icons),
		"summary": makeSummaryHandler(cache, icons),
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			handler(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			var doc struct {
				Extensions, Solutions []struct{ Name, Icon string }
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
				t.Fatal(err)
			}
			if len(doc.Extensions) != 7 || len(doc.Solutions) != 1 {
				t.Fatalf("got %d extensions and %d solutions", len(doc.Extensions), len(doc.Solutions))
			}
			for _, entry := range append(doc.Extensions, doc.Solutions...) {
				if entry.Icon != want[entry.Name] {
					t.Errorf("%s: icon %.60q, want %q", entry.Name, entry.Icon, want[entry.Name])
				}
			}
			if name == "catalog" && !strings.Contains(rec.Body.String(), `"unknownField":1`) {
				t.Error("catalog lost a field it does not know")
			}
		})
	}
}

func TestInlineDoesNotWaitForSlowUpstream(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-release
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = w.Write([]byte(testSVG))
	}))
	t.Cleanup(srv.Close)
	icons := newIconInliner()
	icons.wait = 10 * time.Millisecond

	if got := icons.inline([]string{srv.URL}); len(got) != 0 {
		t.Fatalf("got %v before the upstream answered", got)
	}
	close(release)
	icons.wait = 5 * time.Second
	if got := icons.inline([]string{srv.URL})[srv.URL]; got != testSVGData {
		t.Fatalf("got %q once the upstream answered", got)
	}
}

func TestInlineKeepsIconWhenRefreshFails(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests.Add(1) > 1 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "image/svg+xml")
		_, _ = w.Write([]byte(testSVG))
	}))
	t.Cleanup(srv.Close)
	icons := newIconInliner()
	icons.inline([]string{srv.URL})

	icons.mu.Lock()
	icon := icons.icons[srv.URL]
	icon.expiresAt = time.Now().Add(-time.Second)
	icons.mu.Unlock()
	icons.inline([]string{srv.URL})
	icons.mu.Lock()
	refreshing := icon.fetching
	icons.mu.Unlock()
	if refreshing != nil {
		<-refreshing
	}

	if got := icons.inline([]string{srv.URL})[srv.URL]; got != testSVGData {
		t.Fatalf("got %q after a failed refresh", got)
	}
	if n := requests.Load(); n != 2 {
		t.Fatalf("got %d requests, want 2: a failed refresh must not be retried at once", n)
	}
}
