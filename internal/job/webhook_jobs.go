package job

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/nexusyn/engine/internal/secret"
	"github.com/nexusyn/engine/internal/tenant"
	"github.com/nexusyn/engine/internal/webhook"
)

// Política de entrega (decisões de 2026-06-09, docs/plan-2026-06-09-webhooks-delivery.md):
// 5 tentativas por entrega com backoff ~30s → 2min → 10min → 1h; um webhook é
// desativado depois de 10 entregas SEGUIDAS que esgotaram as 5 tentativas.
const (
	webhookQueue          = "webhook"
	webhookMaxAttempts    = 5
	webhookDisableAfter   = 10
	webhookRequestTimeout = 10 * time.Second
	webhookMaxErrLen      = 500
)

var webhookRetryDelays = []time.Duration{30 * time.Second, 2 * time.Minute, 10 * time.Minute, time.Hour}

// ─── Evento ────────────────────────────────────────────────────────────────

// WebhookEventArgs anuncia um evento de uma org. O worker acha os webhooks que
// assinam o evento e cria uma entrega (WebhookDeliveryArgs) para cada um.
//
// Único por args (River): o mesmo evento da mesma página não gera duas rodadas de
// entrega quando dois batches de embed terminam a página ao mesmo tempo.
// ChunkMark (o maior chunk id do TEXTO da página, sem os chunks de fato) muda
// quando a memória é editada e re-chunkada, então uma edição gera um evento novo;
// os fatos indexados depois (Trilha 2.1) não geram um segundo evento.
type WebhookEventArgs struct {
	OrganizationID int64  `json:"organization_id" river:"unique"`
	Event          string `json:"event" river:"unique"`
	PageID         int64  `json:"page_id,omitempty" river:"unique"`
	ChunkMark      int64  `json:"chunk_mark,omitempty" river:"unique"`
	// WebhookID: só no ping — entrega apenas para este webhook.
	WebhookID int64 `json:"webhook_id,omitempty" river:"unique"`
	// Nonce: só no ping — cada ping pedido é um evento distinto.
	Nonce string `json:"nonce,omitempty" river:"unique"`
}

func (WebhookEventArgs) Kind() string { return "webhook_event" }

func (WebhookEventArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       webhookQueue,
		MaxAttempts: 3,
		UniqueOpts:  river.UniqueOpts{ByArgs: true},
	}
}

// WebhookEventWorker expande o evento em entregas.
type WebhookEventWorker struct {
	river.WorkerDefaults[WebhookEventArgs]
	pool *pgxpool.Pool
}

type webhookMemoryData struct {
	MemoryID  int64     `json:"memory_id"`
	Title     string    `json:"title"`
	Domain    string    `json:"domain"`
	Project   string    `json:"project,omitempty"`
	UserID    string    `json:"user_id,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// webhookPayload é o corpo JSON entregue ao cliente.
type webhookPayload struct {
	ID             string    `json:"id"`
	Event          string    `json:"event"`
	CreatedAt      time.Time `json:"created_at"`
	OrganizationID int64     `json:"organization_id"`
	Data           any       `json:"data"`
}

func (w *WebhookEventWorker) Work(ctx context.Context, job *river.Job[WebhookEventArgs]) error {
	a := job.Args
	if a.OrganizationID <= 0 {
		return river.JobCancel(fmt.Errorf("webhook_event: org inválida"))
	}

	var data any
	var hookIDs []int64
	err := tenant.RunWithTenantReadOnly(ctx, w.pool, a.OrganizationID, func(tx pgx.Tx) error {
		switch a.Event {
		case webhook.EventIngestIndexed:
			var d webhookMemoryData
			e := tx.QueryRow(ctx, `
				SELECT id, title, domain, COALESCE(project, ''), COALESCE(user_id, ''), created_at
				FROM pages WHERE id = $1 AND valid_to IS NULL`, a.PageID).
				Scan(&d.MemoryID, &d.Title, &d.Domain, &d.Project, &d.UserID, &d.CreatedAt)
			if errors.Is(e, pgx.ErrNoRows) {
				return nil // memória apagada/substituída antes do evento sair: nada a avisar
			}
			if e != nil {
				return e
			}
			data = d
			rows, e := tx.Query(ctx, `
				SELECT id FROM webhooks
				WHERE active AND disabled_at IS NULL AND secret_enc IS NOT NULL
				  AND event IN ('*', $1)
				ORDER BY id`, a.Event)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var id int64
				if e := rows.Scan(&id); e != nil {
					return e
				}
				hookIDs = append(hookIDs, id)
			}
			return rows.Err()
		case webhook.EventPing:
			data = map[string]any{"message": "Nexusyn webhook test", "webhook_id": a.WebhookID}
			var id int64
			e := tx.QueryRow(ctx, `SELECT id FROM webhooks WHERE id = $1 AND secret_enc IS NOT NULL`, a.WebhookID).Scan(&id)
			if errors.Is(e, pgx.ErrNoRows) {
				return nil
			}
			if e != nil {
				return e
			}
			hookIDs = []int64{id}
			return nil
		default:
			return river.JobCancel(fmt.Errorf("webhook_event: evento desconhecido %q", a.Event))
		}
	})
	if err != nil {
		return err
	}
	if len(hookIDs) == 0 {
		return nil
	}

	client := river.ClientFromContext[pgx.Tx](ctx)
	now := time.Now().UTC()
	for _, hid := range hookIDs {
		did, derr := webhook.NewDeliveryID()
		if derr != nil {
			return derr
		}
		body, merr := json.Marshal(webhookPayload{
			ID: did, Event: a.Event, CreatedAt: now, OrganizationID: a.OrganizationID, Data: data,
		})
		if merr != nil {
			return merr
		}
		if _, ierr := client.Insert(ctx, WebhookDeliveryArgs{
			OrganizationID: a.OrganizationID, WebhookID: hid, DeliveryID: did, Event: a.Event, Payload: body,
		}, nil); ierr != nil {
			return fmt.Errorf("webhook_event: enfileirar entrega: %w", ierr)
		}
	}
	return nil
}

// ─── Entrega ───────────────────────────────────────────────────────────────

// WebhookDeliveryArgs é UMA entrega para UM webhook. Payload já vem pronto e é
// idêntico em todas as tentativas (o cliente deduplica pelo DeliveryID).
type WebhookDeliveryArgs struct {
	OrganizationID int64           `json:"organization_id"`
	WebhookID      int64           `json:"webhook_id"`
	DeliveryID     string          `json:"delivery_id"`
	Event          string          `json:"event"`
	Payload        json.RawMessage `json:"payload"`
}

func (WebhookDeliveryArgs) Kind() string { return "webhook_delivery" }

func (WebhookDeliveryArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: webhookQueue, MaxAttempts: webhookMaxAttempts}
}

// WebhookDeliveryWorker faz o POST assinado e registra cada tentativa.
type WebhookDeliveryWorker struct {
	river.WorkerDefaults[WebhookDeliveryArgs]
	pool      *pgxpool.Pool
	cipher    *secret.Cipher
	http      *http.Client
	allowHTTP bool
	allowIP   func(netip.Addr) bool // só testes
	now       func() time.Time
}

// NewWebhookDeliveryWorker monta o worker. cipher nil = entregas canceladas (o
// segredo fica cifrado e não há como assinar). allowIP libera IPs internos (só testes).
func NewWebhookDeliveryWorker(pool *pgxpool.Pool, cipher *secret.Cipher, allowIP func(netip.Addr) bool) *WebhookDeliveryWorker {
	return &WebhookDeliveryWorker{
		pool:      pool,
		cipher:    cipher,
		http:      webhook.NewHTTPClient(webhookRequestTimeout, allowIP),
		allowHTTP: os.Getenv("NEXUS_WEBHOOK_ALLOW_HTTP") == "true",
		allowIP:   allowIP,
		now:       time.Now,
	}
}

// NextRetry: 30s, 2min, 10min, 1h (job.Attempt = tentativas já feitas, 1-based).
func (w *WebhookDeliveryWorker) NextRetry(job *river.Job[WebhookDeliveryArgs]) time.Time {
	i := job.Attempt - 1
	if i < 0 {
		i = 0
	}
	if i >= len(webhookRetryDelays) {
		i = len(webhookRetryDelays) - 1
	}
	return w.now().Add(webhookRetryDelays[i])
}

func (w *WebhookDeliveryWorker) Timeout(*river.Job[WebhookDeliveryArgs]) time.Duration {
	return webhookRequestTimeout + 20*time.Second
}

func (w *WebhookDeliveryWorker) Work(ctx context.Context, job *river.Job[WebhookDeliveryArgs]) error {
	a := job.Args
	if w.cipher == nil {
		return river.JobCancel(errors.New("webhook_delivery: CONFIG_ENC_KEY ausente — não há como assinar"))
	}

	var rawURL, secretEnc string
	var active, disabled bool
	err := tenant.RunWithTenantReadOnly(ctx, w.pool, a.OrganizationID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
			SELECT url, COALESCE(secret_enc, ''), active, disabled_at IS NOT NULL
			FROM webhooks WHERE id = $1`, a.WebhookID).Scan(&rawURL, &secretEnc, &active, &disabled)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return river.JobCancel(errors.New("webhook_delivery: webhook removido"))
	}
	if err != nil {
		return err
	}
	isPing := a.Event == webhook.EventPing
	if !isPing && (!active || disabled) {
		return river.JobCancel(errors.New("webhook_delivery: webhook inativo ou desativado"))
	}
	if secretEnc == "" {
		return river.JobCancel(errors.New("webhook_delivery: webhook sem segredo (rotacione o segredo)"))
	}
	sec, err := w.cipher.Decrypt(secretEnc)
	if err != nil {
		return river.JobCancel(fmt.Errorf("webhook_delivery: decifrar segredo: %w", err))
	}

	status, dur, deliverErr := w.post(ctx, rawURL, sec, a)
	final := job.Attempt >= job.MaxAttempts
	w.record(ctx, a, job.Attempt, status, deliverErr, dur, isPing, final)

	if deliverErr != nil {
		if errors.Is(deliverErr, webhook.ErrBlockedURL) {
			// URL proibida não melhora com retry.
			return river.JobCancel(deliverErr)
		}
		return deliverErr
	}
	return nil
}

// post faz a requisição. Devolve status (0 = sem resposta), duração e erro.
func (w *WebhookDeliveryWorker) post(ctx context.Context, rawURL, sec string, a WebhookDeliveryArgs) (int, time.Duration, error) {
	start := time.Now()
	u, err := webhook.ValidateURLWith(rawURL, w.allowHTTP, w.allowIP)
	if err != nil {
		return 0, 0, err
	}
	ts := w.now().Unix()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(a.Payload))
	if err != nil {
		return 0, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Nexusyn-Webhooks/1.0")
	req.Header.Set(webhook.HeaderEvent, a.Event)
	req.Header.Set(webhook.HeaderDelivery, a.DeliveryID)
	req.Header.Set(webhook.HeaderTimestamp, fmt.Sprintf("%d", ts))
	req.Header.Set(webhook.HeaderSignature, webhook.Sign(sec, ts, a.Payload))

	resp, err := w.http.Do(req)
	dur := time.Since(start)
	if err != nil {
		return 0, dur, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return resp.StatusCode, dur, fmt.Errorf("webhook respondeu %d", resp.StatusCode)
	}
	return resp.StatusCode, dur, nil
}

// record grava a tentativa e atualiza a saúde do webhook. Falha aqui só loga: o
// resultado da entrega não pode depender do log.
func (w *WebhookDeliveryWorker) record(ctx context.Context, a WebhookDeliveryArgs, attempt, status int, derr error, dur time.Duration, isPing, final bool) {
	var statusArg, errArg any
	if status > 0 {
		statusArg = status
	}
	if derr != nil {
		msg := derr.Error()
		if len(msg) > webhookMaxErrLen {
			msg = msg[:webhookMaxErrLen]
		}
		errArg = msg
	}
	err := tenant.RunWithTenant(ctx, w.pool, a.OrganizationID, func(tx pgx.Tx) error {
		if _, e := tx.Exec(ctx, `
			INSERT INTO webhook_deliveries (organization_id, webhook_id, delivery_id, event, attempt, status_code, error, duration_ms)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
			a.OrganizationID, a.WebhookID, a.DeliveryID, a.Event, attempt, statusArg, errArg, int(dur.Milliseconds())); e != nil {
			return e
		}
		switch {
		case derr == nil:
			_, e := tx.Exec(ctx, `UPDATE webhooks SET last_status = $2, last_delivery_at = now(), failure_count = 0 WHERE id = $1`,
				a.WebhookID, statusArg)
			return e
		case final && !isPing:
			// Entrega esgotou as tentativas: conta uma falha; 10 seguidas desativam.
			_, e := tx.Exec(ctx, `
				UPDATE webhooks SET last_status = $2, last_delivery_at = now(),
				       failure_count = failure_count + 1,
				       disabled_at = CASE WHEN failure_count + 1 >= $3 THEN now() ELSE disabled_at END
				WHERE id = $1`, a.WebhookID, statusArg, webhookDisableAfter)
			return e
		default:
			_, e := tx.Exec(ctx, `UPDATE webhooks SET last_status = $2, last_delivery_at = now() WHERE id = $1`,
				a.WebhookID, statusArg)
			return e
		}
	})
	if err != nil {
		slog.Warn("webhook_delivery: registrar tentativa", "err", err, "webhook_id", a.WebhookID)
	}
}

// ─── Registro e emissão ────────────────────────────────────────────────────

// RegisterWebhookWorkers registra os dois workers. Sempre registrados (não
// dependem de LLM/embed); sem cipher, as entregas são canceladas com log claro.
func RegisterWebhookWorkers(workers *river.Workers, pool *pgxpool.Pool, cipher *secret.Cipher) error {
	if err := river.AddWorkerSafely(workers, &WebhookEventWorker{pool: pool}); err != nil {
		return fmt.Errorf("register WebhookEventWorker: %w", err)
	}
	if err := river.AddWorkerSafely(workers, NewWebhookDeliveryWorker(pool, cipher, nil)); err != nil {
		return fmt.Errorf("register WebhookDeliveryWorker: %w", err)
	}
	return nil
}

// emitIndexed enfileira ingest.indexed para as páginas que ficaram 100% indexadas
// com os chunks deste batch — só nas orgs que têm webhook assinando o evento (a
// checagem vai na mesma query, então org sem webhook não gera fila). Best-effort:
// erro aqui só loga e nunca falha o embed.
func emitIndexed(ctx context.Context, pool *pgxpool.Pool, chunksByOrg map[int64][]int64) {
	if len(chunksByOrg) == 0 {
		return
	}
	type ready struct{ org, page, mark int64 }
	var out []ready
	for org, ids := range chunksByOrg {
		err := tenant.RunWithTenantReadOnly(ctx, pool, org, func(tx pgx.Tx) error {
			rows, e := tx.Query(ctx, `
				SELECT p.page_id, (SELECT max(c3.id) FROM chunks c3 WHERE c3.page_id = p.page_id
				                     AND c3.metadata->>'kind' IS DISTINCT FROM 'fact')
				FROM (SELECT DISTINCT c.page_id FROM chunks c WHERE c.id = ANY($1)) p
				WHERE EXISTS (SELECT 1 FROM webhooks w
				              WHERE w.active AND w.disabled_at IS NULL AND w.secret_enc IS NOT NULL
				                AND w.event IN ('*', $2))
				  AND NOT EXISTS (SELECT 1 FROM chunks c2 WHERE c2.page_id = p.page_id AND c2.embedding IS NULL)`,
				ids, webhook.EventIngestIndexed)
			if e != nil {
				return e
			}
			defer rows.Close()
			for rows.Next() {
				var r ready
				r.org = org
				if e := rows.Scan(&r.page, &r.mark); e != nil {
					return e
				}
				out = append(out, r)
			}
			return rows.Err()
		})
		if err != nil {
			slog.Warn("webhook: checar páginas indexadas", "err", err, "org_id", org)
		}
	}
	if len(out) == 0 {
		return
	}
	client, err := NewInsertOnlyClient(pool)
	if err != nil {
		slog.Warn("webhook: client de enqueue", "err", err)
		return
	}
	for _, r := range out {
		if _, e := client.Insert(ctx, WebhookEventArgs{
			OrganizationID: r.org, Event: webhook.EventIngestIndexed, PageID: r.page, ChunkMark: r.mark,
		}, nil); e != nil {
			slog.Warn("webhook: enfileirar ingest.indexed", "err", e, "org_id", r.org, "page_id", r.page)
		}
	}
}

// EnqueueWebhookPing enfileira uma entrega de teste para um webhook específico.
func EnqueueWebhookPing(ctx context.Context, client *river.Client[pgx.Tx], orgID, webhookID int64) error {
	nonce, err := webhook.NewDeliveryID()
	if err != nil {
		return err
	}
	_, err = client.Insert(ctx, WebhookEventArgs{
		OrganizationID: orgID, Event: webhook.EventPing, WebhookID: webhookID, Nonce: strings.TrimPrefix(nonce, "dlv_"),
	}, nil)
	return err
}
