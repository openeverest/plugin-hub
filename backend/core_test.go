package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setCoreEnv sets every variable that says where core is, "" meaning unset.
func setCoreEnv(t *testing.T, url, namespace, podNamespace string) {
	t.Helper()
	t.Setenv(openeverestURLEnv, url)
	t.Setenv(openeverestNamespaceEnv, namespace)
	t.Setenv(podNamespaceEnv, podNamespace)
}

func TestCoreNamespace(t *testing.T) {
	cases := []struct {
		name, namespace, podNamespace, want string
	}{
		{name: "configured", namespace: "everest-system", podNamespace: "tools", want: "everest-system"},
		{name: "own namespace", podNamespace: "openeverest-system", want: "openeverest-system"},
		{name: "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setCoreEnv(t, "", tc.namespace, tc.podNamespace)
			assert.Equal(t, tc.want, coreNamespace())
		})
	}
}

func TestOpenEverestURL(t *testing.T) {
	cases := []struct {
		name, url, namespace, podNamespace, want string
	}{
		{
			name: "configured", url: "https://everest.example.com/", podNamespace: "openeverest-system",
			want: "https://everest.example.com",
		},
		{
			name: "default Service in the own namespace", podNamespace: "openeverest-system",
			want: "http://openeverest-server.openeverest-system.svc:8080",
		},
		{
			name: "default Service in the configured namespace", namespace: "everest-system", podNamespace: "tools",
			want: "http://openeverest-server.everest-system.svc:8080",
		},
		{name: "nothing known"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setCoreEnv(t, tc.url, tc.namespace, tc.podNamespace)
			assert.Equal(t, tc.want, openeverestURL())
		})
	}
}

func TestFetchInstalledWithoutCoreURL(t *testing.T) {
	_, err := fetchInstalled("", "main", "")
	require.ErrorIs(t, err, errNoCoreURL)
	assert.Contains(t, err.Error(), "openeverest.url")
}

func TestCoreRequestErrorNamesTheSetting(t *testing.T) {
	t.Run("certificate not trusted", func(t *testing.T) {
		srv := httptest.NewTLSServer(http.NotFoundHandler())
		t.Cleanup(srv.Close)
		_, err := everestGET(srv.URL, "/v1/clusters/main/providers", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "openeverest.url (OPENEVEREST_URL)")
		assert.Contains(t, err.Error(), "publicly trusted certificate")
	})
	t.Run("unreachable", func(t *testing.T) {
		srv := httptest.NewServer(http.NotFoundHandler())
		base := srv.URL
		srv.Close()
		_, err := everestGET(base, "/v1/clusters/main/providers", "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "could not reach OpenEverest at "+base)
		assert.Contains(t, err.Error(), "openeverest.url (OPENEVEREST_URL)")
		assert.NotContains(t, err.Error(), "publicly trusted")
	})
}

func TestResolveCallerWithoutCoreURL(t *testing.T) {
	setCoreEnv(t, "", "", "")
	_, err := resolveCaller("Bearer token")
	require.ErrorIs(t, err, errNoCoreURL)
}

func TestResolveAuthHeader(t *testing.T) {
	cases := []struct {
		name    string
		headers map[string]string
		want    string
	}{
		{
			name:    "delegated user token from core's plugin proxy",
			headers: map[string]string{"OpenEverest-Delegated-Token": "delegated"},
			want:    "Bearer delegated",
		},
		{
			name: "the delegated token wins",
			headers: map[string]string{
				"OpenEverest-Delegated-Token": "delegated",
				"Authorization":               "Bearer direct",
			},
			want: "Bearer delegated",
		},
		{
			name:    "a direct request's Authorization header",
			headers: map[string]string{"Authorization": "Bearer direct"},
			want:    "Bearer direct",
		},
		{name: "none"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/api/summary", nil)
			for k, v := range tc.headers {
				r.Header.Set(k, v)
			}
			assert.Equal(t, tc.want, resolveAuthHeader(r))
		})
	}
}
