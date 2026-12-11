-- 0046: supersede_candidates.confidence REAL → DOUBLE PRECISION.
--
-- REAL guarda 0.95 como 0.9499999881, então `confidence >= 0.95` (comparado em
-- float8/numeric) deixava de fora exatamente os candidatos da faixa — o
-- --min-confidence da CLI e os filtros da revisão erravam a borda. Arredonda
-- para 4 casas na conversão (o LLM devolve no máximo 2).

-- +goose Up
ALTER TABLE supersede_candidates
    ALTER COLUMN confidence TYPE DOUBLE PRECISION USING round(confidence::numeric, 4)::double precision;

-- +goose Down
ALTER TABLE supersede_candidates
    ALTER COLUMN confidence TYPE REAL USING confidence::real;
