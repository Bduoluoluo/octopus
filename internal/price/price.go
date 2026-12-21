package price

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xuanli27/octopus/internal/client"
	"github.com/xuanli27/octopus/internal/utils/log"
)

const (
	priceURL       = "https://raw.githubusercontent.com/Wei-Shaw/model-price-repo/main/model_prices_and_context_window"
	maxCatalogSize = 16 << 20
	cachePath      = "data/model-prices.cache"
)

//go:embed catalog.json
var embedded []byte

type catalog struct {
	digest string
	models map[string]*modelPrice
}

// Publish complete, immutable tables. Reads never wait for network or disk I/O.
var current atomic.Pointer[catalog]
var refreshLock sync.Mutex
var offline = sync.OnceValue(func() *catalog {
	models, err := parseCatalog(embedded)
	if err != nil {
		panic("invalid embedded price catalog: " + err.Error())
	}
	for name, legacy := range legacyPerMillion {
		if models[name] != nil {
			continue
		}
		base := legacy.scaled(1e-6)
		models[name] = &modelPrice{name: name, standard: base, priority: base.scaled(2), flex: base.scaled(0.5), ultra: base.scaled(2)}
	}
	return &catalog{models: models}
})

func LoadCached() {
	offline()
	loadCached(cachePath)
}

func loadCached(path string) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return
	}
	if err != nil {
		log.Warnf("cannot open price cache: %v", err)
		return
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, maxCatalogSize+66))
	if err == nil {
		digest, data, _ := bytes.Cut(body, []byte{'\n'})
		var next *catalog
		next, err = checkedCatalog(string(digest), data)
		if err == nil {
			current.Store(next)
		}
	}
	if err != nil {
		log.Warnf("ignoring unusable price cache: %v", err)
	}
}

func checkedCatalog(digest string, data []byte) (*catalog, error) {
	if len(data) == 0 || len(data) > maxCatalogSize {
		return nil, fmt.Errorf("unexpected catalog size: %d", len(data))
	}
	if fmt.Sprintf("%x", sha256.Sum256(data)) != digest {
		return nil, fmt.Errorf("model price checksum mismatch")
	}
	models, err := parseCatalog(data)
	if err != nil {
		return nil, err
	}
	if len(models) < 100 {
		return nil, fmt.Errorf("incomplete price catalog: %d models", len(models))
	}
	return &catalog{digest: digest, models: models}, nil
}

func fetch(ctx context.Context, c *http.Client, url string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("pricing: HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("pricing: response exceeds %d bytes", limit)
	}
	return data, err
}

func UpdateLLMPrice(ctx context.Context) error {
	c, err := client.GetHTTPClientSystemProxy(false)
	if err != nil {
		return err
	}
	err = refresh(ctx, c, priceURL, cachePath)
	if err == nil || ctx.Err() != nil {
		return err
	}
	// Use the same direct-then-configured-proxy order as application updates.
	proxy, proxyErr := client.GetHTTPClientSystemProxy(true)
	if proxyErr != nil {
		return err
	}
	return refresh(ctx, proxy, priceURL, cachePath)
}

func refresh(ctx context.Context, c *http.Client, base, path string) error {
	refreshLock.Lock()
	defer refreshLock.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	hash, err := fetch(ctx, c, base+".sha256", 1024)
	if err != nil {
		return err
	}
	fields := strings.Fields(string(hash))
	if len(fields) == 0 || len(fields[0]) != sha256.Size*2 {
		return fmt.Errorf("invalid price hash")
	}
	digest := strings.ToLower(fields[0])
	if _, err := hex.DecodeString(digest); err != nil {
		return err
	}
	if old := current.Load(); old != nil && old.digest == digest {
		return nil
	}
	body, err := fetch(ctx, c, base+".json", maxCatalogSize)
	if err != nil {
		return err
	}
	next, err := checkedCatalog(digest, body)
	if err != nil {
		return err
	}
	current.Store(next)
	log.Infof("updated automatic token prices for %d models", len(next.models))
	// The new prices are usable even if this installation has read-only storage.
	if err := saveCache(path, digest, body); err != nil {
		log.Warnf("could not persist model prices: %v", err)
	}
	return nil
}

func saveCache(path, digest string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	file, err := os.CreateTemp(dir, ".price-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err = file.WriteString(digest + "\n"); err == nil {
		_, err = file.Write(data)
	}
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}
