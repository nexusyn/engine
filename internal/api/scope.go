package api

import (
	"encoding/json"
	"errors"
	"net/http"

	"github.com/nexusyn/engine/internal/core/search"
	"github.com/nexusyn/engine/internal/metering"
)

// ScopeFields são os campos de escopo comuns a /v1/search, /v1/query e
// /v1/query/stream: usuário final e filtros de metadata.
type ScopeFields struct {
	// UserID = usuário final do app do cliente. Com user_id, a busca traz as memórias
	// desse usuário + as da org (sem user_id); nunca as de outro usuário. Opcional.
	UserID string `json:"user_id,omitempty"`
	// Filters = filtro sobre o metadata das memórias (ver search.ParseMetaFilter). Opcional.
	Filters json.RawMessage `json:"filters,omitempty"`
}

// parseScope valida os campos de escopo. Em erro, já escreve 400 e devolve ok=false.
// Rodar ANTES do check de quota: pedido inválido não consome cota.
func parseScope(w http.ResponseWriter, f ScopeFields) (userID string, meta *search.MetaFilter, ok bool) {
	userID, err := metering.NormalizeUserID(f.UserID)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return "", nil, false
	}
	meta, err = search.ParseMetaFilter(f.Filters)
	if err != nil {
		if errors.Is(err, search.ErrInvalidFilter) {
			writeError(w, http.StatusBadRequest, err.Error())
		} else {
			writeError(w, http.StatusBadRequest, "filters inválido")
		}
		return "", nil, false
	}
	return userID, meta, true
}
