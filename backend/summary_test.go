package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSummaryMatchesInstalledProvidersOnProviderName(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"extensions":[
			{"name":"percona-postgresql","type":"provider","provider":{"providerName":"provider-percona-postgresql"}},
			{"name":"percona-server-mongodb","type":"provider","provider":{}},
			{"name":"valkey","type":"provider","provider":{"providerName":"provider-valkey"}},
			{"name":"sql-explorer","type":"plugin"}
		]}`))
	}))
	defer hub.Close()

	everest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/clusters/main/providers":
			_, _ = w.Write([]byte(`{"items":[
				{"metadata":{"name":"provider-percona-postgresql","labels":{"app.kubernetes.io/version":"0.2.0"}}},
				{"metadata":{"name":"percona-server-mongodb"}},
				{"metadata":{"name":"valkey"}}
			]}`))
		case "/v1/clusters/main/plugins":
			_, _ = w.Write([]byte(`[{"name":"sql-explorer","version":"1.0.0"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer everest.Close()
	t.Setenv(openeverestURLEnv, everest.URL)
	t.Setenv(legacyURLEnv, "")
	t.Setenv("EVEREST_CLUSTER_NAME", "")

	rec := httptest.NewRecorder()
	makeSummaryHandler(newCatalogCache(hub.URL, time.Minute), newIconInliner())(
		rec, httptest.NewRequest(http.MethodGet, "/api/summary", nil),
	)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var summary summaryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &summary))
	got := map[string]extensionSummary{}
	for _, ext := range summary.Extensions {
		got[ext.Name] = ext
	}

	assert.True(t, got["percona-postgresql"].Installed, "matched on providerName")
	assert.Equal(t, "0.2.0", got["percona-postgresql"].InstalledVersion)
	assert.True(t, got["percona-server-mongodb"].Installed, "no providerName: matched on the entry name")
	assert.False(t, got["valkey"].Installed, "a Provider named like the entry must not match when providerName names another")
	assert.True(t, got["sql-explorer"].Installed, "plugins match on the entry name")
}
