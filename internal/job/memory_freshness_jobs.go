package job

// Memória sempre atualizada (docs/estudo-2026-12-11-memoria-sempre-atualizada.md):
//
//   - DetectSupersedeJob (Fase 2): depois do ingest, compara a memória nova com as
//     5 vigentes mais parecidas (mesmo escopo) e pergunta ao LLM se ela substitui
//     alguma. NEXUS_SUPERSEDE_DETECT = off (padrão) | shadow (só registra em
//     supersede_candidates) | on (fecha as de confiança alta e registra o resto).
//   - RefreshDerivedJob (Fase 3): quando uma fonte é fechada, editada ou
//     restaurada, as páginas derivadas (wiki/lição/decisão/erro) que a citam em
//     metadata.source_page_ids são refeitas com a informação atual.
//     NEXUS_DERIVED_REFRESH=off desliga (padrão: ligado quando há LLM no worker).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/nexusyn/engine/internal/core/memver"
	"github.com/nexusyn/engine/internal/core/supersede"
	"github.com/nexusyn/engine/internal/provider/llm"
	"github.com/nexusyn/engine/internal/tenant"
)

// Modos da detecção automática.
const (
	DetectOff    = "off"
	DetectShadow = "shadow"
	DetectOn     = "on"
)

// SupersedeDetectMode lê NEXUS_SUPERSEDE_DETECT (off | shadow | on). Padrão off.
func SupersedeDetectMode() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("NEXUS_SUPERSEDE_DETECT"))) {
	case DetectShadow:
		return DetectShadow
	case DetectOn:
		return DetectOn
	default:
		return DetectOff
	}
}

// SupersedeMinConfidence: confiança mínima para o modo on fechar sozinho
// (NEXUS_SUPERSEDE_MIN_CONFIDENCE, padrão 0.85). Abaixo disso vira candidato.
func SupersedeMinConfidence() float64 {
	if v, err := strconv.ParseFloat(os.Getenv("NEXUS_SUPERSEDE_MIN_CONFIDENCE"), 64); err == nil && v > 0 && v <= 1 {
		return v
	}
	return 0.85
}

// DerivedRefreshEnabled: NEXUS_DERIVED_REFRESH=off desliga a recompilação.
func DerivedRefreshEnabled() bool {
	return strings.ToLower(os.Getenv("NEXUS_DERIVED_REFRESH")) != "off"
}

// Faixa de vizinhança da detecção: mais parecido que isto é paráfrase (o dedup do
// ingest já fecha, ≥ 0,92); menos parecido que detectMaxCosineDist é outro assunto.
const (
	detectMaxCosineDist = 0.40 // similaridade ≥ 0,60
	detectNeighbors     = 5
	refreshMaxPerSource = 10 // derivados refeitos por fonte alterada (teto de custo)
	refreshDebounce     = 2 * time.Minute
)

var activeStates = []rivertype.JobState{
	rivertype.JobStatePending, rivertype.JobStateAvailable, rivertype.JobStateRunning,
	rivertype.JobStateRetryable, rivertype.JobStateScheduled,
}

// detectDomains: só memória bruta e conhecimento são comparados (guideline e skill
// são curados à mão; derivados têm o próprio refresh).
func detectDomain(d string) bool { return d == "memory" || d == "knowledge" }

// ─────────────────────────────────────────────────────────────────────────────
// Enfileiramento compartilhado (ingest, HTTP, MCP, candidatos)
// ─────────────────────────────────────────────────────────────────────────────

// EnqueueAfterChange agenda o que uma page precisa depois de o texto mudar
// (update/restore/refresh): re-embed, re-extração de entidades e de fatos.
func EnqueueAfterChange(ctx context.Context, client *river.Client[pgx.Tx], orgID, pageID int64) {
	if client == nil {
		return
	}
	if err := EnqueueEmbedBatch(ctx, client, 1*time.Second); err != nil {
		slog.Warn("after change: enqueue embed", "err", err, "page_id", pageID)
	}
	if err := EnqueueExtractEntities(ctx, client, orgID, pageID); err != nil {
		slog.Warn("after change: enqueue entities", "err", err, "page_id", pageID)
	}
	if err := EnqueueExtractFacts(ctx, client, orgID, pageID); err != nil {
		slog.Warn("after change: enqueue facts", "err", err, "page_id", pageID)
	}
}

// RefreshDerivedArgs refaz os derivados de UMA fonte alterada.
type RefreshDerivedArgs struct {
	OrganizationID int64 `json:"organization_id" river:"unique"`
	SourcePageID   int64 `json:"source_page_id" river:"unique"`
}

func (RefreshDerivedArgs) Kind() string { return "refresh_derived" }

func (RefreshDerivedArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       "compile",
		MaxAttempts: 3,
		UniqueOpts:  river.UniqueOpts{ByArgs: true, ByState: activeStates},
	}
}

// EnqueueRefreshDerived agenda (com debounce de 2 min: várias edições seguidas
// viram uma recompilação) a recompilação dos derivados de cada fonte.
func EnqueueRefreshDerived(ctx context.Context, client *river.Client[pgx.Tx], orgID int64, sourceIDs ...int64) {
	if client == nil || !DerivedRefreshEnabled() {
		return
	}
	for _, id := range sourceIDs {
		if id <= 0 {
			continue
		}
		if _, err := client.Insert(ctx, RefreshDerivedArgs{OrganizationID: orgID, SourcePageID: id},
			&river.InsertOpts{ScheduledAt: time.Now().Add(refreshDebounce)}); err != nil {
			slog.Warn("enqueue refresh_derived", "err", err, "org_id", orgID, "source_page_id", id)
		}
	}
}

// DetectSupersedeArgs compara UMA memória nova com as vizinhas.
type DetectSupersedeArgs struct {
	OrganizationID int64 `json:"organization_id" river:"unique"`
	PageID         int64 `json:"page_id" river:"unique"`
	// Scan = chamado pela varredura retroativa: só registra (status pending),
	// nunca fecha, independente do modo.
	Scan bool `json:"scan,omitempty"`
}

func (DetectSupersedeArgs) Kind() string { return "detect_supersede" }

func (DetectSupersedeArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{
		Queue:       "default",
		MaxAttempts: 2,
		UniqueOpts:  river.UniqueOpts{ByArgs: true, ByState: activeStates},
	}
}

// EnqueueDetectSupersede agenda a detecção (no-op com o modo off). Espera o
// re-embed da page (o vetor page-level já vem do ingest quando há embed).
func EnqueueDetectSupersede(ctx context.Context, client *river.Client[pgx.Tx], orgID, pageID int64) {
	if client == nil || SupersedeDetectMode() == DetectOff {
		return
	}
	if _, err := client.Insert(ctx, DetectSupersedeArgs{OrganizationID: orgID, PageID: pageID}, nil); err != nil {
		slog.Warn("enqueue detect_supersede", "err", err, "org_id", orgID, "page_id", pageID)
	}
}

// ─────────────────────────────────────────────────────────────────────────────
// Detecção (Fase 2)
// ─────────────────────────────────────────────────────────────────────────────

// DetectSupersedeWorker chama o LLM de extração (barato) para decidir.
type DetectSupersedeWorker struct {
	river.WorkerDefaults[DetectSupersedeArgs]
	pool     *pgxpool.Pool
	llm      llm.Provider
	resolver extractResolver
}

func (w *DetectSupersedeWorker) Timeout(*river.Job[DetectSupersedeArgs]) time.Duration {
	return 5 * time.Minute
}

func (w *DetectSupersedeWorker) provider(ctx context.Context) llm.Provider {
	if w.resolver != nil {
		if p := w.resolver.Extraction(ctx); p != nil {
			return p
		}
	}
	return w.llm
}

// DetectOutcome resume uma detecção (usado pelo worker e pela varredura).
type DetectOutcome struct {
	Neighbors  int
	Candidates int
	Closed     []int64
}

func (w *DetectSupersedeWorker) Work(ctx context.Context, job *river.Job[DetectSupersedeArgs]) error {
	mode := SupersedeDetectMode()
	if job.Args.Scan {
		mode = DetectShadow
	}
	if mode == DetectOff {
		return nil
	}
	out, err := RunDetect(ctx, w.pool, w.provider(ctx), job.Args.OrganizationID, job.Args.PageID, mode, job.Args.Scan)
	if err != nil {
		return err
	}
	if len(out.Closed) > 0 {
		client, cerr := NewInsertOnlyClient(w.pool)
		if cerr == nil {
			EnqueueRefreshDerived(ctx, client, job.Args.OrganizationID, out.Closed...)
		}
	}
	return nil
}

// RunDetect compara a page com as vizinhas mais antigas e registra/aplica.
// mode shadow só registra; on fecha as de confiança ≥ SupersedeMinConfidence.
// scan marca os registros como source=scan (varredura retroativa).
func RunDetect(ctx context.Context, pool *pgxpool.Pool, p llm.Provider, orgID, pageID int64, mode string, scan bool) (DetectOutcome, error) {
	var out DetectOutcome
	if p == nil {
		return out, errors.New("detect_supersede: sem LLM")
	}
	var (
		newDoc          supersede.Doc
		domain          string
		project, userID *string
		createdAt       time.Time
		hasVec          bool
		neighbors       []supersede.Doc
	)
	err := tenant.RunWithTenantReadOnly(ctx, pool, orgID, func(tx pgx.Tx) error {
		e := tx.QueryRow(ctx,
			`SELECT title, content, domain, project, user_id, created_at, embedding IS NOT NULL
			 FROM pages WHERE id = $1 AND organization_id = $2 AND valid_to IS NULL`, pageID, orgID).
			Scan(&newDoc.Title, &newDoc.Content, &domain, &project, &userID, &createdAt, &hasVec)
		if e != nil {
			return e
		}
		newDoc.ID = pageID
		newDoc.CreatedAt = createdAt.Format("2006-01-02 15:04")
		if !hasVec || !detectDomain(domain) {
			return nil
		}
		rows, e := tx.Query(ctx,
			`WITH me AS (SELECT embedding AS v FROM pages WHERE id = $2 AND organization_id = $1)
			 SELECT id, title, content, created_at FROM (
			   SELECT p.id, p.title, p.content, p.created_at, p.embedding <=> me.v AS dist FROM pages p, me
			   WHERE p.organization_id = $1 AND p.domain = $3 AND p.valid_to IS NULL AND p.id <> $2
			     AND p.embedding IS NOT NULL AND p.created_at <= $4
			     AND p.project IS NOT DISTINCT FROM $5 AND p.user_id IS NOT DISTINCT FROM $6
			   ORDER BY p.embedding <=> me.v LIMIT $7) n
			 WHERE dist <= $8 ORDER BY dist`,
			orgID, pageID, domain, createdAt, project, userID, detectNeighbors, detectMaxCosineDist)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var d supersede.Doc
			var c time.Time
			if e := rows.Scan(&d.ID, &d.Title, &d.Content, &c); e != nil {
				return e
			}
			d.CreatedAt = c.Format("2006-01-02 15:04")
			neighbors = append(neighbors, d)
		}
		return rows.Err()
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return out, nil // fechada/apagada antes da detecção
	}
	if err != nil {
		return out, fmt.Errorf("detect_supersede: load: %w", err)
	}
	out.Neighbors = len(neighbors)
	if len(neighbors) == 0 {
		return out, nil
	}

	cctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	decisions, err := supersede.Detect(cctx, p, newDoc, neighbors)
	cancel()
	if err != nil {
		return out, fmt.Errorf("detect_supersede: llm: %w", err)
	}
	minConf := SupersedeMinConfidence()
	source := memver.SourceShadow
	if scan {
		source = memver.SourceScan
	} else if mode == DetectOn {
		source = memver.SourceAuto
	}
	err = tenant.RunWithTenant(ctx, pool, orgID, func(tx pgx.Tx) error {
		for _, d := range decisions {
			if d.Verdict == supersede.VerdictKeep {
				continue
			}
			apply := !scan && mode == DetectOn && d.Verdict == supersede.VerdictSupersede && d.Confidence >= minConf
			status := "pending"
			if apply {
				closed, e := memver.Close(ctx, tx, orgID, d.ID, pageID, memver.ReasonAuto)
				if e != nil {
					return e
				}
				if closed {
					out.Closed = append(out.Closed, d.ID)
				}
				status = "applied"
			} else if !scan && mode == DetectOn && d.Verdict == supersede.VerdictExtends {
				status = "rejected" // extends no modo on não pede revisão: é só relação
			}
			id, e := memver.RecordCandidate(ctx, tx, orgID, pageID, d.ID, d.Verdict, d.Confidence, d.Reason, source, status)
			if e != nil {
				return e
			}
			if id > 0 {
				out.Candidates++
			}
		}
		return nil
	})
	if err != nil {
		return out, fmt.Errorf("detect_supersede: persist: %w", err)
	}
	slog.Info("detect_supersede done", "org_id", orgID, "page_id", pageID, "mode", mode, "scan", scan,
		"neighbors", out.Neighbors, "candidates", out.Candidates, "closed", len(out.Closed))
	return out, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Recompilação dos derivados (Fase 3)
// ─────────────────────────────────────────────────────────────────────────────

// RefreshDerivedWorker usa o LLM do compile.
type RefreshDerivedWorker struct {
	river.WorkerDefaults[RefreshDerivedArgs]
	pool *pgxpool.Pool
	llm  llm.Provider
}

func (w *RefreshDerivedWorker) Timeout(*river.Job[RefreshDerivedArgs]) time.Duration {
	return 20 * time.Minute
}

func (w *RefreshDerivedWorker) Work(ctx context.Context, job *river.Job[RefreshDerivedArgs]) error {
	client, _ := NewInsertOnlyClient(w.pool)
	_, err := RunRefreshDerived(ctx, w.pool, client, w.llm, job.Args.OrganizationID, job.Args.SourcePageID)
	return err
}

// RefreshOutcome resume uma recompilação.
type RefreshOutcome struct {
	Derived   int
	Rewritten int
	Unchanged int
	Retired   int
	Failed    int
}

type derivedPage struct {
	id        int64
	title     string
	content   string
	sourceIDs []int64
}

// RunRefreshDerived refaz cada derivado vigente que cita sourceID.
func RunRefreshDerived(ctx context.Context, pool *pgxpool.Pool, client *river.Client[pgx.Tx], p llm.Provider, orgID, sourceID int64) (RefreshOutcome, error) {
	var out RefreshOutcome
	var pages []derivedPage
	err := tenant.RunWithTenantReadOnly(ctx, pool, orgID, func(tx pgx.Tx) error {
		rows, e := tx.Query(ctx,
			`SELECT id, title, content, COALESCE(metadata->'source_page_ids', '[]'::jsonb) FROM pages
			 WHERE organization_id = $1 AND source_type = 'compiled' AND valid_to IS NULL
			   AND metadata->'source_page_ids' @> jsonb_build_array($2::bigint)
			 ORDER BY id LIMIT $3`, orgID, sourceID, refreshMaxPerSource)
		if e != nil {
			return e
		}
		defer rows.Close()
		for rows.Next() {
			var d derivedPage
			var raw []byte
			if e := rows.Scan(&d.id, &d.title, &d.content, &raw); e != nil {
				return e
			}
			_ = json.Unmarshal(raw, &d.sourceIDs)
			pages = append(pages, d)
		}
		return rows.Err()
	})
	if err != nil {
		return out, fmt.Errorf("refresh_derived: list: %w", err)
	}
	out.Derived = len(pages)
	for _, d := range pages {
		action, err := refreshOne(ctx, pool, client, p, orgID, sourceID, d)
		if err != nil {
			out.Failed++
			slog.Warn("refresh_derived: page failed", "org_id", orgID, "page_id", d.id, "err", err)
			continue
		}
		switch action {
		case supersede.ActionRewrite:
			out.Rewritten++
		case supersede.ActionRetire:
			out.Retired++
		default:
			out.Unchanged++
		}
	}
	slog.Info("refresh_derived done", "org_id", orgID, "source_page_id", sourceID,
		"derived", out.Derived, "rewritten", out.Rewritten, "unchanged", out.Unchanged, "retired", out.Retired, "failed", out.Failed)
	if out.Failed > 0 && out.Failed == out.Derived {
		return out, fmt.Errorf("refresh_derived: todas as %d páginas falharam", out.Failed)
	}
	return out, nil
}

func refreshOne(ctx context.Context, pool *pgxpool.Pool, client *river.Client[pgx.Tx], p llm.Provider, orgID, changedID int64, d derivedPage) (string, error) {
	var outdated, current []supersede.Doc
	var newIDs []int64
	seenCur := map[int64]bool{}
	addCurrent := func(tx pgx.Tx, id int64) error {
		if seenCur[id] {
			return nil
		}
		var doc supersede.Doc
		var c time.Time
		if e := tx.QueryRow(ctx, `SELECT title, content, created_at FROM pages WHERE id = $1 AND organization_id = $2 AND valid_to IS NULL`,
			id, orgID).Scan(&doc.Title, &doc.Content, &c); e != nil {
			if errors.Is(e, pgx.ErrNoRows) {
				return nil
			}
			return e
		}
		seenCur[id] = true
		doc.ID, doc.CreatedAt = id, c.Format("2006-01-02 15:04")
		current = append(current, doc)
		newIDs = append(newIDs, id)
		return nil
	}
	err := tenant.RunWithTenantReadOnly(ctx, pool, orgID, func(tx pgx.Tx) error {
		for _, sid := range d.sourceIDs {
			var doc supersede.Doc
			var c time.Time
			var validTo *time.Time
			e := tx.QueryRow(ctx, `SELECT title, content, created_at, valid_to FROM pages WHERE id = $1 AND organization_id = $2`,
				sid, orgID).Scan(&doc.Title, &doc.Content, &c, &validTo)
			if errors.Is(e, pgx.ErrNoRows) {
				continue
			}
			if e != nil {
				return e
			}
			doc.ID, doc.CreatedAt = sid, c.Format("2006-01-02 15:04")
			if validTo == nil {
				if e := addCurrent(tx, sid); e != nil {
					return e
				}
				// Fonte editada: a versão anterior é o "desatualizado".
				if sid == changedID {
					var prev supersede.Doc
					var pc time.Time
					pe := tx.QueryRow(ctx,
						`SELECT title, content, created_at FROM page_revisions WHERE page_id = $1 AND organization_id = $2
						 ORDER BY version DESC LIMIT 1`, sid, orgID).Scan(&prev.Title, &prev.Content, &pc)
					if pe == nil {
						prev.ID, prev.CreatedAt = sid, "antes de "+pc.Format("2006-01-02 15:04")
						outdated = append(outdated, prev)
					} else if !errors.Is(pe, pgx.ErrNoRows) {
						return pe
					}
				}
				continue
			}
			outdated = append(outdated, doc)
			cur, e := memver.CurrentOf(ctx, tx, orgID, sid)
			if e != nil {
				return e
			}
			if cur > 0 {
				if e := addCurrent(tx, cur); e != nil {
					return e
				}
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if len(outdated) == 0 {
		return supersede.ActionUnchanged, nil // nada mudou nas fontes desta página
	}

	var res supersede.RefreshResult
	if len(current) == 0 {
		res = supersede.RefreshResult{Action: supersede.ActionRetire, Reason: "nenhuma fonte vigente"}
	} else {
		if p == nil {
			return "", errors.New("sem LLM para recompilar")
		}
		cctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
		res, err = supersede.Refresh(cctx, p, supersede.Doc{ID: d.id, Title: d.title, Content: d.content}, outdated, current)
		cancel()
		if err != nil {
			return "", err
		}
	}

	idsJSON, _ := json.Marshal(newIDs)
	changed := false
	err = tenant.RunWithTenant(ctx, pool, orgID, func(tx pgx.Tx) error {
		switch res.Action {
		case supersede.ActionRewrite:
			if _, e := memver.Snapshot(ctx, tx, orgID, d.id, 0, memver.ReasonRefresh); e != nil {
				return e
			}
			ct, e := tx.Exec(ctx,
				`UPDATE pages SET content = $3, title = COALESCE(NULLIF($4, ''), title),
				        metadata = COALESCE(metadata, '{}'::jsonb) || jsonb_build_object('source_page_ids', $5::jsonb, 'refreshed_at', now())
				 WHERE id = $1 AND organization_id = $2 AND valid_to IS NULL`, d.id, orgID, res.Content, res.Title, string(idsJSON))
			if e != nil || ct.RowsAffected() == 0 {
				return e
			}
			if _, e := memver.Rechunk(ctx, tx, orgID, d.id, res.Content); e != nil {
				return e
			}
			if _, e := memver.InvalidateEdges(ctx, tx, orgID, d.id); e != nil {
				return e
			}
			changed = true
		case supersede.ActionRetire:
			if _, e := memver.Snapshot(ctx, tx, orgID, d.id, 0, memver.ReasonRefresh); e != nil {
				return e
			}
			if _, e := memver.Close(ctx, tx, orgID, d.id, 0, memver.ReasonOrphan); e != nil {
				return e
			}
		default:
			// Só atualiza a proveniência para as fontes vigentes (a fonte velha não
			// dispara de novo).
			if _, e := tx.Exec(ctx,
				`UPDATE pages SET metadata = COALESCE(metadata, '{}'::jsonb) || jsonb_build_object('source_page_ids', $3::jsonb)
				 WHERE id = $1 AND organization_id = $2 AND valid_to IS NULL`, d.id, orgID, string(idsJSON)); e != nil {
				return e
			}
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if changed {
		EnqueueAfterChange(ctx, client, orgID, d.id)
	}
	return res.Action, nil
}

// ─────────────────────────────────────────────────────────────────────────────
// Registro
// ─────────────────────────────────────────────────────────────────────────────

// RegisterDetectSupersedeWorker registra a detecção (LLM de extração).
func RegisterDetectSupersedeWorker(workers *river.Workers, pool *pgxpool.Pool, p llm.Provider, resolver extractResolver) error {
	if p == nil {
		return errors.New("DetectSupersedeWorker: llm provider nil — não registrado")
	}
	return river.AddWorkerSafely(workers, &DetectSupersedeWorker{pool: pool, llm: p, resolver: resolver})
}

// RegisterRefreshDerivedWorker registra a recompilação (LLM do compile).
func RegisterRefreshDerivedWorker(workers *river.Workers, pool *pgxpool.Pool, p llm.Provider) error {
	if p == nil {
		return errors.New("RefreshDerivedWorker: llm provider nil — não registrado")
	}
	return river.AddWorkerSafely(workers, &RefreshDerivedWorker{pool: pool, llm: p})
}
