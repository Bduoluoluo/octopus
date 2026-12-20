package client

import (
	"fmt"
	"net/http"
	"sync"

	"github.com/xuanli27/octopus/internal/model"
	"github.com/xuanli27/octopus/internal/op"
)

var directClient = sync.OnceValues(func() (*http.Client, error) {
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("default transport is not *http.Transport")
	}
	transport := base.Clone()
	transport.Proxy = nil
	return &http.Client{Transport: transport}, nil
})

func GetHTTPClientSystemProxy(useProxy bool) (*http.Client, error) {
	if !useProxy {
		return directClient()
	}
	proxyURL, err := op.SettingGetString(model.SettingKeyProxyURL)
	if err != nil {
		return nil, err
	}
	return GetHTTPClientCustomProxy(proxyURL)
}

const maxProxyTransports = 32

var proxyTransports = struct {
	sync.Mutex
	byURL map[string]*http.Transport
	order []string
}{byURL: make(map[string]*http.Transport)}

// GetHTTPClientCustomProxy keeps timeouts, redirects and cookies per caller.
// Only immutable transport settings and connections for the same full proxy
// URL (including credentials) are shared.
func GetHTTPClientCustomProxy(proxyURL string) (*http.Client, error) {
	if proxyURL == "" {
		return nil, fmt.Errorf("proxy url is empty")
	}
	cache := &proxyTransports
	cache.Lock()
	if transport := cache.byURL[proxyURL]; transport != nil {
		cache.Unlock()
		return &http.Client{Transport: transport}, nil
	}

	transport, err := op.NewProxyTransport(proxyURL)
	if err != nil {
		cache.Unlock()
		return nil, err
	}
	var evicted *http.Transport
	if len(cache.order) >= maxProxyTransports {
		oldest := cache.order[0]
		evicted = cache.byURL[oldest]
		delete(cache.byURL, oldest)
		cache.order[0] = ""
		cache.order = cache.order[1:]
	}
	cache.byURL[proxyURL] = transport
	cache.order = append(cache.order, proxyURL)
	cache.Unlock()

	if evicted != nil {
		evicted.CloseIdleConnections()
	}
	return &http.Client{Transport: transport}, nil
}
