package api

import (
	"context"
	"net/http"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nexusyn/engine/internal/config"
	"github.com/nexusyn/engine/internal/core/search"
	"github.com/nexusyn/engine/internal/platformconfig"
	"github.com/nexusyn/engine/internal/secret"
)

// ProviderStageHealth é o resultado da sonda de UMA etapa (geração, extração,
// embedding, rerank) contra o provedor que está EFETIVAMENTE em uso.
type ProviderStageHealth struct {
	Stage    string `json:"stage"`
	Provider string `json:"provider"`
	Model    string `json:"model"`
	platformConfigTestResponse
}

// ProvidersHealthResponse — GET /v1/admin/providers-health.
type ProvidersHealthResponse struct {
	OK                bool                  `json:"ok"`
	CheckedAt         time.Time             `json:"checked_at"`
	Stages            []ProviderStageHealth `json:"stages"`
	PendingEmbeddings int64                 `json:"pending_embeddings"`
	VectorSearch      search.SaudeVetor     `json:"vector_search"`
	VectorDegraded    bool                  `json:"vector_degraded"` // falhou nos últimos 30 min
}

// janelaVetor: falha do canal vetorial mais recente que isto deixa o estado "degradado".
const janelaVetor = 30 * time.Minute

// ProvidersHealthHandler sonda, em paralelo, os provedores das 4 etapas com a config
// efetiva (a salva pelo admin, senão a do .env) e junta o que a busca já viu: falhas
// do canal vetorial e pedaços esperando embedding. Custo: 2 completions de 16 tokens,
// 1 embedding de 1 palavra e 1 rerank de 2 documentos por chamada. Admin-only.
// Quem chama a cada intervalo e avisa é o console (nexus:providers-monitor).
func ProvidersHealthHandler(pool *pgxpool.Pool, cipher *secret.Cipher, cfg config.Config) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		resp := ProvidersHealthResponse{OK: true, CheckedAt: time.Now().UTC()}
		resp.Stages = make([]ProviderStageHealth, len(platformconfig.Stages))

		var wg sync.WaitGroup
		for i, st := range platformconfig.Stages {
			provider, model, key, baseURL := efetiva(ctx, pool, cipher, cfg, st)
			resp.Stages[i] = ProviderStageHealth{Stage: st, Provider: provider, Model: model}
			wg.Add(1)
			go func(i int, st, provider, model, key, baseURL string) {
				defer wg.Done()
				pctx, cancel := context.WithTimeout(ctx, 25*time.Second)
				defer cancel()
				res := probeStage(pctx, cfg, st, provider, model, key, baseURL)
				res.Error = trunc(res.Error, 300)
				resp.Stages[i].platformConfigTestResponse = res
			}(i, st, provider, model, key, baseURL)
		}
		wg.Wait()

		for _, s := range resp.Stages {
			if !s.OK {
				resp.OK = false
			}
		}
		if err := pool.QueryRow(ctx, "SELECT count_null_chunk_embeddings()").Scan(&resp.PendingEmbeddings); err != nil {
			resp.PendingEmbeddings = -1 // sem leitura: o console trata como desconhecido
		}
		resp.VectorSearch = search.SaudeDoVetor()
		resp.VectorDegraded = search.VetorDegradado(janelaVetor)
		if resp.VectorDegraded {
			resp.OK = false
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// efetiva devolve provider/model/key/baseURL que a etapa usa hoje: a linha salva em
// platform_model_config (com a key decifrada), senão o default do .env (key "" →
// o builder pega a do .env).
func efetiva(ctx context.Context, pool *pgxpool.Pool, cipher *secret.Cipher, cfg config.Config, stage string) (provider, model, key, baseURL string) {
	if cipher != nil {
		if c, err := platformconfig.Get(ctx, pool, cipher, stage); err == nil && c != nil && c.Provider != "" {
			return c.Provider, c.Model, c.APIKey, c.BaseURL
		}
	}
	v := envDefaultView(stage, cfg)
	return v.Provider, v.Model, "", ""
}
