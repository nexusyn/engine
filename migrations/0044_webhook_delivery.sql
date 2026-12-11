-- 0044: entrega de webhooks (plano docs/plan-2026-06-09-webhooks-delivery.md).
--
-- Até aqui a tabela `webhooks` (0017) só guardava a configuração; nada disparava.
-- Esta migration acrescenta o que a entrega precisa:
--   - secret_enc: segredo HMAC do webhook, CIFRADO com CONFIG_ENC_KEY (AES-GCM,
--     internal/secret). Mostrado ao cliente uma única vez, na criação/rotação.
--     NULL = webhook antigo, sem segredo: não recebe entregas até rotacionar.
--   - estado de saúde: last_status, last_delivery_at, failure_count (entregas que
--     esgotaram as 5 tentativas, em sequência) e disabled_at (10 falhas seguidas).
--   - webhook_deliveries: log de cada TENTATIVA (status, erro, latência), com RLS.
--
-- Aditiva e backward-compatible: nenhuma coluna existente muda.

-- +goose Up
-- +goose StatementBegin
ALTER TABLE webhooks
    ADD COLUMN secret_enc       TEXT,
    ADD COLUMN last_status      INT,
    ADD COLUMN last_delivery_at TIMESTAMPTZ,
    ADD COLUMN failure_count    INT NOT NULL DEFAULT 0,
    ADD COLUMN disabled_at      TIMESTAMPTZ;

CREATE TABLE webhook_deliveries (
    id              BIGSERIAL PRIMARY KEY,
    organization_id BIGINT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    webhook_id      BIGINT NOT NULL REFERENCES webhooks(id) ON DELETE CASCADE,
    delivery_id     TEXT NOT NULL,          -- id estável da entrega (igual em todas as tentativas)
    event           TEXT NOT NULL,
    attempt         INT NOT NULL,
    status_code     INT,                    -- NULL = não houve resposta HTTP (rede/timeout/bloqueio)
    error           TEXT,
    duration_ms     INT,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE INDEX webhook_deliveries_hook_idx ON webhook_deliveries(webhook_id, created_at DESC);

ALTER TABLE webhook_deliveries ENABLE ROW LEVEL SECURITY;
ALTER TABLE webhook_deliveries FORCE ROW LEVEL SECURITY;

CREATE POLICY tenant_isolation ON webhook_deliveries
    USING (organization_id = current_org_id())
    WITH CHECK (organization_id = current_org_id());

COMMENT ON TABLE webhooks IS
    'Webhooks por org. Entrega assinada (HMAC-SHA256) via jobs River webhook_event/webhook_delivery.';
COMMENT ON TABLE webhook_deliveries IS
    'Log de tentativas de entrega de webhook (uma linha por tentativa).';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP POLICY IF EXISTS tenant_isolation ON webhook_deliveries;
DROP TABLE IF EXISTS webhook_deliveries;
ALTER TABLE webhooks
    DROP COLUMN IF EXISTS secret_enc,
    DROP COLUMN IF EXISTS last_status,
    DROP COLUMN IF EXISTS last_delivery_at,
    DROP COLUMN IF EXISTS failure_count,
    DROP COLUMN IF EXISTS disabled_at;
-- +goose StatementEnd
