//go:build integration

// memory_freshness_integration_test.go — memória sempre atualizada
// (docs/estudo-2026-12-11-memoria-sempre-atualizada.md), contra Postgres real:
//   - Fase 1: topic e supersedes no ingest fecham a antiga com superseded_by;
//     update guarda versão; restore volta versão e reabre fechada; histórico.
//   - Fase 2: detecção com LLM falso em modo sombra (só registra) e on (fecha).
//   - Fase 3: derivado refeito quando a fonte é substituída; aposentado quando
//     a fonte some sem sucessora; compile soma as fontes.
//   - Fase 4/5: busca no histórico; aplicar/rejeitar candidato; restore reverte.
package job

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexusyn/engine/internal/core/memver"
	"github.com/nexusyn/engine/internal/core/search"
	"github.com/nexusyn/engine/internal/provider/llm"
	"github.com/nexusyn/engine/internal/tenant"
)

type scriptLLM struct {
	mu    sync.Mutex
	fn    func(p llm.Prompt) string
	calls int
}

func (s *scriptLLM) Complete(_ context.Context, p llm.Prompt) (llm.Result, error) {
	s.mu.Lock()
	s.calls++
	s.mu.Unlock()
	return llm.Result{Content: s.fn(p)}, nil
}
func (*scriptLLM) Name() string  { return "fake" }
func (*scriptLLM) Model() string { return "fake" }

type pageRow struct {
	ID           int64
	Title        string
	Content      string
	Current      bool
	SupersededBy *int64
	Topic        *string
	Chunks       int
}

func loadPage(ctx context.Context, t *testing.T, pool *pgxpool.Pool, id int64) pageRow {
	t.Helper()
	var r pageRow
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT id, title, content, valid_to IS NULL, superseded_by, topic,
		        (SELECT count(*) FROM chunks c WHERE c.page_id = p.id)
		 FROM pages p WHERE id = $1`, id).
		Scan(&r.ID, &r.Title, &r.Content, &r.Current, &r.SupersededBy, &r.Topic, &r.Chunks))
	return r
}

func idByTitle(ctx context.Context, t *testing.T, pool *pgxpool.Pool, title string) int64 {
	t.Helper()
	var id int64
	require.NoError(t, pool.QueryRow(ctx, `SELECT id FROM pages WHERE title = $1 ORDER BY id DESC LIMIT 1`, title).Scan(&id))
	return id
}

func ingestWith(id, org int64, title, content string, mod func(*IngestArgs)) *river.Job[IngestArgs] {
	a := IngestArgs{OrganizationID: org, Title: title, Content: content, Domain: "memory", Project: "reachyn"}
	if mod != nil {
		mod(&a)
	}
	return &river.Job[IngestArgs]{JobRow: &rivertype.JobRow{ID: id}, Args: a}
}

// vecSQL monta um vector(1024) com a primeira coordenada = a e a segunda = b
// (similaridade de cosseno controlada entre páginas de teste).
func vecSQL(a, b float64) string {
	parts := make([]string, 1024)
	for i := range parts {
		parts[i] = "0"
	}
	parts[0] = fmt.Sprintf("%g", a)
	parts[1] = fmt.Sprintf("%g", b)
	return "[" + strings.Join(parts, ",") + "]"
}

func TestFreshness_TopicESupersedesNoIngest(t *testing.T) {
	ctx := context.Background()
	appURL, adminURL, cleanup := setupPG(ctx, t)
	defer cleanup()
	org := seedOrg(ctx, t, adminURL)
	pool, err := pgxpool.New(ctx, appURL)
	require.NoError(t, err)
	admin, err := pgxpool.New(ctx, adminURL)
	require.NoError(t, err)
	w := NewIngestWorker(pool, nil)

	topic := func(a *IngestArgs) { a.Topic = "reachyn/prod" }
	require.NoError(t, w.Work(ctx, ingestWith(1, org, "prod em aaa", "Reachyn prod em aaa", topic)))
	require.NoError(t, w.Work(ctx, ingestWith(2, org, "prod em bbb", "Reachyn prod em bbb", topic)))
	a := loadPage(ctx, t, admin, idByTitle(ctx, t, admin, "prod em aaa"))
	b := loadPage(ctx, t, admin, idByTitle(ctx, t, admin, "prod em bbb"))
	assert.False(t, a.Current, "mesmo topic: a antiga sai de vigência")
	require.NotNil(t, a.SupersededBy)
	assert.Equal(t, b.ID, *a.SupersededBy, "elo antiga→nova preenchido")
	assert.Equal(t, 0, a.Chunks, "a antiga sai do recall")
	assert.True(t, b.Current)
	require.NotNil(t, b.Topic)
	assert.Equal(t, "reachyn/prod", *b.Topic)

	// Mesmo topic em OUTRO projeto não fecha.
	require.NoError(t, w.Work(ctx, ingestWith(3, org, "nexusyn prod", "Nexusyn prod em ccc", func(a *IngestArgs) {
		a.Topic = "reachyn/prod"
		a.Project = "nexusyn"
	})))
	assert.True(t, loadPage(ctx, t, admin, b.ID).Current, "topic é por projeto")

	// supersedes explícito; id de memória de outro usuário final é ignorado.
	require.NoError(t, w.Work(ctx, ingestWith(4, org, "nota velha", "Decidimos usar X", nil)))
	require.NoError(t, w.Work(ctx, ingestWith(5, org, "do usuario", "Preferência do usuário u1", func(a *IngestArgs) { a.UserID = "u1" })))
	velha := idByTitle(ctx, t, admin, "nota velha")
	doUser := idByTitle(ctx, t, admin, "do usuario")
	require.NoError(t, w.Work(ctx, ingestWith(6, org, "nota nova", "Mudamos: agora usamos Y", func(a *IngestArgs) {
		a.Supersedes = []int64{velha, doUser}
	})))
	nova := idByTitle(ctx, t, admin, "nota nova")
	v := loadPage(ctx, t, admin, velha)
	assert.False(t, v.Current)
	require.NotNil(t, v.SupersededBy)
	assert.Equal(t, nova, *v.SupersededBy)
	assert.True(t, loadPage(ctx, t, admin, doUser).Current, "memória de usuário final não é fechada pela da org")

	// Re-gravar a MESMA memória (NOOP de hash) com supersedes ainda fecha.
	require.NoError(t, w.Work(ctx, ingestWith(7, org, "outra", "Outra coisa qualquer", nil)))
	outra := idByTitle(ctx, t, admin, "outra")
	require.NoError(t, w.Work(ctx, ingestWith(8, org, "nota nova (de novo)", "Mudamos: agora usamos Y", func(a *IngestArgs) {
		a.Supersedes = []int64{outra}
	})))
	o := loadPage(ctx, t, admin, outra)
	assert.False(t, o.Current)
	assert.Equal(t, nova, *o.SupersededBy, "NOOP aponta para a memória que já existia")
}

func TestFreshness_UpdateHistoryRestore(t *testing.T) {
	ctx := context.Background()
	appURL, adminURL, cleanup := setupPG(ctx, t)
	defer cleanup()
	org := seedOrg(ctx, t, adminURL)
	pool, err := pgxpool.New(ctx, appURL)
	require.NoError(t, err)
	admin, err := pgxpool.New(ctx, adminURL)
	require.NoError(t, err)
	w := NewIngestWorker(pool, nil)

	require.NoError(t, w.Work(ctx, ingestWith(1, org, "estado", "versão 1 do estado", nil)))
	id := idByTitle(ctx, t, admin, "estado")
	chunk0 := func() string {
		var c string
		require.NoError(t, admin.QueryRow(ctx, `SELECT content FROM chunks WHERE page_id=$1 AND position=0`, id).Scan(&c))
		return c
	}
	assert.Equal(t, "estado\n\nversão 1 do estado", chunk0(), "título no 1º chunk (busca acha pelo título)")
	// aresta extraída do texto antigo
	var e1, e2 int64
	require.NoError(t, admin.QueryRow(ctx, `INSERT INTO entities (organization_id, slug, kind, name) VALUES ($1,'a','concept','A') RETURNING id`, org).Scan(&e1))
	require.NoError(t, admin.QueryRow(ctx, `INSERT INTO entities (organization_id, slug, kind, name) VALUES ($1,'b','concept','B') RETURNING id`, org).Scan(&e2))
	_, err = admin.Exec(ctx, `INSERT INTO edges (organization_id, from_entity_id, to_entity_id, kind, source_page_id) VALUES ($1,$2,$3,'mentions',$4)`, org, e1, e2, id)
	require.NoError(t, err)

	for i, txt := range []string{"versão 2 do estado", "versão 3 do estado"} {
		err = tenant.RunWithTenant(ctx, pool, org, func(tx pgx.Tx) error {
			res, e := memver.Update(ctx, tx, memver.UpdateInput{OrgID: org, PageID: id, Content: txt})
			if e == nil {
				assert.True(t, res.Found)
				assert.Equal(t, i+1, res.Version, "cada update guarda a versão anterior")
			}
			return e
		})
		require.NoError(t, err)
	}
	assert.Equal(t, "estado\n\nversão 3 do estado", chunk0(), "rechunk mantém o título")
	var openEdges int
	require.NoError(t, admin.QueryRow(ctx, `SELECT count(*) FROM edges WHERE source_page_id=$1 AND valid_to IS NULL`, id).Scan(&openEdges))
	assert.Equal(t, 0, openEdges, "arestas do texto antigo invalidadas")
	var changed bool
	require.NoError(t, admin.QueryRow(ctx, `SELECT content_changed_at IS NOT NULL FROM pages WHERE id=$1`, id).Scan(&changed))
	assert.True(t, changed, "content_changed_at marca a edição (compile re-destila)")

	var h memver.History
	require.NoError(t, tenant.RunWithTenantReadOnly(ctx, pool, org, func(tx pgx.Tx) error {
		var e error
		h, e = memver.GetHistory(ctx, tx, org, id)
		return e
	}))
	require.Len(t, h.Revisions, 2)
	assert.Equal(t, "versão 2 do estado", h.Revisions[0].Content, "mais nova primeiro")
	assert.Equal(t, "versão 1 do estado", h.Revisions[1].Content)
	assert.Equal(t, id, h.CurrentID)

	// Volta para a versão 1: a atual (v3) é guardada antes.
	require.NoError(t, tenant.RunWithTenant(ctx, pool, org, func(tx pgx.Tx) error {
		_, e := memver.Restore(ctx, tx, org, id, 0, 1)
		return e
	}))
	p := loadPage(ctx, t, admin, id)
	assert.Equal(t, "versão 1 do estado", p.Content)
	assert.Greater(t, p.Chunks, 0)
	var nrev int
	require.NoError(t, admin.QueryRow(ctx, `SELECT count(*) FROM page_revisions WHERE page_id=$1`, id).Scan(&nrev))
	assert.Equal(t, 3, nrev, "a versão 3 não se perdeu")

	// Substitui por topic, depois reabre a antiga.
	require.NoError(t, w.Work(ctx, ingestWith(2, org, "estado novo", "estado totalmente novo", func(a *IngestArgs) { a.Supersedes = []int64{id} })))
	novo := idByTitle(ctx, t, admin, "estado novo")
	require.NoError(t, tenant.RunWithTenantReadOnly(ctx, pool, org, func(tx pgx.Tx) error {
		var e error
		h, e = memver.GetHistory(ctx, tx, org, id)
		return e
	}))
	assert.False(t, h.Page.Current)
	assert.Equal(t, novo, h.CurrentID, "a cadeia chega na vigente")
	require.Len(t, h.ReplacedBy, 1)
	assert.Equal(t, "supersedes", h.Page.ClosedReason)

	var hits []memver.ClosedHit
	require.NoError(t, tenant.RunWithTenantReadOnly(ctx, pool, org, func(tx pgx.Tx) error {
		var e error
		hits, e = memver.SearchClosed(ctx, tx, org, "versão estado", "", "", 10)
		return e
	}))
	require.Len(t, hits, 1, "busca no histórico acha a fechada")
	assert.Equal(t, id, hits[0].ID)

	require.NoError(t, tenant.RunWithTenant(ctx, pool, org, func(tx pgx.Tx) error {
		_, e := memver.Restore(ctx, tx, org, id, 0, 0)
		return e
	}))
	p = loadPage(ctx, t, admin, id)
	assert.True(t, p.Current, "reaberta")
	assert.Nil(t, p.SupersededBy)
	assert.Greater(t, p.Chunks, 0, "volta para o recall")

	err = tenant.RunWithTenant(ctx, pool, org, func(tx pgx.Tx) error {
		_, e := memver.Restore(ctx, tx, org, id, 0, 0)
		return e
	})
	assert.ErrorIs(t, err, memver.ErrNotFound, "reabrir o que já está vigente não faz nada")
}

func TestFreshness_DetectShadowEOn(t *testing.T) {
	ctx := context.Background()
	appURL, adminURL, cleanup := setupPG(ctx, t)
	defer cleanup()
	org := seedOrg(ctx, t, adminURL)
	pool, err := pgxpool.New(ctx, appURL)
	require.NoError(t, err)
	admin, err := pgxpool.New(ctx, adminURL)
	require.NoError(t, err)

	ins := func(title, content string, a, b float64, offsetMin int) int64 {
		var id int64
		require.NoError(t, admin.QueryRow(ctx,
			`INSERT INTO pages (organization_id, slug, title, content, domain, project, source_type, embedding, created_at)
			 VALUES ($1, $2, $2, $3, 'memory', 'reachyn', 'raw', $4::vector, now() - make_interval(mins => $5)) RETURNING id`,
			org, title, content, vecSQL(a, b), offsetMin).Scan(&id))
		return id
	}
	velha := ins("prod aaa", "Reachyn prod em aaa", 1, 0.5, 60)   // parecida (cos ≈ 0,95 c/ a nova)
	extra := ins("prod detalhe", "Detalhe do deploy", 1, 0.9, 50) // parecida
	longe := ins("receita", "Bolo de cenoura", 0, 1, 40)          // outro assunto (cos baixo)
	nova := ins("prod bbb", "Reachyn prod em bbb", 1, 0.2, 0)

	var seen string
	fake := &scriptLLM{fn: func(p llm.Prompt) string {
		seen = p.User
		return fmt.Sprintf(`{"decisions":[{"id":%d,"verdict":"supersede","confidence":0.95,"reason":"deploy mais novo"},
			{"id":%d,"verdict":"extends","confidence":0.7,"reason":"complementa"},
			{"id":%d,"verdict":"supersede","confidence":0.99,"reason":"alucinado"}]}`, velha, extra, longe)
	}}

	out, err := RunDetect(ctx, pool, fake, org, nova, DetectShadow, false)
	require.NoError(t, err)
	assert.Equal(t, 2, out.Neighbors, "só as da faixa de similaridade")
	assert.NotContains(t, seen, "Bolo de cenoura")
	assert.Equal(t, 2, out.Candidates)
	assert.Empty(t, out.Closed, "sombra não fecha")
	assert.True(t, loadPage(ctx, t, admin, velha).Current)
	var src, st string
	require.NoError(t, admin.QueryRow(ctx, `SELECT source, status FROM supersede_candidates WHERE old_page_id=$1`, velha).Scan(&src, &st))
	assert.Equal(t, "shadow", src)
	assert.Equal(t, "pending", st)
	var nLonge int
	require.NoError(t, admin.QueryRow(ctx, `SELECT count(*) FROM supersede_candidates WHERE old_page_id=$1`, longe).Scan(&nLonge))
	assert.Equal(t, 0, nLonge, "id fora das vizinhas é descartado")

	// Modo on numa memória nova: fecha a de confiança alta.
	_, err = admin.Exec(ctx, `DELETE FROM supersede_candidates`)
	require.NoError(t, err)
	out, err = RunDetect(ctx, pool, fake, org, nova, DetectOn, false)
	require.NoError(t, err)
	assert.Equal(t, []int64{velha}, out.Closed)
	v := loadPage(ctx, t, admin, velha)
	assert.False(t, v.Current)
	assert.Equal(t, nova, *v.SupersededBy)
	require.NoError(t, admin.QueryRow(ctx, `SELECT source, status FROM supersede_candidates WHERE old_page_id=$1`, velha).Scan(&src, &st))
	assert.Equal(t, "auto", src)
	assert.Equal(t, "applied", st)

	// Restore reverte o candidato aplicado.
	require.NoError(t, tenant.RunWithTenant(ctx, pool, org, func(tx pgx.Tx) error {
		_, e := memver.Restore(ctx, tx, org, velha, 0, 0)
		return e
	}))
	require.NoError(t, admin.QueryRow(ctx, `SELECT status FROM supersede_candidates WHERE old_page_id=$1`, velha).Scan(&st))
	assert.Equal(t, "reverted", st)

	// Varredura (scan) registra pendente mesmo com modo on; apply e reject.
	_, err = admin.Exec(ctx, `DELETE FROM supersede_candidates`)
	require.NoError(t, err)
	_, err = RunDetect(ctx, pool, fake, org, nova, DetectShadow, true)
	require.NoError(t, err)
	var items []memver.Candidate
	require.NoError(t, tenant.RunWithTenantReadOnly(ctx, pool, org, func(tx pgx.Tx) error {
		var e error
		items, _, e = memver.ListCandidates(ctx, tx, org, memver.ListFilter{})
		return e
	}))
	require.Len(t, items, 2)
	for _, c := range items {
		assert.Equal(t, "scan", c.Source)
		err := tenant.RunWithTenant(ctx, pool, org, func(tx pgx.Tx) error {
			if c.Verdict == "supersede" {
				r, e := memver.ApplyCandidate(ctx, tx, org, c.ID)
				assert.True(t, r.Applied)
				return e
			}
			return memver.RejectCandidate(ctx, tx, org, c.ID)
		})
		require.NoError(t, err)
	}
	assert.False(t, loadPage(ctx, t, admin, velha).Current)
	assert.True(t, loadPage(ctx, t, admin, extra).Current, "extends não fecha")
	for _, c := range items {
		if c.Verdict == "supersede" {
			assert.Equal(t, 0.95, c.Confidence, "confiança sem perda de precisão (0046)")
		}
	}
	var nBorda int
	require.NoError(t, admin.QueryRow(ctx,
		`SELECT count(*) FROM supersede_candidates WHERE verdict='supersede' AND confidence >= 0.95`).Scan(&nBorda))
	assert.Equal(t, 1, nBorda, "a borda 0.95 entra no filtro >= 0.95")

	// Cadeia: candidato cuja "nova" (velha) já foi substituída por nova → a
	// antiga (extra) passa a apontar para a vigente no fim da cadeia.
	var cand int64
	require.NoError(t, admin.QueryRow(ctx,
		`INSERT INTO supersede_candidates (organization_id, new_page_id, old_page_id, verdict, confidence, reason, source, status)
		 VALUES ($1, $2, $3, 'supersede', 0.97, 'cadeia', 'scan', 'pending') RETURNING id`, org, velha, extra).Scan(&cand))
	require.NoError(t, tenant.RunWithTenant(ctx, pool, org, func(tx pgx.Tx) error {
		r, e := memver.ApplyCandidate(ctx, tx, org, cand)
		assert.True(t, r.Applied)
		assert.Equal(t, nova, r.NewPageID)
		return e
	}))
	ex := loadPage(ctx, t, admin, extra)
	assert.False(t, ex.Current)
	assert.Equal(t, nova, *ex.SupersededBy)

	// Cadeia que volta para a própria antiga: não aplica.
	require.NoError(t, admin.QueryRow(ctx,
		`INSERT INTO supersede_candidates (organization_id, new_page_id, old_page_id, verdict, confidence, reason, source, status)
		 VALUES ($1, $2, $3, 'supersede', 0.97, 'ciclo', 'scan', 'pending') RETURNING id`, org, velha, nova).Scan(&cand))
	require.NoError(t, tenant.RunWithTenant(ctx, pool, org, func(tx pgx.Tx) error {
		r, e := memver.ApplyCandidate(ctx, tx, org, cand)
		assert.False(t, r.Applied)
		return e
	}))
	assert.True(t, loadPage(ctx, t, admin, nova).Current)
}

func TestFreshness_RefreshDerived(t *testing.T) {
	ctx := context.Background()
	appURL, adminURL, cleanup := setupPG(ctx, t)
	defer cleanup()
	org := seedOrg(ctx, t, adminURL)
	pool, err := pgxpool.New(ctx, appURL)
	require.NoError(t, err)
	admin, err := pgxpool.New(ctx, adminURL)
	require.NoError(t, err)
	w := NewIngestWorker(pool, nil)

	require.NoError(t, w.Work(ctx, ingestWith(1, org, "prod em aaa", "Reachyn prod em aaa", func(a *IngestArgs) { a.Topic = "reachyn/prod" })))
	require.NoError(t, w.Work(ctx, ingestWith(2, org, "outra fonte", "O Reachyn usa Go e Laravel", nil)))
	a := idByTitle(ctx, t, admin, "prod em aaa")
	outra := idByTitle(ctx, t, admin, "outra fonte")

	derived := func(title string, sources ...int64) int64 {
		meta, _ := json.Marshal(map[string]any{"compiled": true, "source_page_ids": sources})
		var id int64
		require.NoError(t, admin.QueryRow(ctx,
			`INSERT INTO pages (organization_id, slug, title, content, domain, project, source_type, metadata)
			 VALUES ($1, $2, $2, $3, 'wiki', 'reachyn', 'compiled', $4::jsonb) RETURNING id`,
			org, title, "Produção do Reachyn: aaa. Stack: Go e Laravel.", string(meta)).Scan(&id))
		return id
	}
	wiki := derived("reachyn-producao", a, outra)
	soA := derived("so-de-a", a)

	require.NoError(t, w.Work(ctx, ingestWith(3, org, "prod em bbb", "Reachyn prod em bbb", func(a *IngestArgs) { a.Topic = "reachyn/prod" })))
	b := idByTitle(ctx, t, admin, "prod em bbb")
	require.False(t, loadPage(ctx, t, admin, a).Current)

	var gotUser string
	fake := &scriptLLM{fn: func(p llm.Prompt) string {
		gotUser = p.User
		return `{"action":"rewrite","title":"","content":"Produção do Reachyn: bbb. Stack: Go e Laravel.\n\n## Histórico\n- até hoje: aaa","reason":"deploy novo"}`
	}}
	out, err := RunRefreshDerived(ctx, pool, nil, fake, org, a)
	require.NoError(t, err)
	assert.Equal(t, 2, out.Derived)
	assert.Equal(t, 2, out.Rewritten)
	assert.Contains(t, gotUser, "OUTDATED")
	assert.Contains(t, gotUser, "Reachyn prod em aaa")
	assert.Contains(t, gotUser, "Reachyn prod em bbb", "a sucessora entra como fonte atual")

	p := loadPage(ctx, t, admin, wiki)
	assert.Contains(t, p.Content, "bbb")
	assert.Greater(t, p.Chunks, 0)
	var ids []int64
	var raw []byte
	require.NoError(t, admin.QueryRow(ctx, `SELECT metadata->'source_page_ids' FROM pages WHERE id=$1`, wiki).Scan(&raw))
	require.NoError(t, json.Unmarshal(raw, &ids))
	assert.ElementsMatch(t, []int64{b, outra}, ids, "proveniência troca a fonte velha pela sucessora")
	var nrev int
	require.NoError(t, admin.QueryRow(ctx, `SELECT count(*) FROM page_revisions WHERE page_id=$1 AND reason='refresh'`, wiki).Scan(&nrev))
	assert.Equal(t, 1, nrev, "versão anterior do derivado guardada")

	// Fonte apagada sem sucessora: o derivado que só dependia dela é aposentado sem LLM.
	soOutra := derived("so-de-outra", outra)
	require.NoError(t, tenant.RunWithTenant(ctx, pool, org, func(tx pgx.Tx) error {
		_, e := memver.Close(ctx, tx, org, outra, 0, memver.ReasonDelete)
		return e
	}))
	calls := fake.calls
	out, err = RunRefreshDerived(ctx, pool, nil, fake, org, outra)
	require.NoError(t, err)
	assert.Equal(t, 1, out.Retired, "so-de-outra aposentada")
	assert.False(t, loadPage(ctx, t, admin, soOutra).Current)
	assert.Equal(t, calls+1, fake.calls, "só a wiki (que ainda tem fonte vigente) chamou o LLM")
	_ = soA

	// Compile soma as fontes em vez de substituir.
	require.NoError(t, tenant.RunWithTenant(ctx, pool, org, func(tx pgx.Tx) error {
		meta, _ := json.Marshal(map[string]any{"compiled": true, "source_page_ids": []int64{999001}})
		return updateCompiledPage(ctx, tx, org, wiki, 0, "reachyn-producao", "texto recompilado", meta)
	}))
	require.NoError(t, admin.QueryRow(ctx, `SELECT metadata->'source_page_ids' FROM pages WHERE id=$1`, wiki).Scan(&raw))
	ids = nil
	require.NoError(t, json.Unmarshal(raw, &ids))
	assert.Contains(t, ids, int64(999001))
	assert.Contains(t, ids, b, "fontes anteriores mantidas")
	require.NoError(t, admin.QueryRow(ctx, `SELECT count(*) FROM page_revisions WHERE page_id=$1 AND reason='compile'`, wiki).Scan(&nrev))
	assert.Equal(t, 1, nrev)
}

func TestFreshness_ChunkTitle(t *testing.T) {
	ctx := context.Background()
	appURL, adminURL, cleanup := setupPG(ctx, t)
	defer cleanup()
	org := seedOrg(ctx, t, adminURL)
	pool, err := pgxpool.New(ctx, appURL)
	require.NoError(t, err)
	admin, err := pgxpool.New(ctx, adminURL)
	require.NoError(t, err)
	w := NewIngestWorker(pool, nil)

	require.NoError(t, w.Work(ctx, ingestWith(1, org, "Reachyn prod em aaa", "ESTADO VIGENTE: detalhes.", nil)))
	id := idByTitle(ctx, t, admin, "Reachyn prod em aaa")
	chunk0 := func() string {
		var c string
		require.NoError(t, admin.QueryRow(ctx, `SELECT content FROM chunks WHERE page_id=$1 AND position=0`, id).Scan(&c))
		return c
	}
	assert.Equal(t, "Reachyn prod em aaa\n\nESTADO VIGENTE: detalhes.", chunk0())

	require.NoError(t, tenant.RunWithTenant(ctx, pool, org, func(tx pgx.Tx) error {
		_, e := memver.Update(ctx, tx, memver.UpdateInput{OrgID: org, PageID: id, Title: "Reachyn prod em bbb", Content: "ESTADO VIGENTE: outro."})
		return e
	}))
	assert.Equal(t, "Reachyn prod em bbb\n\nESTADO VIGENTE: outro.", chunk0(), "update usa o título novo")

	var fts int
	require.NoError(t, admin.QueryRow(ctx,
		`SELECT count(*) FROM chunks WHERE page_id=$1 AND content_tsv @@ plainto_tsquery('english', 'bbb')`, id).Scan(&fts))
	assert.Equal(t, 1, fts, "busca por texto acha o termo que só está no título")
}

func TestFreshness_TopicChannelNaBusca(t *testing.T) {
	ctx := context.Background()
	appURL, adminURL, cleanup := setupPG(ctx, t)
	defer cleanup()
	org := seedOrg(ctx, t, adminURL)
	pool, err := pgxpool.New(ctx, appURL)
	require.NoError(t, err)
	admin, err := pgxpool.New(ctx, adminURL)
	require.NoError(t, err)
	w := NewIngestWorker(pool, nil)
	topic := func(a *IngestArgs) { a.Topic = "reachyn/prod" }

	require.NoError(t, w.Work(ctx, ingestWith(1, org, "Reachyn prod em aaa", "Deploy do editor.", topic)))
	for i := 0; i < 5; i++ {
		require.NoError(t, w.Work(ctx, ingestWith(int64(10+i), org, fmt.Sprintf("Deploy antigo %d", i),
			"commit em produção do Reachyn, deploy feito, commit conferido em produção", nil)))
	}
	require.NoError(t, w.Work(ctx, ingestWith(2, org, "Reachyn prod em bbb", "Escolha do modelo do vídeo final.", topic)))
	velha := idByTitle(ctx, t, admin, "Reachyn prod em aaa")
	nova := idByTitle(ctx, t, admin, "Reachyn prod em bbb")
	assert.False(t, loadPage(ctx, t, admin, velha).Current, "mesmo topic fecha a anterior")

	svc := search.NewService(pool, nil)
	rs, err := svc.Search(ctx, org, search.Options{Query: "qual commit do Reachyn está em produção", Mode: search.ModeHybrid, Limit: 10})
	require.NoError(t, err)
	require.NotEmpty(t, rs)
	assert.Equal(t, nova, rs[0].PageID, "a vigente do assunto vem primeiro")
	for _, r := range rs {
		assert.NotEqual(t, velha, r.PageID, "a fechada não volta")
	}

}
