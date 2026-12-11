package api

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nexusyn/engine/internal/core/memver"
	"github.com/nexusyn/engine/internal/job"
	"github.com/nexusyn/engine/internal/tenant"
)

// Memória sempre atualizada — histórico, restauração e revisão de substituições.
// docs/estudo-2026-12-11-memoria-sempre-atualizada.md (Fases 1, 4 e 5).

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid id")
		return 0, false
	}
	return id, true
}

// MemoryHistoryHandler — GET /v1/memories/{id}/history: a page (vigente ou não),
// as versões guardadas e a cadeia de substituição nos dois sentidos.
func MemoryHistoryHandler(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var h memver.History
		err = tenant.RunWithTenantReadOnly(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			var e error
			h, e = memver.GetHistory(r.Context(), tx, orgID, id)
			return e
		})
		if errors.Is(err, memver.ErrNotFound) {
			writeError(w, http.StatusNotFound, "memory not found")
			return
		}
		if err != nil {
			writeInternalError(w, "history", err)
			return
		}
		writeJSON(w, http.StatusOK, h)
	}
}

type restoreReq struct {
	Version int `json:"version,omitempty"` // 0 = reabrir a memória fechada
}

// MemoryRestoreHandler — POST /v1/memories/{id}/restore: sem version reabre a
// memória substituída/apagada; com version volta o conteúdo da vigente àquela
// versão (a atual é guardada antes).
func MemoryRestoreHandler(pool *pgxpool.Pool) http.HandlerFunc {
	insertClient, _ := job.NewInsertOnlyClient(pool)
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		if !requireOrgActive(w, r, pool, orgID) {
			return
		}
		id, ok := pathID(w, r)
		if !ok {
			return
		}
		var req restoreReq
		if r.ContentLength != 0 && !decodeJSONBody(w, r, &req) {
			return
		}
		if req.Version < 0 {
			writeError(w, http.StatusBadRequest, "version inválida")
			return
		}
		err = tenant.RunWithTenant(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			_, e := memver.Restore(r.Context(), tx, orgID, id, 0, req.Version)
			return e
		})
		if errors.Is(err, memver.ErrNotFound) {
			writeError(w, http.StatusNotFound, "nothing to restore (memory/version not found or already current)")
			return
		}
		if err != nil {
			writeInternalError(w, "restore", err)
			return
		}
		afterChange(insertClient, orgID, id)
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "status": "restored", "version": req.Version})
	}
}

// SupersedeCandidatesHandler — GET /v1/supersede-candidates?status=&verdict=&project=&limit=&offset=
// Fila de revisão: substituições sugeridas pela detecção (modo sombra) e pela
// varredura retroativa.
func SupersedeCandidatesHandler(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		q := r.URL.Query()
		f := memver.ListFilter{Status: q.Get("status"), Verdict: q.Get("verdict"), Project: q.Get("project")}
		switch f.Status {
		case "", "pending", "applied", "rejected", "reverted":
		default:
			writeError(w, http.StatusBadRequest, "status inválido")
			return
		}
		switch f.Verdict {
		case "", "supersede", "extends":
		default:
			writeError(w, http.StatusBadRequest, "verdict inválido")
			return
		}
		f.Limit, _ = strconv.Atoi(q.Get("limit"))
		f.Offset, _ = strconv.Atoi(q.Get("offset"))
		if f.Offset < 0 {
			f.Offset = 0
		}
		var items []memver.Candidate
		var total int
		err = tenant.RunWithTenantReadOnly(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			var e error
			items, total, e = memver.ListCandidates(r.Context(), tx, orgID, f)
			return e
		})
		if err != nil {
			writeInternalError(w, "candidates", err)
			return
		}
		if items == nil {
			items = []memver.Candidate{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"candidates": items, "total": total})
	}
}

type candidateDecisionReq struct {
	IDs    []int64 `json:"ids"`
	Action string  `json:"action"` // apply | reject
}

const maxDecisionsPerCall = 200

// SupersedeDecideHandler — POST /v1/supersede-candidates/decide {"ids":[…],"action":"apply|reject"}.
// apply fecha a memória antiga apontando para a nova (desfaz com restore).
func SupersedeDecideHandler(pool *pgxpool.Pool) http.HandlerFunc {
	insertClient, _ := job.NewInsertOnlyClient(pool)
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		if !requireOrgActive(w, r, pool, orgID) {
			return
		}
		var req candidateDecisionReq
		if !decodeJSONBody(w, r, &req) {
			return
		}
		if req.Action != "apply" && req.Action != "reject" {
			writeError(w, http.StatusBadRequest, "action deve ser apply ou reject")
			return
		}
		ids := dedupIDs(req.IDs)
		if len(ids) == 0 || len(ids) > maxDecisionsPerCall {
			writeError(w, http.StatusBadRequest, "ids: 1 a 200 ids válidos")
			return
		}
		results := make([]map[string]any, 0, len(ids))
		var closed []int64
		err = tenant.RunWithTenant(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			for _, id := range ids {
				if req.Action == "reject" {
					e := memver.RejectCandidate(r.Context(), tx, orgID, id)
					if errors.Is(e, memver.ErrNotFound) {
						results = append(results, map[string]any{"id": id, "status": "not_pending"})
						continue
					}
					if e != nil {
						return e
					}
					results = append(results, map[string]any{"id": id, "status": "rejected"})
					continue
				}
				res, e := memver.ApplyCandidate(r.Context(), tx, orgID, id)
				if errors.Is(e, memver.ErrNotFound) {
					results = append(results, map[string]any{"id": id, "status": "not_found"})
					continue
				}
				if e != nil {
					return e
				}
				if res.Applied {
					closed = append(closed, res.OldPageID)
				}
				results = append(results, map[string]any{"id": id, "status": "decided", "applied": res.Applied,
					"old_page_id": res.OldPageID, "new_page_id": res.NewPageID, "note": res.Note})
			}
			return nil
		})
		if err != nil {
			writeInternalError(w, "candidates decide", err)
			return
		}
		if len(closed) > 0 && insertClient != nil {
			job.EnqueueRefreshDerived(r.Context(), insertClient, orgID, closed...)
		}
		writeJSON(w, http.StatusOK, map[string]any{"results": results, "closed": len(closed)})
	}
}

func dedupIDs(in []int64) []int64 {
	seen := map[int64]bool{}
	out := make([]int64, 0, len(in))
	for _, id := range in {
		if id > 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
