package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/nexusyn/engine/internal/config"
	"github.com/nexusyn/engine/internal/core/memver"
	"github.com/nexusyn/engine/internal/job"
	"github.com/nexusyn/engine/internal/provider/llm"
	"github.com/nexusyn/engine/internal/tenant"
)

// runSupersedeScan (Fase 5) compara cada memória vigente da org com as vizinhas
// MAIS ANTIGAS e registra as substituições sugeridas em supersede_candidates
// (source=scan, status=pending). NÃO fecha nada: só gera a fila de revisão e o
// relatório. Aplicar = `nexus supersede-apply` ou a tela de revisão do console.
//
// Custo: 1 chamada do LLM de extração por memória que tenha vizinha na faixa de
// similaridade (0,60–0,92). Idempotente: o par (nova, antiga) é único.
func runSupersedeScan(args []string) error {
	fs := flag.NewFlagSet("supersede-scan", flag.ContinueOnError)
	org := fs.Int64("org", 0, "organization id (obrigatório)")
	project := fs.String("project", "", "só memórias deste projeto (vazio = todos)")
	limit := fs.Int("limit", 0, "máximo de memórias analisadas (0 = todas)")
	conc := fs.Int("concurrency", 3, "chamadas de LLM em paralelo")
	report := fs.String("report", "", "arquivo do relatório markdown (vazio = stdout)")
	onlyReport := fs.Bool("report-only", false, "não chama o LLM; só gera o relatório dos candidatos pendentes")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *org <= 0 {
		return fmt.Errorf("supersede-scan: --org é obrigatório (ex: --org 2)")
	}
	if *conc < 1 || *conc > 8 {
		*conc = 3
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

	if !*onlyReport {
		p, perr := extractionLLM(cfg)
		if perr != nil {
			return perr
		}
		ids, lerr := scanTargets(ctx, pool, *org, *project, *limit)
		if lerr != nil {
			return lerr
		}
		fmt.Fprintf(os.Stderr, "supersede-scan org %d: %d memórias a analisar (LLM %s/%s, %d em paralelo)\n",
			*org, len(ids), p.Name(), p.Model(), *conc)
		var done, cands, fails atomic.Int64
		work := make(chan int64)
		var wg sync.WaitGroup
		for i := 0; i < *conc; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for id := range work {
					out, rerr := job.RunDetect(ctx, pool, p, *org, id, job.DetectShadow, true)
					if rerr != nil {
						fails.Add(1)
						slog.Warn("supersede-scan: falhou", "page_id", id, "err", rerr)
					}
					cands.Add(int64(out.Candidates))
					if n := done.Add(1); n%25 == 0 {
						fmt.Fprintf(os.Stderr, "  %d/%d analisadas, %d candidatos, %d falhas\n", n, len(ids), cands.Load(), fails.Load())
					}
				}
			}()
		}
		for _, id := range ids {
			work <- id
		}
		close(work)
		wg.Wait()
		fmt.Fprintf(os.Stderr, "fim: %d analisadas, %d candidatos novos, %d falhas\n", done.Load(), cands.Load(), fails.Load())
	}

	var w io.Writer = os.Stdout
	if *report != "" {
		f, ferr := os.Create(*report)
		if ferr != nil {
			return fmt.Errorf("report: %w", ferr)
		}
		defer func() { _ = f.Close() }()
		w = f
	}
	return writeScanReport(ctx, pool, w, *org, *project)
}

// scanTargets: memórias/knowledge vigentes, da org (sem user_id), com vetor, mais
// novas primeiro (são elas que tornam as antigas obsoletas).
func scanTargets(ctx context.Context, pool *pgxpool.Pool, org int64, project string, limit int) ([]int64, error) {
	q := `SELECT id FROM pages
	      WHERE organization_id = $1 AND valid_to IS NULL AND domain IN ('memory','knowledge')
	        AND embedding IS NOT NULL AND user_id IS NULL
	        AND ($2 = '' OR project = $2)
	      ORDER BY created_at DESC`
	if limit > 0 {
		q += " LIMIT " + strconv.Itoa(limit)
	}
	rows, err := pool.Query(ctx, q, org, project)
	if err != nil {
		return nil, fmt.Errorf("scan targets: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// writeScanReport agrupa os candidatos pendentes por memória nova.
func writeScanReport(ctx context.Context, pool *pgxpool.Pool, w io.Writer, org int64, project string) error {
	var all []memver.Candidate
	err := tenant.RunWithTenantReadOnly(ctx, pool, org, func(tx pgx.Tx) error {
		for off := 0; ; off += 200 {
			items, _, e := memver.ListCandidates(ctx, tx, org, memver.ListFilter{Status: "pending", Project: project, Limit: 200, Offset: off})
			if e != nil {
				return e
			}
			all = append(all, items...)
			if len(items) < 200 {
				return nil
			}
		}
	})
	if err != nil {
		return fmt.Errorf("report: %w", err)
	}
	type group struct {
		newID    int64
		newTitle string
		newAt    time.Time
		project  string
		items    []memver.Candidate
	}
	groups := map[int64]*group{}
	var nSup, nExt int
	for _, c := range all {
		g := groups[c.NewPageID]
		if g == nil {
			g = &group{newID: c.NewPageID, newTitle: c.NewTitle, newAt: c.NewCreated, project: c.Project}
			groups[c.NewPageID] = g
		}
		g.items = append(g.items, c)
		if c.Verdict == "supersede" {
			nSup++
		} else {
			nExt++
		}
	}
	list := make([]*group, 0, len(groups))
	for _, g := range groups {
		list = append(list, g)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].newAt.After(list[j].newAt) })

	// Erro de escrita do relatório não muda a decisão (o scan já gravou os candidatos).
	pf := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	pf("# Revisão de substituições — org %d\n\n", org)
	pf("Gerado em %s. Pendentes: **%d substituições** e %d complementos, em %d memórias novas.\n\n",
		time.Now().Format("2006-01-02 15:04"), nSup, nExt, len(list))
	pf("Nada foi fechado. Aplicar: tela **Substituições** do console, ou\n")
	pf("`nexus supersede-apply --org %d --ids <ids>` (ou `--all-pending --min-confidence 0.9`), com `--yes`.\n", org)
	pf("Desfazer depois: `restore_memory` / POST /v1/memories/{id}/restore.\n")
	pf("\n")
	for _, g := range list {
		proj := g.project
		if proj == "" {
			proj = "global"
		}
		pf("## #%d %s\n_%s · %s_\n\n", g.newID, oneLine(g.newTitle), g.newAt.Format("2006-01-02"), proj)
		pf("| cand. | ação | memória antiga | conf. | motivo |\n")
		pf("|---:|---|---|---:|---|\n")
		for _, c := range g.items {
			act := "substitui"
			if c.Verdict == "extends" {
				act = "complementa"
			}
			pf("| %d | %s | #%d %s (%s) | %.2f | %s |\n", c.ID, act, c.OldPageID,
				oneLine(c.OldTitle), c.OldCreated.Format("2006-01-02"), c.Confidence, oneLine(c.Reason))
		}
		pf("\n")
	}
	return nil
}

func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	s = strings.ReplaceAll(s, "|", "/")
	if r := []rune(s); len(r) > 120 {
		s = string(r[:120]) + "…"
	}
	return s
}

// runSupersedeApply aplica candidatos (fecha a antiga apontando para a nova).
// N2 (altera dados): sem --yes só mostra o que faria. Desfazer: restore.
func runSupersedeApply(args []string) error {
	fs := flag.NewFlagSet("supersede-apply", flag.ContinueOnError)
	org := fs.Int64("org", 0, "organization id (obrigatório)")
	idsFlag := fs.String("ids", "", "ids de candidatos separados por vírgula")
	allPending := fs.Bool("all-pending", false, "todos os candidatos 'supersede' pendentes acima de --min-confidence")
	minConf := fs.Float64("min-confidence", 0.9, "confiança mínima com --all-pending")
	yes := fs.Bool("yes", false, "aplica de fato (sem isto, só mostra)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *org <= 0 {
		return fmt.Errorf("supersede-apply: --org é obrigatório")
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

	var ids []int64
	for _, part := range strings.Split(*idsFlag, ",") {
		if part = strings.TrimSpace(part); part == "" {
			continue
		}
		id, perr := strconv.ParseInt(part, 10, 64)
		if perr != nil || id <= 0 {
			return fmt.Errorf("id inválido: %q", part)
		}
		ids = append(ids, id)
	}
	if *allPending {
		rows, qerr := pool.Query(ctx,
			`SELECT id FROM supersede_candidates WHERE organization_id = $1 AND status = 'pending'
			   AND verdict = 'supersede' AND confidence >= $2 ORDER BY id`, *org, *minConf)
		if qerr != nil {
			return qerr
		}
		for rows.Next() {
			var id int64
			if e := rows.Scan(&id); e != nil {
				rows.Close()
				return e
			}
			ids = append(ids, id)
		}
		rows.Close()
	}
	if len(ids) == 0 {
		return fmt.Errorf("nenhum candidato: use --ids ou --all-pending")
	}
	fmt.Printf("supersede-apply org %d: %d candidatos\n", *org, len(ids))
	if !*yes {
		fmt.Println("(sem --yes: nada alterado)")
		return nil
	}
	var closed []int64
	applied, skipped := 0, 0
	err = tenant.RunWithTenant(ctx, pool, *org, func(tx pgx.Tx) error {
		for _, id := range ids {
			r, e := memver.ApplyCandidate(ctx, tx, *org, id)
			if e != nil && !errors.Is(e, memver.ErrNotFound) {
				return e
			}
			if r.Applied {
				applied++
				closed = append(closed, r.OldPageID)
				fmt.Printf("  cand %d: #%d fechada → #%d\n", id, r.OldPageID, r.NewPageID)
			} else {
				skipped++
				fmt.Printf("  cand %d: não aplicado (%s)\n", id, r.Note)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("apply: %w", err)
	}
	if client, cerr := job.NewInsertOnlyClient(pool); cerr == nil {
		job.EnqueueRefreshDerived(ctx, client, *org, closed...)
	}
	fmt.Printf("aplicados %d, pulados %d; derivados de %d memórias agendados para recompilar.\n", applied, skipped, len(closed))
	return nil
}

// extractionLLM monta o mesmo LLM de extração do worker (EXTRACT_PROVIDER/MODEL
// com a cadeia de reserva; senão o router global).
func extractionLLM(cfg *config.Config) (llm.Provider, error) {
	p, err := llm.Factory(cfg.LLM)
	if err != nil || p == nil {
		return nil, fmt.Errorf("LLM não configurado: %w", err)
	}
	if cfg.LLM.ExtractProvider != "" {
		if ep, e := llm.BuildForWithFallbacks(cfg.LLM, cfg.LLM.ExtractProvider, cfg.LLM.ExtractModel); e == nil && ep != nil {
			return ep, nil
		}
	}
	return p, nil
}
