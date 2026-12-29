package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	iconFetchTimeout = 8 * time.Second
	iconFetchWorkers = 8
	iconMaxBytes     = 128 * 1024
	iconTTL          = 24 * time.Hour
	iconRetryAfter   = 5 * time.Minute

	// How long a response waits for icons that were never fetched before. It
	// goes out without those still missing, so a slow upstream delays the
	// catalog once at most.
	iconFirstFetchWait = 3 * time.Second
)

// iconInliner replaces the icon URLs of the catalog with `data:` URIs.
//
// The UI cannot load the URLs itself: the host's CSP blocks external images,
// and an <img> cannot send the token that every plugin proxy request needs, so
// a route of this backend cannot serve them either. Inside the JSON the icons
// travel with a request that is authenticated already.
type iconInliner struct {
	client  *http.Client
	workers chan struct{}
	wait    time.Duration

	mu    sync.Mutex
	icons map[string]*inlineIcon // by upstream URL
}

type inlineIcon struct {
	dataURI   string        // empty until a fetch succeeds
	expiresAt time.Time     // zero until the first fetch ends
	fetching  chan struct{} // closed when the running fetch ends, nil when none runs
}

func newIconInliner() *iconInliner {
	return &iconInliner{
		client:  &http.Client{Timeout: iconFetchTimeout},
		workers: make(chan struct{}, iconFetchWorkers),
		wait:    iconFirstFetchWait,
		icons:   map[string]*inlineIcon{},
	}
}

// inline maps each of the catalog's icons to the `data:` URI to serve for it.
// Icons without one are absent, which makes the UI show its placeholder.
//
// rawIcons must be all icons of the catalog: any other is dropped from the
// cache.
func (p *iconInliner) inline(rawIcons []string) map[string]string {
	p.mu.Lock()
	current := make(map[string]*inlineIcon, len(rawIcons))
	var pending []chan struct{}
	for _, raw := range rawIcons {
		if _, seen := current[raw]; seen || !isRemoteIcon(raw) {
			continue
		}
		icon, ok := p.icons[raw]
		if !ok {
			icon = &inlineIcon{}
		}
		current[raw] = icon
		if icon.fetching == nil && time.Now().After(icon.expiresAt) {
			icon.fetching = make(chan struct{})
			go p.refresh(raw, icon)
		}
		if icon.expiresAt.IsZero() {
			pending = append(pending, icon.fetching)
		}
	}
	p.icons = current
	p.mu.Unlock()

	timeout := time.NewTimer(p.wait)
	defer timeout.Stop()
wait:
	for _, done := range pending {
		select {
		case <-done:
		case <-timeout.C:
			break wait
		}
	}

	out := make(map[string]string, len(rawIcons))
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, raw := range rawIcons {
		if strings.HasPrefix(raw, "data:image/") {
			out[raw] = raw
		} else if icon, ok := current[raw]; ok && icon.dataURI != "" {
			out[raw] = icon.dataURI
		}
	}
	return out
}

// refresh fetches one icon. When that fails, the previous one stays in use.
func (p *iconInliner) refresh(rawURL string, icon *inlineIcon) {
	p.workers <- struct{}{}
	dataURI, err := p.fetch(rawURL)
	<-p.workers

	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil {
		log.Printf("icon %s: %v", rawURL, err)
		icon.expiresAt = time.Now().Add(iconRetryAfter)
	} else {
		icon.dataURI = dataURI
		icon.expiresAt = time.Now().Add(iconTTL)
	}
	close(icon.fetching)
	icon.fetching = nil
}

func (p *iconInliner) fetch(rawURL string) (string, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Accept", "image/*")
	resp, err := p.client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("upstream returned status %d", resp.StatusCode)
	}
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || !strings.HasPrefix(mediaType, "image/") {
		return "", fmt.Errorf("upstream content-type %q is not an image", resp.Header.Get("Content-Type"))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, iconMaxBytes+1))
	if err != nil {
		return "", err
	}
	if len(body) == 0 {
		return "", errors.New("upstream icon is empty")
	}
	if len(body) > iconMaxBytes {
		return "", fmt.Errorf("upstream icon exceeds %d bytes", iconMaxBytes)
	}
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(body), nil
}

func isRemoteIcon(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Host != "" && (u.Scheme == "http" || u.Scheme == "https")
}

// inlineCatalogBody replaces the icons of extensions and solutions in the raw
// catalog JSON, keeping all other fields. A body that does not parse is
// returned unchanged, so the endpoint stays useful if the upstream schema
// drifts.
func (p *iconInliner) inlineCatalogBody(body []byte) []byte {
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil {
		log.Printf("inline icons: parse failed, serving upstream verbatim: %v", err)
		return body
	}
	var entries []map[string]any
	var rawIcons []string
	for _, listName := range []string{"extensions", "solutions"} {
		list, _ := doc[listName].([]any)
		for _, item := range list {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if icon, ok := entry["icon"].(string); ok {
				entries = append(entries, entry)
				rawIcons = append(rawIcons, icon)
			}
		}
	}
	inlined := p.inline(rawIcons)
	for i, entry := range entries {
		if dataURI, ok := inlined[rawIcons[i]]; ok {
			entry["icon"] = dataURI
		} else {
			delete(entry, "icon")
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		log.Printf("inline icons: marshal failed, serving upstream verbatim: %v", err)
		return body
	}
	return out
}

// warmIcons fetches the icons at startup, before the first user asks for them.
func warmIcons(cache *catalogCache, icons *iconInliner) {
	body, _, err := cache.get()
	if err != nil {
		log.Printf("warm icons: %v", err)
		return
	}
	var index extensionIndex
	if err := json.Unmarshal(body, &index); err != nil {
		log.Printf("warm icons: %v", err)
		return
	}
	icons.inline(index.iconURLs())
}
