//go:build integration

package job

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexusyn/engine/internal/core/search"
	"github.com/nexusyn/engine/internal/provider/llm"
)

type factsLLM struct{ out string }

func (f factsLLM) Complete(context.Context, llm.Prompt) (llm.Result, error) {
	return llm.Result{Content: f.out}, nil
}
func (factsLLM) Name() string  { return "fake" }
func (factsLLM) Model() string { return "fake" }

func TestFacts_ExtractedAsScopedChunks(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	ctx := context.Background()
	appURL, adminURL, cleanup := setupPG(ctx, t)
	defer cleanup()
	org := seedOrg(ctx, t, adminURL)
	pool, err := pgxpool.New(ctx, appURL)
	require.NoError(t, err)
	admin, err := pgxpool.New(ctx, adminURL)
	require.NoError(t, err)
	defer admin.Close()

	w := NewIngestWorker(pool, nil)
	require.NoError(t, w.Work(ctx, scopedJob(1, org, "chat", "user: my sprint ends soon, talk later", "", "alice", nil)))
	require.NoError(t, w.Work(ctx, scopedJob(2, org, "chat", "user: zeppelin notes for bob", "", "bob", nil)))
	var alicePage, bobPage int64
	require.NoError(t, admin.QueryRow(ctx, `SELECT id FROM pages WHERE user_id='alice'`).Scan(&alicePage))
	require.NoError(t, admin.QueryRow(ctx, `SELECT id FROM pages WHERE user_id='bob'`).Scan(&bobPage))
	var markBefore int64
	require.NoError(t, admin.QueryRow(ctx, `SELECT max(id) FROM chunks WHERE page_id=$1`, alicePage).Scan(&markBefore))

	fw := &ExtractFactsWorker{pool: pool, llm: factsLLM{out: `{"facts":[
		{"text":"The user's first sprint ends on March 29, 2024 (zeppelin milestone).","date":"2024-03-15"},
		{"text":"The user prefers minimal dependencies."}]}`}}
	mk := func(page int64) *river.Job[ExtractFactsArgs] {
		return &river.Job[ExtractFactsArgs]{JobRow: &rivertype.JobRow{ID: page}, Args: ExtractFactsArgs{OrganizationID: org, PageID: page}}
	}
	require.NoError(t, fw.Work(ctx, mk(alicePage)))
	require.NoError(t, fw.Work(ctx, mk(alicePage)), "re-extrair é idempotente")

	var nFacts int
	var dates string
	require.NoError(t, admin.QueryRow(ctx, `SELECT count(*), coalesce(string_agg(dates::text, ' '), '') FROM chunks
		WHERE page_id=$1 AND metadata->>'kind'='fact'`, alicePage).Scan(&nFacts, &dates))
	assert.Equal(t, 2, nFacts, "re-extração substitui, não duplica")
	assert.Contains(t, dates, "d20240315", "o fato datado entra no canal de datas")

	// Embedding constante em tudo (o embed worker não roda aqui).
	v := make([]float32, 1024)
	v[0] = 1
	_, err = admin.Exec(ctx, `UPDATE chunks SET embedding = $1`, pgvector.NewVector(v))
	require.NoError(t, err)

	// A marca do webhook ignora os chunks de fato: indexar os fatos não muda o evento.
	var markAfter int64
	require.NoError(t, admin.QueryRow(ctx, `SELECT max(id) FROM chunks WHERE page_id=$1 AND metadata->>'kind' IS DISTINCT FROM 'fact'`, alicePage).Scan(&markAfter))
	assert.Equal(t, markBefore, markAfter)

	svc := search.NewService(pool, constEmbedder{})
	hasFact := func(rs []search.Result) bool {
		for _, r := range rs {
			if r.Position >= FactChunkPositionBase {
				return true
			}
		}
		return false
	}
	// Modo "index" (default): o fato só existe para ACHAR — o resultado traz o
	// trecho original da página da alice (que nem contém "zeppelin"), nunca o fato.
	hasPage := func(rs []search.Result, page int64) bool {
		for _, r := range rs {
			if r.PageID == page {
				return true
			}
		}
		return false
	}
	rs, err := svc.Search(ctx, org, search.Options{Query: "zeppelin milestone sprint", Mode: search.ModeFTS, Limit: 20})
	require.NoError(t, err)
	assert.True(t, hasPage(rs, alicePage), "o fato leva ao trecho original da página")
	assert.False(t, hasFact(rs), "o fato não ocupa vaga no resultado")

	rs, err = svc.Search(ctx, org, search.Options{Query: "zeppelin milestone sprint", Mode: search.ModeHybrid, Limit: 20})
	require.NoError(t, err)
	assert.True(t, hasPage(rs, alicePage))
	assert.False(t, hasFact(rs))

	rs, err = svc.Search(ctx, org, search.Options{Query: "zeppelin milestone sprint", Mode: search.ModeFTS, Limit: 20, UserID: "bob"})
	require.NoError(t, err)
	assert.False(t, hasPage(rs, alicePage), "o fato da alice não leva o bob à página dela (herda o escopo)")
	assert.False(t, hasFact(rs))

	// A/B: com ExcludeFacts os chunks de fato somem de todos os canais.
	opts := search.Options{Query: "zeppelin milestone sprint", Mode: search.ModeHybrid, Limit: 20}
	opts.Defaults()
	pf := search.PageFilter{ExcludeFacts: true}
	sql, args := pf.AppendSQLForTest("SELECT c.id FROM chunks c JOIN pages p ON p.id = c.page_id WHERE TRUE", nil)
	var nVisible int
	rows, err := admin.Query(ctx, sql, args...)
	require.NoError(t, err)
	for rows.Next() {
		nVisible++
	}
	rows.Close()
	var nNonFact int
	require.NoError(t, admin.QueryRow(ctx, `SELECT count(*) FROM chunks WHERE metadata->>'kind' IS DISTINCT FROM 'fact'`).Scan(&nNonFact))
	assert.Equal(t, nNonFact, nVisible)
}
