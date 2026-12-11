package api

import (
	"errors"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nexusyn/engine/internal/job"
	"github.com/nexusyn/engine/internal/secret"
	"github.com/nexusyn/engine/internal/tenant"
	"github.com/nexusyn/engine/internal/webhook"
)

// maxWebhooksPerOrg limita quantos webhooks uma org cadastra (cada evento vira uma
// entrega por webhook — teto anti-amplificação).
const maxWebhooksPerOrg = 20

type webhookItem struct {
	ID             int64      `json:"id"`
	URL            string     `json:"url"`
	Event          string     `json:"event"`
	Active         bool       `json:"active"`
	HasSecret      bool       `json:"has_secret"` // false = webhook antigo: rotacione o segredo para receber entregas
	LastStatus     *int       `json:"last_status"`
	LastDeliveryAt *time.Time `json:"last_delivery_at"`
	FailureCount   int        `json:"failure_count"`
	DisabledAt     *time.Time `json:"disabled_at"` // != nil = desativado após falhas seguidas
	CreatedAt      time.Time  `json:"created_at"`
	// Secret só aparece na criação e na rotação — nunca na listagem.
	Secret string `json:"secret,omitempty"`
}

const webhookCols = `id, url, event, active, secret_enc IS NOT NULL, last_status, last_delivery_at,
	failure_count, disabled_at, created_at`

func scanWebhook(row pgx.Row, h *webhookItem) error {
	return row.Scan(&h.ID, &h.URL, &h.Event, &h.Active, &h.HasSecret, &h.LastStatus, &h.LastDeliveryAt,
		&h.FailureCount, &h.DisabledAt, &h.CreatedAt)
}

func webhookAllowHTTP() bool { return os.Getenv("NEXUS_WEBHOOK_ALLOW_HTTP") == "true" }

func webhookIDParam(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusBadRequest, "invalid webhook id")
		return 0, false
	}
	return id, true
}

// WebhooksListHandler — GET /v1/webhooks: lista os webhooks da org (sem o segredo).
func WebhooksListHandler(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		pg := parsePageParams(r, 100, 500)
		out := []webhookItem{}
		total := 0
		err = tenant.RunWithTenantReadOnly(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			if e := tx.QueryRow(r.Context(),
				`SELECT count(*) FROM webhooks WHERE organization_id = $1`, orgID).Scan(&total); e != nil {
				return e
			}
			rows, qerr := tx.Query(r.Context(),
				`SELECT `+webhookCols+` FROM webhooks
				 WHERE organization_id = $1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`, orgID, pg.Limit, pg.Offset)
			if qerr != nil {
				return qerr
			}
			defer rows.Close()
			for rows.Next() {
				var h webhookItem
				if serr := scanWebhook(rows, &h); serr != nil {
					return serr
				}
				out = append(out, h)
			}
			return rows.Err()
		})
		if err != nil {
			writeInternalError(w, "webhooks list", err)
			return
		}
		writeJSON(w, http.StatusOK, withPageMeta(
			map[string]any{"count": len(out), "webhooks": out},
			total, pg.Limit, pg.Offset, len(out)))
	}
}

type createWebhookReq struct {
	URL   string `json:"url"`
	Event string `json:"event"`
}

// newEncryptedSecret gera o segredo e devolve (claro, cifrado). O claro só vai na
// resposta; o banco guarda o cifrado.
func newEncryptedSecret(cipher *secret.Cipher) (string, string, error) {
	plain, err := webhook.NewSecret()
	if err != nil {
		return "", "", err
	}
	enc, err := cipher.Encrypt(plain)
	if err != nil {
		return "", "", err
	}
	return plain, enc, nil
}

// WebhookCreateHandler — POST /v1/webhooks {url, event}. Devolve o `secret` UMA vez.
// Exige CONFIG_ENC_KEY (o segredo é guardado cifrado); sem ela → 503.
func WebhookCreateHandler(pool *pgxpool.Pool, cipher *secret.Cipher) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		if cipher == nil {
			writeError(w, http.StatusServiceUnavailable, "webhooks indisponíveis: o servidor está sem CONFIG_ENC_KEY")
			return
		}
		var req createWebhookReq
		if !decodeJSONBody(w, r, &req) {
			return
		}
		u, verr := webhook.ValidateURL(req.URL, webhookAllowHTTP())
		if verr != nil {
			writeError(w, http.StatusBadRequest, verr.Error())
			return
		}
		if req.Event == "" {
			req.Event = webhook.EventAll
		}
		if !webhook.SubscribableEvents[req.Event] {
			writeError(w, http.StatusBadRequest, "event inválido: use \"*\" ou \"ingest.indexed\"")
			return
		}
		plain, enc, serr := newEncryptedSecret(cipher)
		if serr != nil {
			writeInternalError(w, "webhook secret", serr)
			return
		}
		var h webhookItem
		var full bool
		err = tenant.RunWithTenant(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			var n int
			if e := tx.QueryRow(r.Context(), `SELECT count(*) FROM webhooks WHERE organization_id = $1`, orgID).Scan(&n); e != nil {
				return e
			}
			if n >= maxWebhooksPerOrg {
				full = true
				return nil
			}
			return scanWebhook(tx.QueryRow(r.Context(),
				`INSERT INTO webhooks (organization_id, url, event, secret_enc) VALUES ($1, $2, $3, $4)
				 RETURNING `+webhookCols,
				orgID, u.String(), req.Event, enc), &h)
		})
		if err != nil {
			writeInternalError(w, "webhook create", err)
			return
		}
		if full {
			writeError(w, http.StatusConflict, "limite de "+strconv.Itoa(maxWebhooksPerOrg)+" webhooks por organização")
			return
		}
		h.Secret = plain
		writeJSON(w, http.StatusCreated, h)
	}
}

// WebhookDeleteHandler — DELETE /v1/webhooks/{id}.
func WebhookDeleteHandler(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		id, ok := webhookIDParam(w, r)
		if !ok {
			return
		}
		var deleted int64
		err = tenant.RunWithTenant(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			ct, derr := tx.Exec(r.Context(),
				`DELETE FROM webhooks WHERE id = $1 AND organization_id = $2`, id, orgID)
			if derr != nil {
				return derr
			}
			deleted = ct.RowsAffected()
			return nil
		})
		if err != nil {
			writeInternalError(w, "webhook delete", err)
			return
		}
		if deleted == 0 {
			writeError(w, http.StatusNotFound, "webhook não encontrado")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"status": "deleted", "id": id})
	}
}

// WebhookRotateSecretHandler — POST /v1/webhooks/{id}/rotate-secret: troca o
// segredo e devolve o novo UMA vez. O antigo deixa de valer na hora.
func WebhookRotateSecretHandler(pool *pgxpool.Pool, cipher *secret.Cipher) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		if cipher == nil {
			writeError(w, http.StatusServiceUnavailable, "webhooks indisponíveis: o servidor está sem CONFIG_ENC_KEY")
			return
		}
		id, ok := webhookIDParam(w, r)
		if !ok {
			return
		}
		plain, enc, serr := newEncryptedSecret(cipher)
		if serr != nil {
			writeInternalError(w, "webhook secret", serr)
			return
		}
		var h webhookItem
		err = tenant.RunWithTenant(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			return scanWebhook(tx.QueryRow(r.Context(),
				`UPDATE webhooks SET secret_enc = $3 WHERE id = $1 AND organization_id = $2 RETURNING `+webhookCols,
				id, orgID, enc), &h)
		})
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "webhook não encontrado")
			return
		}
		if err != nil {
			writeInternalError(w, "webhook rotate", err)
			return
		}
		h.Secret = plain
		writeJSON(w, http.StatusOK, h)
	}
}

// WebhookEnableHandler — POST /v1/webhooks/{id}/enable: reativa um webhook
// desativado por falhas (zera o contador) ou pausado.
func WebhookEnableHandler(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		id, ok := webhookIDParam(w, r)
		if !ok {
			return
		}
		var h webhookItem
		err = tenant.RunWithTenant(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			return scanWebhook(tx.QueryRow(r.Context(),
				`UPDATE webhooks SET active = true, disabled_at = NULL, failure_count = 0
				 WHERE id = $1 AND organization_id = $2 RETURNING `+webhookCols, id, orgID), &h)
		})
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "webhook não encontrado")
			return
		}
		if err != nil {
			writeInternalError(w, "webhook enable", err)
			return
		}
		writeJSON(w, http.StatusOK, h)
	}
}

// WebhookPingHandler — POST /v1/webhooks/{id}/ping: enfileira uma entrega de teste
// (evento webhook.ping). O resultado aparece em /v1/webhooks/{id}/deliveries.
func WebhookPingHandler(pool *pgxpool.Pool) http.HandlerFunc {
	insertClient, cerr := job.NewInsertOnlyClient(pool)
	return func(w http.ResponseWriter, r *http.Request) {
		if cerr != nil {
			writeInternalError(w, "river init failed", cerr)
			return
		}
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		id, ok := webhookIDParam(w, r)
		if !ok {
			return
		}
		var hasSecret bool
		err = tenant.RunWithTenantReadOnly(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			return tx.QueryRow(r.Context(),
				`SELECT secret_enc IS NOT NULL FROM webhooks WHERE id = $1 AND organization_id = $2`, id, orgID).Scan(&hasSecret)
		})
		if errors.Is(err, pgx.ErrNoRows) {
			writeError(w, http.StatusNotFound, "webhook não encontrado")
			return
		}
		if err != nil {
			writeInternalError(w, "webhook ping", err)
			return
		}
		if !hasSecret {
			writeError(w, http.StatusConflict, "webhook sem segredo: rotacione o segredo antes de testar")
			return
		}
		if err := job.EnqueueWebhookPing(r.Context(), insertClient, orgID, id); err != nil {
			writeInternalError(w, "webhook ping enqueue", err)
			return
		}
		writeJSON(w, http.StatusAccepted, map[string]any{"status": "queued", "id": id})
	}
}

type webhookDelivery struct {
	DeliveryID string    `json:"delivery_id"`
	Event      string    `json:"event"`
	Attempt    int       `json:"attempt"`
	StatusCode *int      `json:"status_code"`
	Error      *string   `json:"error"`
	DurationMs *int      `json:"duration_ms"`
	CreatedAt  time.Time `json:"created_at"`
}

// WebhookDeliveriesHandler — GET /v1/webhooks/{id}/deliveries: últimas tentativas.
func WebhookDeliveriesHandler(pool *pgxpool.Pool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		orgID, err := tenant.OrgIDFromContext(r.Context())
		if err != nil {
			writeError(w, http.StatusUnauthorized, "no tenant in context")
			return
		}
		id, ok := webhookIDParam(w, r)
		if !ok {
			return
		}
		pg := parsePageParams(r, 50, 200)
		out := []webhookDelivery{}
		err = tenant.RunWithTenantReadOnly(r.Context(), pool, orgID, func(tx pgx.Tx) error {
			rows, qerr := tx.Query(r.Context(), `
				SELECT delivery_id, event, attempt, status_code, error, duration_ms, created_at
				FROM webhook_deliveries WHERE webhook_id = $1 AND organization_id = $2
				ORDER BY created_at DESC, id DESC LIMIT $3 OFFSET $4`, id, orgID, pg.Limit, pg.Offset)
			if qerr != nil {
				return qerr
			}
			defer rows.Close()
			for rows.Next() {
				var d webhookDelivery
				if serr := rows.Scan(&d.DeliveryID, &d.Event, &d.Attempt, &d.StatusCode, &d.Error, &d.DurationMs, &d.CreatedAt); serr != nil {
					return serr
				}
				out = append(out, d)
			}
			return rows.Err()
		})
		if err != nil {
			writeInternalError(w, "webhook deliveries", err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"deliveries": out, "count": len(out), "limit": pg.Limit, "offset": pg.Offset})
	}
}
