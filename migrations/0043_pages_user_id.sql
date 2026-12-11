-- 0043: coluna `user_id` em pages — memória por USUÁRIO FINAL dentro da org.
--
-- Caso de uso: um cliente constrói um app em cima do Nexusyn e atende N usuários
-- finais. Antes, o isolamento era só org + projeto, e o cliente precisaria de uma
-- org por usuário final.
--
-- Semântica (espelha `project`, migration 0035):
--   - user_id NULL = memória da org (compartilhada por todos os usuários).
--   - busca COM user_id = X traz as memórias de X + as da org (user_id IS NULL);
--     nunca as de outro usuário.
--   - busca SEM user_id traz tudo (visão do dono da org, comportamento de hoje).
--
-- Backward-compatible: memórias existentes ficam user_id = NULL (= da org).
--
-- É FILTRO DE APLICAÇÃO dentro do tenant, NÃO isolamento RLS. O isolamento
-- cross-tenant (organization_id, FORCE RLS) permanece o único eixo de segurança.

-- +goose Up
-- +goose StatementBegin
ALTER TABLE pages ADD COLUMN user_id TEXT;

-- Espelha pages_project_idx (0035): partial index só nas versões vigentes.
CREATE INDEX pages_user_id_idx ON pages(organization_id, user_id) WHERE valid_to IS NULL;
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
DROP INDEX IF EXISTS pages_user_id_idx;
ALTER TABLE pages DROP COLUMN IF EXISTS user_id;
-- +goose StatementEnd
