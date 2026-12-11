//go:build integration

// webhook_integration_test.go — gate da entrega de webhooks (migration 0044).
//
// Cadeia real, com Postgres e River in-process:
//
//	IngestWorker → EmbedBatchWorker (embedder falso) → emitIndexed → WebhookEventWorker
//	→ WebhookDeliveryWorker → POST assinado chega num httptest.Server.
//
// Mais: org sem webhook não gera evento; falha final conta e 10 falhas desativam;
// webhook sem segredo não recebe; ping chega mesmo sem assinatura de evento.
//
// O servidor de teste escuta em 127.0.0.1, que a entrega bloqueia por padrão; o
// worker de teste libera só loopback (allowIP).
package job

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexusyn/engine/internal/secret"
	"github.com/nexusyn/engine/internal/webhook"
)

type receivedHook struct {
	headers http.Header
	body    []byte
}

type hookSink struct {
	mu     sync.Mutex
	got    []receivedHook
	status int
}

func (s *hookSink) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.got = append(s.got, receivedHook{headers: r.Header.Clone(), body: b})
	st := s.status
	s.mu.Unlock()
	if st == 0 {
		st = 204
	}
	w.WriteHeader(st)
}

func (s *hookSink) all() []receivedHook {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]receivedHook(nil), s.got...)
}

func testCipher(t *testing.T) *secret.Cipher {
	t.Helper()
	c, err := secret.New(make([]byte, 32))
	require.NoError(t, err)
	return c
}

func loopbackOnly(a netip.Addr) bool { return a.IsLoopback() }

func addWebhook(ctx context.Context, t *testing.T, admin *pgxpool.Pool, c *secret.Cipher, org int64, url, event string) (int64, string) {
	t.Helper()
	plain, err := webhook.NewSecret()
	require.NoError(t, err)
	enc, err := c.Encrypt(plain)
	require.NoError(t, err)
	var id int64
	require.NoError(t, admin.QueryRow(ctx,
		`INSERT INTO webhooks (organization_id, url, event, secret_enc) VALUES ($1,$2,$3,$4) RETURNING id`,
		org, url, event, enc).Scan(&id))
	return id, plain
}

func startWebhookRiver(ctx context.Context, t *testing.T, pool *pgxpool.Pool, c *secret.Cipher) *river.Client[pgx.Tx] {
	t.Helper()
	workers := river.NewWorkers()
	require.NoError(t, RegisterCoreWorkers(workers, pool, nil))
	require.NoError(t, RegisterEmbedWorker(workers, pool, constEmbedder{}, nil, 50))
	require.NoError(t, river.AddWorkerSafely(workers, &WebhookEventWorker{pool: pool}))
	require.NoError(t, river.AddWorkerSafely(workers, NewWebhookDeliveryWorker(pool, c, loopbackOnly)))
	client, err := NewClient(pool, workers)
	require.NoError(t, err)
	require.NoError(t, client.Start(ctx))
	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = client.Stop(stopCtx)
	})
	return client
}

func TestWebhook_IngestIndexedEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	t.Setenv("NEXUS_WEBHOOK_ALLOW_HTTP", "true") // httptest é http
	ctx := context.Background()
	appURL, adminURL, cleanup := setupPG(ctx, t)
	defer cleanup()
	org := seedOrg(ctx, t, adminURL)
	admin, err := pgxpool.New(ctx, adminURL)
	require.NoError(t, err)
	defer admin.Close()
	require.NoError(t, MigrateUp(ctx, admin))
	_, err = admin.Exec(ctx, `GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA public TO nexus_app;
		GRANT USAGE ON ALL SEQUENCES IN SCHEMA public TO nexus_app`)
	require.NoError(t, err)
	// org 2 sem webhook: não pode gerar evento.
	_, err = admin.Exec(ctx, `INSERT INTO organizations (id, slug, name) VALUES (2, 'org-b', 'Org B')`)
	require.NoError(t, err)

	sink := &hookSink{}
	srv := httptest.NewServer(sink)
	defer srv.Close()
	c := testCipher(t)
	hookID, plain := addWebhook(ctx, t, admin, c, org, srv.URL+"/hook", webhook.EventIngestIndexed)
	// webhook antigo, sem segredo: nunca recebe.
	_, err = admin.Exec(ctx, `INSERT INTO webhooks (organization_id, url, event) VALUES ($1, $2, '*')`, org, srv.URL+"/legacy")
	require.NoError(t, err)

	pool, err := pgxpool.New(ctx, appURL)
	require.NoError(t, err)
	client := startWebhookRiver(ctx, t, pool, c)

	_, err = client.Insert(ctx, IngestArgs{OrganizationID: org, Title: "Pedido", Content: "Pediu o modelo azul",
		UserID: "user-42", Project: "loja"}, nil)
	require.NoError(t, err)
	_, err = client.Insert(ctx, IngestArgs{OrganizationID: 2, Title: "Outra org", Content: "nada a avisar"}, nil)
	require.NoError(t, err)
	// O ingest enfileira o embed com 2s de atraso (agrega lotes).
	require.Eventually(t, func() bool { return len(sink.all()) >= 1 }, 30*time.Second, 200*time.Millisecond,
		"o webhook ingest.indexed não chegou")
	time.Sleep(2 * time.Second) // janela para uma eventual entrega indevida aparecer

	got := sink.all()
	require.Len(t, got, 1, "uma entrega: nem a org sem webhook nem o webhook sem segredo recebem")
	h := got[0]
	assert.Equal(t, webhook.EventIngestIndexed, h.headers.Get(webhook.HeaderEvent))
	assert.NoError(t, webhook.Verify(plain, h.body, h.headers.Get(webhook.HeaderTimestamp),
		h.headers.Get(webhook.HeaderSignature), 5*time.Minute, time.Now()), "assinatura confere com o segredo")

	var payload struct {
		ID             string `json:"id"`
		Event          string `json:"event"`
		OrganizationID int64  `json:"organization_id"`
		Data           struct {
			MemoryID int64  `json:"memory_id"`
			Title    string `json:"title"`
			UserID   string `json:"user_id"`
			Project  string `json:"project"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(h.body, &payload))
	assert.Equal(t, h.headers.Get(webhook.HeaderDelivery), payload.ID)
	assert.Equal(t, org, payload.OrganizationID)
	assert.Equal(t, "Pedido", payload.Data.Title)
	assert.Equal(t, "user-42", payload.Data.UserID)
	assert.Equal(t, "loja", payload.Data.Project)
	assert.NotZero(t, payload.Data.MemoryID)

	var status, failures, nDeliveries int
	require.NoError(t, admin.QueryRow(ctx, `SELECT last_status, failure_count FROM webhooks WHERE id=$1`, hookID).Scan(&status, &failures))
	assert.Equal(t, 204, status)
	assert.Equal(t, 0, failures)
	require.NoError(t, admin.QueryRow(ctx, `SELECT count(*) FROM webhook_deliveries WHERE webhook_id=$1 AND status_code=204`, hookID).Scan(&nDeliveries))
	assert.Equal(t, 1, nDeliveries)

	// Ping: chega mesmo para um webhook que só assina ingest.indexed.
	require.NoError(t, EnqueueWebhookPing(ctx, client, org, hookID))
	require.Eventually(t, func() bool { return len(sink.all()) == 2 }, 15*time.Second, 100*time.Millisecond)
	assert.Equal(t, webhook.EventPing, sink.all()[1].headers.Get(webhook.HeaderEvent))
}

func TestWebhook_FinalFailureCountsAndDisables(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	t.Setenv("NEXUS_WEBHOOK_ALLOW_HTTP", "true")
	ctx := context.Background()
	appURL, adminURL, cleanup := setupPG(ctx, t)
	defer cleanup()
	org := seedOrg(ctx, t, adminURL)
	admin, err := pgxpool.New(ctx, adminURL)
	require.NoError(t, err)
	defer admin.Close()

	sink := &hookSink{status: 500}
	srv := httptest.NewServer(sink)
	defer srv.Close()
	c := testCipher(t)
	hookID, _ := addWebhook(ctx, t, admin, c, org, srv.URL, "*")

	pool, err := pgxpool.New(ctx, appURL)
	require.NoError(t, err)
	w := NewWebhookDeliveryWorker(pool, c, loopbackOnly)
	mk := func(attempt int) *river.Job[WebhookDeliveryArgs] {
		return &river.Job[WebhookDeliveryArgs]{
			JobRow: &rivertype.JobRow{ID: int64(attempt), Attempt: attempt, MaxAttempts: webhookMaxAttempts},
			Args: WebhookDeliveryArgs{OrganizationID: org, WebhookID: hookID, DeliveryID: "dlv_" + strconv.Itoa(attempt),
				Event: webhook.EventIngestIndexed, Payload: json.RawMessage(`{"ok":true}`)},
		}
	}

	// Tentativa intermediária falha: devolve erro (River repete), não conta falha.
	require.Error(t, w.Work(ctx, mk(1)))
	var failures int
	require.NoError(t, admin.QueryRow(ctx, `SELECT failure_count FROM webhooks WHERE id=$1`, hookID).Scan(&failures))
	assert.Equal(t, 0, failures)

	// Backoff 30s → 2min → 10min → 1h.
	assert.InDelta(t, 30, time.Until(w.NextRetry(mk(1))).Seconds(), 2)
	assert.InDelta(t, 3600, time.Until(w.NextRetry(mk(4))).Seconds(), 2)

	// 10 entregas que esgotam as tentativas → desativa.
	for i := 0; i < webhookDisableAfter; i++ {
		require.Error(t, w.Work(ctx, mk(webhookMaxAttempts)))
	}
	var disabled bool
	require.NoError(t, admin.QueryRow(ctx, `SELECT failure_count, disabled_at IS NOT NULL FROM webhooks WHERE id=$1`, hookID).Scan(&failures, &disabled))
	assert.Equal(t, webhookDisableAfter, failures)
	assert.True(t, disabled, "10 falhas seguidas desativam o webhook")

	// Desativado: a próxima entrega é cancelada sem POST.
	before := len(sink.all())
	err = w.Work(ctx, mk(1))
	var cancel *river.JobCancelError
	require.ErrorAs(t, err, &cancel)
	assert.Equal(t, before, len(sink.all()), "webhook desativado não recebe POST")

	// Sucesso zera o contador (após reativar).
	_, err = admin.Exec(ctx, `UPDATE webhooks SET disabled_at = NULL, failure_count = 3 WHERE id=$1`, hookID)
	require.NoError(t, err)
	sink.mu.Lock()
	sink.status = 200
	sink.mu.Unlock()
	require.NoError(t, w.Work(ctx, mk(1)))
	require.NoError(t, admin.QueryRow(ctx, `SELECT failure_count FROM webhooks WHERE id=$1`, hookID).Scan(&failures))
	assert.Equal(t, 0, failures, "uma entrega bem-sucedida zera o contador")

	// URL interna sem liberação de teste: bloqueada e cancelada (sem retry).
	blocked := NewWebhookDeliveryWorker(pool, c, nil)
	err = blocked.Work(ctx, mk(1))
	require.ErrorAs(t, err, &cancel)
	assert.ErrorIs(t, err, webhook.ErrBlockedURL)
}
