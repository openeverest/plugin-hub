package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setCoreEnv sets every variable that says where core is, "" meaning unset.
func setCoreEnv(t *testing.T, url, legacyURL, namespace, podNamespace string) {
	t.Helper()
	t.Setenv(openeverestURLEnv, url)
	t.Setenv(legacyURLEnv, legacyURL)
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
			setCoreEnv(t, "", "", tc.namespace, tc.podNamespace)
			assert.Equal(t, tc.want, coreNamespace())
		})
	}
}

func TestOpenEverestURL(t *testing.T) {
	cases := []struct {
		name, url, legacyURL, namespace, podNamespace, want string
	}{
		{
			name: "configured", url: "https://everest.example.com/", podNamespace: "openeverest-system",
			want: "https://everest.example.com",
		},
		{
			name: "configured wins over the deprecated variable", url: "http://core.ns.svc:8080",
			legacyURL: "http://everest.everest-system.svc.cluster.local:8080", want: "http://core.ns.svc:8080",
		},
		{
			name: "deprecated variable", legacyURL: "http://everest.everest-system.svc.cluster.local:8080/",
			podNamespace: "openeverest-system", want: "http://everest.everest-system.svc.cluster.local:8080",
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
			setCoreEnv(t, tc.url, tc.legacyURL, tc.namespace, tc.podNamespace)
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
	setCoreEnv(t, "", "", "", "")
	_, err := resolveCaller("Bearer token")
	require.ErrorIs(t, err, errNoCoreURL)
}
