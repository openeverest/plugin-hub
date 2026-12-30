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
	t.Setenv("OPENEVEREST_CLUSTER_NAME", "")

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

// A cluster still running a provider release from before the Provider rename
// (openeverest/openeverest#4189) lists the Provider as provider-<x> while the
// index already calls it <x>.
func TestSummaryMatchesProvidersUnderTheirPreRenameName(t *testing.T) {
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"extensions":[
			{"name":"percona-postgresql","type":"provider","provider":{"providerName":"percona-postgresql"}},
			{"name":"cassandra","type":"provider","provider":{"providerName":"cassandra"}},
			{"name":"seaweedfs","type":"provider","provider":{"providerName":"seaweedfs"}},
			{"name":"audit","type":"plugin"}
		]}`))
	}))
	defer hub.Close()

	everest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/clusters/main/providers":
			// cassandra is mid-upgrade: the new release created its Provider
			// and Helm has not deleted the old one yet.
			_, _ = w.Write([]byte(`{"items":[
				{"metadata":{"name":"provider-percona-postgresql","labels":{"app.kubernetes.io/version":"0.2.0"}}},
				{"metadata":{"name":"provider-cassandra","labels":{"app.kubernetes.io/version":"0.2.0"}}},
				{"metadata":{"name":"cassandra","labels":{"app.kubernetes.io/version":"0.3.0"}}},
				{"metadata":{"name":"everest-seaweedfs"}}
			]}`))
		case "/v1/clusters/main/plugins":
			_, _ = w.Write([]byte(`[{"name":"provider-audit","version":"1.0.0"}]`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer everest.Close()
	t.Setenv(openeverestURLEnv, everest.URL)
	t.Setenv("OPENEVEREST_CLUSTER_NAME", "")

	rec := httptest.NewRecorder()
	makeSummaryHandler(newCatalogCache(hub.URL, time.Minute), newIconInliner())(
		rec, httptest.NewRequest(http.MethodGet, "/api/summary", nil),
	)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var summary summaryResponse
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &summary))
	require.Len(t, summary.Extensions, 4, "one entry per catalog entry, whatever the cluster lists")
	got := map[string]extensionSummary{}
	for _, ext := range summary.Extensions {
		got[ext.Name] = ext
	}

	assert.True(t, got["percona-postgresql"].Installed, "matched on the pre-rename name")
	assert.Equal(t, "0.2.0", got["percona-postgresql"].InstalledVersion, "the old release's version, so an upgrade is offered")
	assert.True(t, got["cassandra"].Installed)
	assert.Equal(t, "0.3.0", got["cassandra"].InstalledVersion, "the new name wins while both exist")
	assert.False(t, got["seaweedfs"].Installed, "provider-<name> is the only legacy form")
	assert.False(t, got["audit"].Installed, "plugins have no legacy form")
}

func TestProviderNames(t *testing.T) {
	assert.Equal(t, []string{"cassandra", "provider-cassandra"}, providerNames("cassandra"))
	assert.Equal(t, []string{"provider-cassandra"}, providerNames("provider-cassandra"),
		"an index that still gives the old name has no older form")
	assert.Equal(t, []string{""}, providerNames(""))
}
