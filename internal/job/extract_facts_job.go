package job

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/nexusyn/engine/internal/core/facts"
	"github.com/nexusyn/engine/internal/dateutil"
	"github.com/nexusyn/engine/internal/provider/llm"
	"github.com/nexusyn/engine/internal/tenant"
)

// FactChunkPositionBase é a posição inicial dos chunks de fato (os chunks do
// texto bruto ficam em 0..399 — maxIngestChunks). UNIQUE(page_id, position).
const FactChunkPositionBase = 100_000

// FactExtractionEnabled diz se a ingestão enfileira a extração de fatos atômicos
// (NEXUS_FACT_EXTRACTION=true). OFF por padrão: entra em prod só depois do A/B
// no bench (Trilha 2.1).
func FactExtractionEnabled() bool { return os.Getenv("NEXUS_FACT_EXTRACTION") == "true" }

// ExtractFactsArgs extrai os fatos de UMA página.
type ExtractFactsArgs struct {
	OrganizationID int64 `json:"organization_id" river:"unique"`
	PageID         int64 `json:"page_id" river:"unique"`
}

func (ExtractFactsArgs) Kind() string { return "extract_facts" }

func (ExtractFactsArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		MaxAttempts: 3,
		// Pendente/rodando para a mesma página = um só (edição seguida de edição).
		// O River RECUSA o insert se ByState não contiver pending/available/
		// running/scheduled — sem pending, todo enqueue falhava em silêncio (WARN).
		UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: []rivertype.JobState{
			rivertype.JobStatePending, rivertype.JobStateAvailable, rivertype.JobStateRunning,
			rivertype.JobStateRetryable, rivertype.JobStateScheduled,
		}},
	}
}

// EnqueueExtractFacts agenda a extração (no-op se a flag estiver off).
func EnqueueExtractFacts(ctx context.Context, client *river.Client[pgx.Tx], orgID, pageID int64) error {
	if !FactExtractionEnabled() {
		return nil
	}
	_, err := client.Insert(ctx, ExtractFactsArgs{OrganizationID: orgID, PageID: pageID}, nil)
	return err
}

// ExtractFactsWorker chama o LLM e grava os fatos como chunks kind=fact.
type ExtractFactsWorker struct {
	river.WorkerDefaults[ExtractFactsArgs]
	pool     *pgxpool.Pool
	llm      llm.Provider
	resolver extractResolver
}

func (w *ExtractFactsWorker) Timeout(*river.Job[ExtractFactsArgs]) time.Duration {
	return 10 * time.Minute
}

func (w *ExtractFactsWorker) extractor(ctx context.Context) llm.Provider {
	if w.resolver != nil {
		if p := w.resolver.Extraction(ctx); p != nil {
			return p
		}
	}
	return w.llm
}

// RegisterExtractFactsWorker registra o worker (mesmo LLM da extração de entidades).
func RegisterExtractFactsWorker(workers *river.Workers, pool *pgxpool.Pool, p llm.Provider, resolver extractResolver) error {
	if p == nil {
		return errors.New("ExtractFactsWorker: llm provider nil — não registrado")
	}
	return river.AddWorkerSafely(workers, &ExtractFactsWorker{pool: pool, llm: p, resolver: resolver})
}

func (w *ExtractFactsWorker) Work(ctx context.Context, job *river.Job[ExtractFactsArgs]) error {
	a := job.Args
	var content string
	var createdAt time.Time
	err := tenant.RunWithTenantReadOnly(ctx, w.pool, a.OrganizationID, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT content, created_at FROM pages WHERE id = $1 AND valid_to IS NULL`, a.PageID).
			Scan(&content, &createdAt)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil // apagada/substituída antes de extrair
	}
	if err != nil {
		return fmt.Errorf("extract_facts: page %d: %w", a.PageID, err)
	}
	if content == "" {
		return nil
	}

	found, err := facts.Extract(ctx, w.extractor(ctx), content, createdAt)
	if err != nil {
		return err
	}

	meta, _ := json.Marshal(map[string]any{"kind": "fact"})
	err = tenant.RunWithTenant(ctx, w.pool, a.OrganizationID, func(tx pgx.Tx) error {
		// Idempotente: re-extração substitui os fatos anteriores da página.
		if _, e := tx.Exec(ctx, `DELETE FROM chunks WHERE page_id = $1 AND metadata->>'kind' = 'fact'`, a.PageID); e != nil {
			return e
		}
		// A página pode ter sido substituída entre a leitura e aqui.
		var live bool
		if e := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pages WHERE id = $1 AND valid_to IS NULL)`, a.PageID).Scan(&live); e != nil || !live {
			return e
		}
		for i, f := range found {
			text := facts.ChunkText(f)
			if _, e := tx.Exec(ctx, `
				INSERT INTO chunks (organization_id, page_id, position, content, dates, metadata)
				VALUES ($1, $2, $3, $4, $5, $6::jsonb)`,
				a.OrganizationID, a.PageID, FactChunkPositionBase+i, text, dateutil.DateSearchTokens(text), meta); e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("extract_facts: persist page %d: %w", a.PageID, err)
	}
	slog.Info("extract_facts done", "page_id", a.PageID, "org_id", a.OrganizationID, "facts", len(found))
	if len(found) == 0 {
		return nil
	}
	// Falha em enfileirar o embed não falha o job: os chunks ficam pendentes e o
	// próximo embed batch (de qualquer ingest) os pega.
	if client, cerr := NewInsertOnlyClient(w.pool); cerr == nil {
		_ = EnqueueEmbedBatch(ctx, client, time.Second)
	} else {
		slog.Warn("extract_facts: client de enqueue do embed", "err", cerr)
	}
	return nil
}
