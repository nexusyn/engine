package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexusyn/engine/internal/config"
)

func newBridgeStub(t *testing.T, status int, resp cliBridgeResp, seen *cliBridgeReq) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v1/text", r.URL.Path)
		require.Equal(t, "tok", r.Header.Get("X-Bridge-Token"))
		if seen != nil {
			require.NoError(t, json.NewDecoder(r.Body).Decode(seen))
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(resp)
	}))
}

func TestCLIBridge_OK(t *testing.T) {
	var seen cliBridgeReq
	srv := newBridgeStub(t, 200, cliBridgeResp{OK: true, Text: ` {"entities":[]} `, Provider: "codex"}, &seen)
	defer srv.Close()

	p := NewCLIBridge(config.ProviderConfig{APIKey: "tok", BaseURL: srv.URL + "/", Model: "codex"})
	res, err := p.Complete(context.Background(), Prompt{System: "sys", User: "texto"})

	require.NoError(t, err)
	assert.Equal(t, `{"entities":[]}`, res.Content)
	assert.Equal(t, "clibridge", res.Provider)
	assert.Equal(t, "codex", res.Model)
	assert.Equal(t, cliBridgeReq{Provider: "codex", System: "sys", User: "texto", TimeoutSec: 180}, seen)
}

func TestCLIBridge_DefaultsCodexE180s(t *testing.T) {
	p := NewCLIBridge(config.ProviderConfig{APIKey: "tok", BaseURL: "http://x", Timeout: 60 * time.Second})
	assert.Equal(t, "codex", p.Model())
	assert.Equal(t, 180*time.Second, p.timeout)

	p = NewCLIBridge(config.ProviderConfig{APIKey: "tok", BaseURL: "http://x", Timeout: 90 * time.Second})
	assert.Equal(t, 90*time.Second, p.timeout)
}

// Falha da ponte (qualquer uma) tem de deixar o Router cair no provedor seguinte.
func TestCLIBridge_FalhasViramRetryable(t *testing.T) {
	cases := []struct {
		name   string
		status int
		resp   cliBridgeResp
		want   int
	}{
		{"ocupada", 429, cliBridgeResp{Error: "bridge ocupado"}, 429},
		{"cli falhou", 502, cliBridgeResp{Error: "texto falhou: quota"}, 502},
		{"token errado", 401, cliBridgeResp{Error: "unauthorized"}, 502},
		{"provider desconhecido", 400, cliBridgeResp{Error: "provider desconhecido"}, 502},
		{"200 sem texto", 200, cliBridgeResp{OK: true, Text: "  "}, 502},
		{"200 sem ok", 200, cliBridgeResp{}, 502},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := newBridgeStub(t, tc.status, tc.resp, nil)
			defer srv.Close()
			p := NewCLIBridge(config.ProviderConfig{APIKey: "tok", BaseURL: srv.URL})

			_, err := p.Complete(context.Background(), Prompt{User: "x"})

			var he *HTTPError
			require.ErrorAs(t, err, &he)
			assert.Equal(t, tc.want, he.Status)
			assert.True(t, isRetryable(err))
		})
	}
}

func TestCLIBridge_RecusaCLIComNomeEstranho(t *testing.T) {
	p := NewCLIBridge(config.ProviderConfig{APIKey: "tok", BaseURL: "http://x", Model: "codex; rm -rf /"})
	_, err := p.Complete(context.Background(), Prompt{User: "x"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "CLI inválida")
}

func TestBuild_CLIBridgeExigeURLEToken(t *testing.T) {
	_, err := BuildFor(config.LLMConfig{}, "clibridge", "codex")
	require.Error(t, err)

	p, err := BuildFor(config.LLMConfig{CLIBridge: config.ProviderConfig{APIKey: "tok", BaseURL: "http://x"}}, "clibridge", "claude")
	require.NoError(t, err)
	assert.Equal(t, "clibridge", p.Name())
	assert.Equal(t, "claude", p.Model())
}
