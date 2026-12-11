package api

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nexusyn/engine/internal/core/memver"
	"github.com/nexusyn/engine/internal/core/search"
	"github.com/nexusyn/engine/internal/metering"
	"github.com/nexusyn/engine/internal/tenant"
)

// SearchRequest é o body do POST /v1/search.
type SearchRequest struct {
	Query  string `json:"query"`
	Limit  int    `json:"limit,omitempty"`
	Mode   string `json:"mode,omitempty"` // hybrid | vector | fts
	Domain string `json:"domain,omitempty"`
	// Project = filtra a busca por projeto (traz o projeto + as memórias globais). Opcional.
	Project string `json:"project,omitempty"`
	// IncludeHistory = também procura nas memórias substituídas/apagadas (em
	// "history", separadas dos resultados vigentes).
	IncludeHistory bool `json:"include_history,omitempty"`
	ScopeFields
}

// SearchResponse é a resposta com lista de chunks.
type SearchResponse struct {
	Query   string          `json:"query"`
	Mode    string          `json:"mode"`
	Results []search.Result `json:"results"`
	Total   int             `json:"total"`
	// History só com include_history: memórias fora de vigência que casaram.
	History []memver.ClosedHit `json:"history,omitempty"`
}

// SearchHandler executa busca híbrida e retorna chunks relevantes.
//
// Search CONTA na quota mensal de queries (decisão de produto 2026-06-12:
// embed+rerank também custam; quota única "X queries/mês" = qualquer retrieval).
func SearchHandler(svc *search.Service, pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}

		var req SearchRequest
		if !decodeJSONBody(w, r, &req) {
			return
		}

		if req.Query == "" {
			writeError(w, http.StatusBadRequest, "query é obrigatório")
			return
		}

		userID, meta, ok := parseScope(w, req.ScopeFields)
		if !ok {
			return
		}

		if !checkQueryQuota(w, r, pool, orgID) {
			return
		}

		start := time.Now()
		opts := search.Options{
			Query:    req.Query,
			Limit:    req.Limit,
			Mode:     search.Mode(req.Mode),
			Domain:   req.Domain,
			Project:  metering.SanitizeProjectSlug(req.Project),
			UserID:   userID,
			Metadata: meta,
		}
		opts.Defaults()

		results, err := svc.Search(r.Context(), orgID, opts)
		if err != nil {
			writeInternalError(w, "search", err)
			return
		}

		// Metering: search não metrificava (relatório cego pra /v1/search).
		recordUsage(r.Context(), pool, orgID, 0, "search", "", "", int(time.Since(start).Milliseconds()), map[string]any{
			"results": len(results),
			"mode":    string(opts.Mode),
		})

		var hist []memver.ClosedHit
		if req.IncludeHistory {
			_ = tenant.RunWithTenantReadOnly(r.Context(), pool, orgID, func(tx pgx.Tx) error {
				hist, _ = memver.SearchClosed(r.Context(), tx, orgID, req.Query, opts.Project, userID, 10)
				return nil
			})
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(SearchResponse{
			Query:   req.Query,
			Mode:    string(opts.Mode),
			Results: results,
			Total:   len(results),
			History: hist,
		})
	}
}
