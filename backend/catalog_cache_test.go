package main

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const flakyHubCatalog = `{"extensions":[]}`

// flakyHub serves the catalog until fail is set, then answers 503. It counts
// the requests it gets.
type flakyHub struct {
	fail  atomic.Bool
	calls atomic.Int32
}

func (h *flakyHub) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	h.calls.Add(1)
	if h.fail.Load() {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	_, _ = w.Write([]byte(flakyHubCatalog))
}

func TestCatalogCacheRemembersFailedFetch(t *testing.T) {
	hub := &flakyHub{}
	hub.fail.Store(true)
	server := httptest.NewServer(hub)
	defer server.Close()
	cache := newCatalogCache(server.URL, time.Minute)

	_, _, err := cache.get()
	require.Error(t, err)
	_, _, err = cache.get()
	require.Error(t, err, "the failure should be remembered")
	assert.Equal(t, int32(1), hub.calls.Load(), "upstream calls within failedFetchTTL")

	// Once the failure is older than failedFetchTTL the cache tries again.
	hub.fail.Store(false)
	cache.mu.Lock()
	cache.lastErrAt = time.Now().Add(-failedFetchTTL)
	cache.mu.Unlock()
	body, stale, err := cache.get()
	require.NoError(t, err)
	assert.False(t, stale)
	assert.Equal(t, flakyHubCatalog, string(body))
	assert.Equal(t, int32(2), hub.calls.Load())
}

func TestCatalogCacheServesLastGoodCatalogWhileUpstreamFails(t *testing.T) {
	hub := &flakyHub{}
	server := httptest.NewServer(hub)
	defer server.Close()
	cache := newCatalogCache(server.URL, time.Minute)

	_, _, err := cache.get()
	require.NoError(t, err)

	// The catalog expires and upstream goes down.
	hub.fail.Store(true)
	cache.mu.Lock()
	cache.fetchedAt = time.Now().Add(-time.Hour)
	cache.mu.Unlock()

	for range 3 {
		body, stale, err := cache.get()
		require.NoError(t, err)
		assert.True(t, stale)
		assert.Equal(t, flakyHubCatalog, string(body))
	}
	assert.Equal(t, int32(2), hub.calls.Load(), "one success, then one remembered failure")
}
