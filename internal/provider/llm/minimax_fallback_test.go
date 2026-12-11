package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexusyn/engine/internal/config"
)

// fakeMiniMax responde conforme o modelo pedido: failModel recebe a falha
// configurada; qualquer outro modelo responde OK (JSON ou SSE). Registra os
// modelos chamados, em ordem.
type fakeMiniMax struct {
	mu        sync.Mutex
	models    []string
	failModel string
	fail      func(w http.ResponseWriter)
}

func (f *fakeMiniMax) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req minimaxRequest
		require.NoError(t, json.Unmarshal(raw, &req))
		f.mu.Lock()
		f.models = append(f.models, req.Model)
		f.mu.Unlock()
		if req.Model == f.failModel {
			f.fail(w)
			return
		}
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{"content":"oi do `+req.Model+`"}}]}`+"\n\n")
			_, _ = io.WriteString(w, `data: {"choices":[{"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`+"\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"oi do `+req.Model+`"}}],"usage":{"prompt_tokens":3,"completion_tokens":2},"base_resp":{"status_code":0}}`)
	}
}

func unknownModel(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = io.WriteString(w, `{"choices":null,"usage":null,"base_resp":{"status_code":2013,"status_msg":"invalid params, code: 2013, msg: invalid params, unknown model 'minimax-m3.1-flash'"}}`)
}

func overloaded(w http.ResponseWriter) {
	w.WriteHeader(529)
	_, _ = io.WriteString(w, `{"type":"error","error":{"type":"overloaded_error","message":"overloaded (2064)"}}`)
}

func authError(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"base_resp":{"status_code":1004,"status_msg":"login fail"}}`)
}

func newFakeProvider(t *testing.T, f *fakeMiniMax, fallback string) *MiniMaxProvider {
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	return NewMiniMax(config.ProviderConfig{
		APIKey: "k", Model: "MiniMax-M3.1-Flash", FallbackModel: fallback,
		BaseURL: srv.URL, Timeout: 5 * time.Second,
	})
}

func TestMiniMax_DefaultFallbackIsM4(t *testing.T) {
	p := NewMiniMax(config.ProviderConfig{APIKey: "k", Model: "MiniMax-M3.1-Flash"})
	assert.Equal(t, "MiniMax-M4", p.fallbackModel)

	p = NewMiniMax(config.ProviderConfig{APIKey: "k", Model: "MiniMax-M3.1-Flash", FallbackModel: "off"})
	assert.Empty(t, p.fallbackModel)

	p = NewMiniMax(config.ProviderConfig{APIKey: "k", Model: "MiniMax-M4"})
	assert.Empty(t, p.fallbackModel, "reserva igual ao principal não faz sentido")
}

func TestMiniMax_Complete_FallbackOnUnknownModel(t *testing.T) {
	f := &fakeMiniMax{failModel: "MiniMax-M3.1-Flash", fail: unknownModel}
	res, err := newFakeProvider(t, f, "").Complete(context.Background(), Prompt{User: "oi"})
	require.NoError(t, err)
	assert.Equal(t, "oi do MiniMax-M4", res.Content)
	assert.Equal(t, "MiniMax-M4", res.Model)
	assert.Equal(t, []string{"MiniMax-M3.1-Flash", "MiniMax-M4"}, f.models)
}

func TestMiniMax_Complete_FallbackOnOverload(t *testing.T) {
	f := &fakeMiniMax{failModel: "MiniMax-M3.1-Flash", fail: overloaded}
	res, err := newFakeProvider(t, f, "").Complete(context.Background(), Prompt{User: "oi"})
	require.NoError(t, err)
	assert.Equal(t, "MiniMax-M4", res.Model)
}

func TestMiniMax_Complete_NoFallbackOnAuthError(t *testing.T) {
	f := &fakeMiniMax{failModel: "MiniMax-M3.1-Flash", fail: authError}
	_, err := newFakeProvider(t, f, "").Complete(context.Background(), Prompt{User: "oi"})
	require.Error(t, err)
	assert.Equal(t, []string{"MiniMax-M3.1-Flash"}, f.models, "erro de auth não troca de modelo")
}

func TestMiniMax_Complete_FallbackOff(t *testing.T) {
	f := &fakeMiniMax{failModel: "MiniMax-M3.1-Flash", fail: unknownModel}
	_, err := newFakeProvider(t, f, "off").Complete(context.Background(), Prompt{User: "oi"})
	require.Error(t, err)
	assert.Len(t, f.models, 1)
}

func TestMiniMax_Complete_PrimaryOKNoFallback(t *testing.T) {
	f := &fakeMiniMax{failModel: "nenhum", fail: overloaded}
	res, err := newFakeProvider(t, f, "").Complete(context.Background(), Prompt{User: "oi"})
	require.NoError(t, err)
	assert.Equal(t, "MiniMax-M3.1-Flash", res.Model)
	assert.Len(t, f.models, 1)
}

func TestMiniMax_Stream_FallbackOnUnknownModel(t *testing.T) {
	f := &fakeMiniMax{failModel: "MiniMax-M3.1-Flash", fail: unknownModel}
	ch, err := newFakeProvider(t, f, "").Stream(context.Background(), Prompt{User: "oi"})
	require.NoError(t, err)
	var sb strings.Builder
	var model string
	for c := range ch {
		require.NoError(t, c.Err)
		sb.WriteString(c.Delta)
		if c.Model != "" {
			model = c.Model
		}
	}
	assert.Equal(t, "oi do MiniMax-M4", sb.String())
	assert.Equal(t, "MiniMax-M4", model)
	assert.Equal(t, []string{"MiniMax-M3.1-Flash", "MiniMax-M4"}, f.models)
}
