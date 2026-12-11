package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"

	"github.com/nexusyn/engine/internal/config"
	"github.com/nexusyn/engine/internal/core/ingest"
	"github.com/nexusyn/engine/internal/dateutil"
	"github.com/nexusyn/engine/internal/modelresolver"
	embedprov "github.com/nexusyn/engine/internal/provider/embed"
	"github.com/nexusyn/engine/internal/secret"
)

// runChunkTitles faz o BACKFILL do título no 1º chunk das pages vigentes (o
// ingest novo já grava assim; ver ingest.WithTitle). Recalcula o vetor ANTES de
// gravar e troca texto+vetor no mesmo UPDATE: o chunk nunca fica sem vetor
// (sumir da busca vetorial durante o backfill). Usa o MESMO resolver de embed
// do worker (config da plataforma > .env) → mesmo modelo da busca.
// N2 (altera dados): sem --yes só conta. Idempotente.
func runChunkTitles(args []string) error {
	fs := flag.NewFlagSet("chunk-titles", flag.ContinueOnError)
	org := fs.Int64("org", 0, "organization id (0 = todas)")
	limit := fs.Int("limit", 0, "máximo de chunks (0 = todos)")
	batch := fs.Int("batch", 32, "textos por chamada de embed")
	yes := fs.Bool("yes", false, "aplica de fato (sem isto, só conta)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	ctx := context.Background()
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("config load: %w", err)
	}
	pool, err := pgxpool.New(ctx, cfg.DB.AdminOrDefault())
	if err != nil {
		return fmt.Errorf("db pool: %w", err)
	}
	defer pool.Close()

	q := `SELECT c.id, c.content, p.title FROM chunks c JOIN pages p ON p.id = c.page_id
	       WHERE c.position = 0 AND p.valid_to IS NULL AND c.embedding IS NOT NULL
	         AND COALESCE(c.metadata->>'kind', '') <> 'fact'
	         AND ($1::bigint = 0 OR c.organization_id = $1)
	       ORDER BY c.id`
	rows, err := pool.Query(ctx, q, *org)
	if err != nil {
		return fmt.Errorf("select chunks: %w", err)
	}
	type item struct {
		id             int64
		oldText, title string
		newText        string
	}
	var todo []item
	for rows.Next() {
		var it item
		if e := rows.Scan(&it.id, &it.oldText, &it.title); e != nil {
			rows.Close()
			return e
		}
		if t := ingest.CanonicalFirstChunk(it.title, it.oldText); t != it.oldText {
			it.newText = t
			todo = append(todo, it)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if *limit > 0 && len(todo) > *limit {
		todo = todo[:*limit]
	}
	// Títulos de page com o cabeçalho de prompt "### [id N]" (refresh de 2026-12-11).
	var badTitles int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pages WHERE valid_to IS NULL AND title ~ '^[#[:space:]]*\[id [0-9]+\]'
		   AND ($1::bigint = 0 OR organization_id = $1)`, *org).Scan(&badTitles); err != nil {
		return err
	}
	fmt.Printf("chunk-titles org %d: %d chunks fora da forma canônica, %d títulos com cabeçalho [id N]\n", *org, len(todo), badTitles)
	if *yes && badTitles > 0 {
		rows, err := pool.Query(ctx,
			`SELECT id, title FROM pages WHERE valid_to IS NULL AND title ~ '^[#[:space:]]*\[id [0-9]+\]'
			   AND ($1::bigint = 0 OR organization_id = $1)`, *org)
		if err != nil {
			return err
		}
		type pt struct {
			id    int64
			title string
		}
		var fix []pt
		for rows.Next() {
			var p pt
			if e := rows.Scan(&p.id, &p.title); e != nil {
				rows.Close()
				return e
			}
			fix = append(fix, p)
		}
		rows.Close()
		for _, p := range fix {
			if clean := ingest.CleanTitle(p.title); clean != "" && clean != p.title {
				if _, e := pool.Exec(ctx, `UPDATE pages SET title = $2 WHERE id = $1 AND title = $3`, p.id, clean, p.title); e != nil {
					return fmt.Errorf("title %d: %w", p.id, e)
				}
			}
		}
		fmt.Printf("títulos limpos: %d\n", len(fix))
	}
	if !*yes || len(todo) == 0 {
		if !*yes {
			fmt.Println("(sem --yes: nada alterado)")
		}
		return nil
	}

	cipher, cerr := secret.FromEnv()
	if cerr != nil {
		cipher = nil
	}
	def, err := embedprov.Factory(cfg.Embed)
	if err != nil {
		return fmt.Errorf("embed provider: %w", err)
	}
	prov := modelresolver.New(pool, cipher, *cfg, nil, nil, def, nil).Embed(ctx)
	if prov == nil {
		return fmt.Errorf("sem provider de embed")
	}
	if *batch <= 0 {
		*batch = 32
	}
	done, skipped := 0, 0
	for start := 0; start < len(todo); start += *batch {
		end := min(start+*batch, len(todo))
		part := todo[start:end]
		texts := make([]string, len(part))
		for i, it := range part {
			texts[i] = it.newText
		}
		vecs, e := prov.Embed(ctx, texts, embedprov.InputTypeDocument)
		if e != nil {
			return fmt.Errorf("embed lote %d: %w (aplicados até aqui: %d)", start, e, done)
		}
		if len(vecs) != len(part) {
			return fmt.Errorf("embed lote %d: %d vetores para %d textos", start, len(vecs), len(part))
		}
		for i, it := range part {
			// content = antigo: se o chunk mudou no meio (update concorrente), pula.
			ct, e := pool.Exec(ctx,
				`UPDATE chunks SET content = $2, dates = $3, embedding = $4 WHERE id = $1 AND content = $5`,
				it.id, it.newText, dateutil.DateSearchTokens(it.newText), pgvector.NewVector(vecs[i]), it.oldText)
			if e != nil {
				return fmt.Errorf("update chunk %d: %w", it.id, e)
			}
			if ct.RowsAffected() == 1 {
				done++
			} else {
				skipped++
			}
		}
		slog.Info("chunk-titles", "feitos", done, "pulados", skipped, "total", len(todo))
	}
	fmt.Printf("fim: %d chunks com título, %d pulados (mudaram no meio)\n", done, skipped)
	return nil
}
