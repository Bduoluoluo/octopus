package client

import (
	"net/http"
	"testing"
	"time"
)

func TestProxyPoolIsolatesClientsAndCredentials(t *testing.T) {
	first, err := GetHTTPClientCustomProxy("http://alice:one@localhost:12345")
	if err != nil {
		t.Fatal(err)
	}
	first.Timeout = time.Second
	second, err := GetHTTPClientCustomProxy("http://alice:one@localhost:12345")
	if err != nil {
		t.Fatal(err)
	}
	if first == second || first.Transport != second.Transport || second.Timeout != 0 {
		t.Fatal("only the transport should be shared for the same proxy")
	}
	other, err := GetHTTPClientCustomProxy("http://alice:two@localhost:12345")
	if err != nil {
		t.Fatal(err)
	}
	if first.Transport == other.Transport {
		t.Fatal("proxy credentials must be isolated")
	}
}

func TestSocksProxyAlias(t *testing.T) {
	client, err := GetHTTPClientCustomProxy("socks://localhost:1080")
	if err != nil {
		t.Fatal(err)
	}
	proxyURL, err := client.Transport.(*http.Transport).Proxy(&http.Request{})
	if err != nil || proxyURL == nil || proxyURL.Scheme != "socks5" {
		t.Fatalf("unexpected SOCKS transport: %v, %v", proxyURL, err)
	}
}
