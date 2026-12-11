package api

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/nexusyn/engine/internal/core/memver"
	"github.com/nexusyn/engine/internal/core/redact"
	"github.com/nexusyn/engine/internal/job"
	"github.com/nexusyn/engine/internal/metering"
	"github.com/nexusyn/engine/internal/tenant"
)

type memoryUpdateReq struct {
	Title   string  `json:"title,omitempty"`
	Content string  `json:"content"`
	Project string  `json:"project,omitempty"` // reatribui o projeto; vazio = mantém o atual
	Topic   *string `json:"topic,omitempty"`   // ausente = mantém; "" = limpa
}

// MemoryGetHandler — GET /v1/memories/{id}: uma memória com o CONTENT completo
// (a lista só traz preview). Usado pelo editor do dashboard pra pré-preencher.
func MemoryGetHandler(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		id, perr := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if perr != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "invalid id")
			return
		}
		var (
			title, content, domain, agent, project, userID, topic string
			metadata                                              map[string]any
			createdAt                                             time.Time
			found                                                 bool
		)
		err = tenant.RunWithTenantReadOnly(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			e := tx.QueryRow(r.Context(),
				`SELECT p.title, p.content, p.domain, COALESCE(a.slug, ''),
				        COALESCE(p.project, ''), COALESCE(p.user_id, ''), COALESCE(p.topic, ''), p.metadata, p.created_at
				 FROM pages p LEFT JOIN agents a ON a.id = p.agent_id
				 WHERE p.id = $1 AND p.organization_id = $2 AND p.valid_to IS NULL`,
				id, orgID).Scan(&title, &content, &domain, &agent, &project, &userID, &topic, &metadata, &createdAt)
			if errors.Is(e, pgx.ErrNoRows) {
				return nil
			}
			if e != nil {
				return e
			}
			found = true
			return nil
		})
		if err != nil {
			writeInternalError(w, "get", err)
			return
		}
		if !found {
			writeError(w, http.StatusNotFound, "memory not found")
			return
		}
		if metadata == nil {
			metadata = map[string]any{}
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"id": id, "title": title, "content": content, "domain": domain, "agent": agent,
			"project": project, "user_id": userID, "topic": topic, "metadata": metadata, "created_at": createdAt,
		})
	}
}

// MemoryUpdateHandler — PUT /v1/memories/{id}: edita o markdown (content) e/ou
// title de uma memória e RE-EMBEDA. A versão anterior vai para page_revisions
// (GET /v1/memories/{id}/history; POST .../restore volta) e o id não muda.
//
// Editar o texto exige re-chunk + re-embed, senão a busca continua devolvendo o
// conteúdo antigo. As arestas do grafo do texto antigo são invalidadas e o texto
// novo é re-extraído; os derivados (wiki/lição…) que citam a memória são refeitos.
func MemoryUpdateHandler(pool *pgxpool.Pool) http.HandlerFunc {
	insertClient, _ := job.NewInsertOnlyClient(pool) // pra enfileirar o re-embed
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		// AUD-010: paridade com update_memory (MCP) — org suspensa (billing) → 403,
		// independente do enforce de cota. Faltava aqui (só o MCP tinha o gate).
		if !requireOrgActive(w, r, pool, orgID) {
			return
		}
		id, perr := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if perr != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "invalid id")
			return
		}
		var req memoryUpdateReq
		if !decodeJSONBody(w, r, &req) {
			return
		}
		if req.Content == "" {
			writeError(w, http.StatusBadRequest, "content é obrigatório")
			return
		}
		var topicPtr *string
		if req.Topic != nil {
			t, terr := memver.NormalizeTopic(*req.Topic)
			if terr != nil {
				writeError(w, http.StatusBadRequest, terr.Error())
				return
			}
			topicPtr = &t
		}
		// Mesma máscara de segredos do ingest e do update via MCP.
		content, _ := redact.Redact(req.Content)

		var res memver.UpdateResult
		err = tenant.RunWithTenant(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			var e error
			res, e = memver.Update(r.Context(), tx, memver.UpdateInput{
				OrgID: orgID, PageID: id, Title: req.Title, Content: content,
				Project: metering.SanitizeProjectSlug(req.Project), Topic: topicPtr,
			})
			return e
		})
		if err != nil {
			writeInternalError(w, "update", err)
			return
		}
		if !res.Found {
			writeError(w, http.StatusNotFound, "memory not found")
			return
		}
		afterChange(insertClient, orgID, id)
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": "updated", "chunks": res.Chunks, "version_saved": res.Version})
	}
}

// afterChange enfileira re-embed/re-extract e a recompilação dos derivados,
// desacoplado do request (sobrevive ao return).
func afterChange(client *river.Client[pgx.Tx], orgID, pageID int64) {
	if client == nil {
		return
	}
	go func() {
		bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		job.EnqueueAfterChange(bg, client, orgID, pageID)
		job.EnqueueRefreshDerived(bg, client, orgID, pageID)
	}()
}

// MemoryDeleteHandler — DELETE /v1/memories/{id}: remove a memória da busca.
// Soft-delete bi-temporal (valid_to = now() → some dos índices "current") +
// hard-delete dos chunks (sai do recall) + arestas do grafo invalidadas. A page
// fica como histórico (restore desfaz).
func MemoryDeleteHandler(pool *pgxpool.Pool) http.HandlerFunc {
	insertClient, _ := job.NewInsertOnlyClient(pool)
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		// AUD-010: paridade com delete_memory (MCP) — org suspensa (billing) → 403,
		// independente do enforce de cota. Faltava aqui (só o MCP tinha o gate).
		if !requireOrgActive(w, r, pool, orgID) {
			return
		}
		id, perr := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
		if perr != nil || id <= 0 {
			writeError(w, http.StatusBadRequest, "invalid id")
			return
		}
		found := false
		err = tenant.RunWithTenant(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			var e error
			found, e = memver.Close(r.Context(), tx, orgID, id, 0, memver.ReasonDelete)
			return e
		})
		if err != nil {
			writeInternalError(w, "delete", err)
			return
		}
		if !found {
			writeError(w, http.StatusNotFound, "memory not found")
			return
		}
		if insertClient != nil {
			go func() {
				bg, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				job.EnqueueRefreshDerived(bg, insertClient, orgID, id)
			}()
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": "deleted"})
	}
}
