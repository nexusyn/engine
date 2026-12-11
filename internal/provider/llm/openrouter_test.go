package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/nexusyn/engine/internal/config"
)

func fakeOpenRouter(t *testing.T, content, finish string, got *map[string]any) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, got)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"role": "assistant", "content": content}, "finish_reason": finish}},
		})
	}))
}

// Modelo que raciocina gastou o orçamento todo: o cliente NÃO pode receber
// resposta vazia — vira erro retryable para o router tentar o próximo.
func TestOpenRouter_EmptyContentIsRetryableError(t *testing.T) {
	var got map[string]any
	srv := fakeOpenRouter(t, "", "length", &got)
	defer srv.Close()
	p := NewOpenRouter(config.ProviderConfig{APIKey: "k", BaseURL: srv.URL})
	_, err := p.Complete(context.Background(), Prompt{User: "oi", MaxTokens: 2048})
	if err == nil {
		t.Fatal("esperava erro para content vazio")
	}
	if !isRetryable(err) {
		t.Fatalf("erro de content vazio tem que ser retryable (fallback): %v", err)
	}
}

func TestOpenRouter_ReasoningEffortAndRouting(t *testing.T) {
	t.Setenv("OPENROUTER_PROVIDER_ORDER", "minimax, other")
	var got map[string]any
	srv := fakeOpenRouter(t, "ok", "stop", &got)
	defer srv.Close()
	p := NewOpenRouter(config.ProviderConfig{APIKey: "k", BaseURL: srv.URL})

	if _, err := p.Complete(context.Background(), Prompt{User: "oi"}); err != nil {
		t.Fatal(err)
	}
	if r, _ := got["reasoning"].(map[string]any); r["effort"] != "low" {
		t.Fatalf("sem thinking pedido, effort default = low; veio %v", got["reasoning"])
	}
	prov, _ := got["provider"].(map[string]any)
	if order, _ := prov["order"].([]any); len(order) != 2 || order[0] != "minimax" {
		t.Fatalf("provider.order = %v", prov)
	}

	if _, err := p.Complete(context.Background(), Prompt{User: "oi", ThinkingBudget: 8192}); err != nil {
		t.Fatal(err)
	}
	if r, _ := got["reasoning"].(map[string]any); r["effort"] != "medium" {
		t.Fatalf("com ThinkingBudget, effort = medium; veio %v", got["reasoning"])
	}
}

func TestOpenRouter_EffortOffOmitsField(t *testing.T) {
	t.Setenv("OPENROUTER_REASONING_EFFORT", "off")
	var got map[string]any
	srv := fakeOpenRouter(t, "ok", "stop", &got)
	defer srv.Close()
	p := NewOpenRouter(config.ProviderConfig{APIKey: "k", BaseURL: srv.URL})
	if _, err := p.Complete(context.Background(), Prompt{User: "oi", ThinkingBudget: 8192}); err != nil {
		t.Fatal(err)
	}
	if _, ok := got["reasoning"]; ok {
		t.Fatalf("effort=off não pode mandar reasoning (no Claude isso liga o thinking): %v", got["reasoning"])
	}
	if _, ok := got["provider"]; ok {
		t.Fatalf("sem OPENROUTER_PROVIDER_ORDER não manda provider: %v", got["provider"])
	}
}
