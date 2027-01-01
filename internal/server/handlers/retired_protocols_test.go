package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/xuanli27/octopus/internal/server/router"
)

func TestRuntimeProtocolRoutes(t *testing.T) {
	engine := gin.New()
	if err := router.RegisterAll(engine); err != nil {
		t.Fatal(err)
	}
	routes := make(map[string]bool)
	for _, route := range engine.Routes() {
		routes[route.Method+" "+route.Path] = true
	}
	for _, route := range []string{
		"POST /v1/chat/completions", "POST /v1/responses", "POST /v1/messages",
		"POST /v1/responses/compact", "POST /v1/alpha/search", "GET /v1/responses", "GET /v1/models",
	} {
		if !routes[route] {
			t.Errorf("missing route %s", route)
		}
	}
	rec := httptest.NewRecorder()
	engine.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/alpha/search", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("Codex search without an API key returned %d, expected 401", rec.Code)
	}
	for _, route := range []string{
		"POST /v1/embeddings", "POST /v1/images/generations", "POST /v1/images/edits", "POST /v1/images/variations",
	} {
		if routes[route] {
			t.Fatalf("retired route remains registered: %s", route)
		}
	}
}
