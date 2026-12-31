package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/engine"
	"sigs.k8s.io/yaml"

	extv1 "github.com/openeverest/openeverest/api/v2/extensions/v1"
)

// corePermissions is the RBAC permission core checks for each call the
// backend makes with the delegated user token, as core's
// internal/rbac/requirements.gen.go has them: listProviders and listPlugins
// need read on providers and on plugins, and the createPlugin self-access
// review answers for create on plugins. Core narrows the delegated token to
// the Plugin CR's declared permissions, so a call missing from them is
// denied, and a list it serves comes back empty.
var corePermissions = map[string]extv1.PluginPermission{
	"GET /v1/clusters/{cluster}/providers":      {Verb: "read", Resource: "providers"},
	"GET /v1/clusters/{cluster}/plugins":        {Verb: "read", Resource: "plugins"},
	"POST /v1/self-access-reviews createPlugin": {Verb: "create", Resource: "plugins"},
}

// recordingCore is a fake core that records the calls the backend makes to
// it, by the core route each one hits.
func recordingCore(t *testing.T) (url string, calls func() []string) {
	t.Helper()
	var (
		mu  sync.Mutex
		got []string
	)
	record := func(call string) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, call)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/clusters/{cluster}/providers", func(w http.ResponseWriter, r *http.Request) {
		record(r.Pattern)
		_, _ = w.Write([]byte(`{"items":[]}`))
	})
	mux.HandleFunc("GET /v1/clusters/{cluster}/plugins", func(w http.ResponseWriter, r *http.Request) {
		record(r.Pattern)
		_, _ = w.Write([]byte(`[]`))
	})
	mux.HandleFunc("POST /v1/self-access-reviews", func(w http.ResponseWriter, r *http.Request) {
		var review struct {
			Items []selfAccessReviewItem `json:"items"`
		}
		if err := json.NewDecoder(r.Body).Decode(&review); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		for _, item := range review.Items {
			record(r.Pattern + " " + item.Operation)
		}
		_, _ = w.Write([]byte(reviewScope("all")))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		record(r.Method + " " + r.URL.Path)
		http.NotFound(w, r)
	})
	core := httptest.NewServer(mux)
	t.Cleanup(core.Close)
	return core.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

// renderPluginCR renders the chart's Plugin CR with its default values.
func renderPluginCR(t *testing.T) extv1.Plugin {
	t.Helper()
	ch, err := loader.Load("../charts/plugin-hub")
	require.NoError(t, err)
	values, err := chartutil.ToRenderValues(ch, map[string]any{}, chartutil.ReleaseOptions{
		Name: "openeverest", Namespace: "openeverest-system", IsInstall: true,
	}, chartutil.DefaultCapabilities)
	require.NoError(t, err)
	rendered, err := engine.Render(ch, values)
	require.NoError(t, err)
	manifest, ok := rendered["plugin-hub/templates/plugin-cr.yaml"]
	require.True(t, ok, "the chart renders no Plugin CR")

	var plugin extv1.Plugin
	require.NoError(t, yaml.UnmarshalStrict([]byte(manifest), &plugin))
	require.Equal(t, "Plugin", plugin.Kind)
	return plugin
}

// The Plugin CR must declare exactly the permissions of the core calls the
// backend makes with the delegated token: one missing empties the installed
// list (#73), one extra widens what the token may do for nothing.
func TestPluginCRDeclaresTheDelegatedCallsTheBackendMakes(t *testing.T) {
	url, calls := recordingCore(t)
	setCoreEnv(t, url, "", "openeverest-system")
	auth := "Bearer " + testJWT("admin")

	_, err := fetchInstalled(openeverestURL(), clusterName(), auth)
	require.NoError(t, err)
	caller, err := resolveCaller(auth)
	require.NoError(t, err)
	require.True(t, caller.canAdmin)

	var want []extv1.PluginPermission
	seen := map[extv1.PluginPermission]bool{}
	for _, call := range calls() {
		perm, ok := corePermissions[call]
		require.True(t, ok, "the backend calls %s: add the permission core checks for it to "+
			"corePermissions and to the chart's Plugin CR", call)
		if !seen[perm] {
			seen[perm] = true
			want = append(want, perm)
		}
	}
	require.Len(t, want, len(corePermissions), "every call in corePermissions must be exercised")

	plugin := renderPluginCR(t)
	require.NotNil(t, plugin.Spec.Access)
	require.NotNil(t, plugin.Spec.Access.Delegated)
	assert.ElementsMatch(t, want, plugin.Spec.Access.Delegated.Permissions)
}
