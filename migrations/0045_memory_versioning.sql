-- 0045: memória sempre atualizada (estudo docs/estudo-2026-12-11-memoria-sempre-atualizada.md).
--
-- O schema já previa supersede (pages.valid_to + superseded_by, migration 0003),
-- mas nada preenchia superseded_by e o update era in-place sem histórico. Aqui:
--   - page_revisions: cópia da versão anterior a cada update/recompilação/restauração
--     (o id da memória não muda; o histórico fica ao lado).
--   - pages.topic: chave de assunto opcional ("reachyn/prod"). Memória nova com o
--     mesmo (org, project, user_id, topic) substitui a anterior sozinha.
--   - supersede_candidates: decisões da detecção automática (modo sombra/ligado) e
--     da varredura retroativa, para revisão humana antes de aplicar.
--   - índices para seguir a cadeia (superseded_by) e achar derivados por fonte.
--
-- Aditiva e backward-compatible: nenhuma coluna existente muda.

-- +goose Up
-- +goose StatementBegin
ALTER TABLE pages ADD COLUMN topic TEXT;
-- Quando o TEXTO mudou depois de criado (update/restore). transaction_time não
-- serve: muda também ao gravar embedding e entidades. O compile automático usa
-- GREATEST(created_at, content_changed_at) como marca d'água, então memória
-- editada volta a ser destilada.
ALTER TABLE pages ADD COLUMN content_changed_at TIMESTAMPTZ;

CREATE OR REPLACE FUNCTION list_orgs_needing_compile(p_limit integer)
RETURNS TABLE(organization_id bigint)
LANGUAGE sql
SECURITY DEFINER
SET search_path = public
AS $$
    SELECT p.organization_id
    FROM pages p
    LEFT JOIN compile_state cs ON cs.organization_id = p.organization_id
    WHERE p.valid_to IS NULL
      AND p.domain IN ('memory','knowledge')
      AND GREATEST(p.created_at, COALESCE(p.content_changed_at, p.created_at))
          > COALESCE(cs.last_compiled_at, 'epoch'::timestamptz)
    GROUP BY p.organization_id
    ORDER BY p.organization_id
    LIMIT p_limit;
$$;

CREATE INDEX pages_topic_current_idx ON pages(organization_id, topic)
    WHERE valid_to IS NULL AND topic IS NOT NULL;
CREATE INDEX pages_superseded_by_idx ON pages(superseded_by)
    WHERE superseded_by IS NOT NULL;
-- Derivados (compile) que citam uma fonte: metadata.source_page_ids @> '[id]'.
CREATE INDEX pages_compiled_sources_idx ON pages USING gin ((metadata -> 'source_page_ids'))
    WHERE source_type = 'compiled' AND valid_to IS NULL;

CREATE TABLE page_revisions (
    id               BIGSERIAL PRIMARY KEY,
    organization_id  BIGINT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    page_id          BIGINT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    version          INT NOT NULL,                 -- 1 = primeira versão guardada
    title            TEXT NOT NULL,
    content          TEXT NOT NULL,
    project          TEXT,
    metadata         JSONB NOT NULL DEFAULT '{}'::jsonb,
    reason           TEXT NOT NULL,                -- update | compile | refresh | restore
    agent_id         BIGINT REFERENCES agents(id) ON DELETE SET NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    UNIQUE (page_id, version)
);
CREATE INDEX page_revisions_page_idx ON page_revisions(page_id, version DESC);
CREATE INDEX page_revisions_org_idx ON page_revisions(organization_id);

ALTER TABLE page_revisions ENABLE ROW LEVEL SECURITY;
ALTER TABLE page_revisions FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON page_revisions
    USING (organization_id = current_org_id())
    WITH CHECK (organization_id = current_org_id());

CREATE TABLE supersede_candidates (
    id               BIGSERIAL PRIMARY KEY,
    organization_id  BIGINT NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    new_page_id      BIGINT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    old_page_id      BIGINT NOT NULL REFERENCES pages(id) ON DELETE CASCADE,
    verdict          TEXT NOT NULL CHECK (verdict IN ('supersede', 'extends')),
    confidence       REAL NOT NULL DEFAULT 0,
    reason           TEXT NOT NULL DEFAULT '',
    source           TEXT NOT NULL CHECK (source IN ('shadow', 'auto', 'scan')),
    status           TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'applied', 'rejected', 'reverted')),
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    decided_at       TIMESTAMPTZ,
    UNIQUE (new_page_id, old_page_id)
);
CREATE INDEX supersede_candidates_org_status_idx ON supersede_candidates(organization_id, status, created_at DESC);

ALTER TABLE supersede_candidates ENABLE ROW LEVEL SECURITY;
ALTER TABLE supersede_candidates FORCE ROW LEVEL SECURITY;
CREATE POLICY tenant_isolation ON supersede_candidates
    USING (organization_id = current_org_id())
    WITH CHECK (organization_id = current_org_id());

COMMENT ON TABLE page_revisions IS
    'Versões anteriores de uma page (update/compile/refresh/restore). O id da page não muda.';
COMMENT ON TABLE supersede_candidates IS
    'Substituições sugeridas pela detecção automática ou pela varredura; aplicadas na hora (auto) ou após revisão.';
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
CREATE OR REPLACE FUNCTION list_orgs_needing_compile(p_limit integer)
RETURNS TABLE(organization_id bigint)
LANGUAGE sql
SECURITY DEFINER
SET search_path = public
AS $$
    SELECT p.organization_id
    FROM pages p
    LEFT JOIN compile_state cs ON cs.organization_id = p.organization_id
    WHERE p.valid_to IS NULL
      AND p.domain IN ('memory','knowledge')
      AND p.created_at > COALESCE(cs.last_compiled_at, 'epoch'::timestamptz)
    GROUP BY p.organization_id
    ORDER BY p.organization_id
    LIMIT p_limit;
$$;
DROP POLICY IF EXISTS tenant_isolation ON supersede_candidates;
DROP TABLE IF EXISTS supersede_candidates;
DROP POLICY IF EXISTS tenant_isolation ON page_revisions;
DROP TABLE IF EXISTS page_revisions;
DROP INDEX IF EXISTS pages_compiled_sources_idx;
DROP INDEX IF EXISTS pages_superseded_by_idx;
DROP INDEX IF EXISTS pages_topic_current_idx;
ALTER TABLE pages DROP COLUMN IF EXISTS content_changed_at;
ALTER TABLE pages DROP COLUMN IF EXISTS topic;
-- +goose StatementEnd
