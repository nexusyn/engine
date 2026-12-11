//go:build integration

// scope_integration_test.go — gate do escopo por usuário final (user_id, migration
// 0043) e dos filtros de metadata.
//
// Prova, contra um Postgres real com todas as migrations:
//  1. Dedup (literal e semântico) respeita o escopo: o mesmo texto de outro usuário
//     final ou de outro projeto é OUTRA memória — nunca é descartado nem supersede.
//  2. Busca com user_id = A traz as memórias de A + as da org, NUNCA as de B, em
//     cada canal (vector, FTS, entity-match) e no hybrid.
//  3. Filtro de metadata funciona nos canais e combina com user_id.
//  4. O compile não lê memória de usuário final (não vira derivado da org).
//
// Reusa setupPG/seedOrg/countCurrentPages de ingest_dedup_integration_test.go.
package job

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/pgvector/pgvector-go"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/nexusyn/engine/internal/core/search"
	"github.com/nexusyn/engine/internal/provider/embed"
)

// constEmbedder devolve SEMPRE o mesmo vetor: todo texto é "idêntico" no espaço
// vetorial. É o pior caso para o dedup semântico (cosine = 1 entre tudo) e garante
// que o canal vetorial devolve TODOS os chunks — o filtro é a única barreira.
type constEmbedder struct{}

func (constEmbedder) Embed(_ context.Context, texts []string, _ embed.InputType) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i := range texts {
		v := make([]float32, 1024)
		v[0] = 1
		out[i] = v
	}
	return out, nil
}
func (constEmbedder) Dim() int      { return 1024 }
func (constEmbedder) Model() string { return "const-test" }
func (constEmbedder) Name() string  { return "const" }

type constResolver struct{}

func (constResolver) Embed(context.Context) embed.Provider { return constEmbedder{} }

func scopedJob(id, org int64, title, content, project, userID string, meta map[string]any) *river.Job[IngestArgs] {
	return &river.Job[IngestArgs]{
		JobRow: &rivertype.JobRow{ID: id},
		Args: IngestArgs{OrganizationID: org, Title: title, Content: content, Domain: "memory",
			Project: project, UserID: userID, Metadata: meta},
	}
}

func TestScope_DedupRespectsUserAndProject(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	ctx := context.Background()
	appURL, adminURL, cleanup := setupPG(ctx, t)
	defer cleanup()
	org := seedOrg(ctx, t, adminURL)
	pool, err := pgxpool.New(ctx, appURL)
	require.NoError(t, err)

	// Dedup literal (sem resolver): mesmo texto em escopos diferentes = memórias diferentes.
	w := NewIngestWorker(pool, nil)
	const txt = "Prefere receber o relatório às segundas"
	require.NoError(t, w.Work(ctx, scopedJob(1, org, "r", txt, "", "user-a", nil)))
	require.NoError(t, w.Work(ctx, scopedJob(2, org, "r", txt, "", "user-b", nil)))
	require.NoError(t, w.Work(ctx, scopedJob(3, org, "r", txt, "", "", nil)))
	require.NoError(t, w.Work(ctx, scopedJob(4, org, "r", txt, "proj-x", "", nil)))
	assert.Equal(t, 4, countCurrentPages(ctx, t, adminURL, org), "mesmo texto em 4 escopos = 4 memórias")
	// Mesmo texto, MESMO escopo → continua NOOP.
	require.NoError(t, w.Work(ctx, scopedJob(5, org, "r", txt, "", "user-a", nil)))
	assert.Equal(t, 4, countCurrentPages(ctx, t, adminURL, org), "duplicata no mesmo escopo não cria page")

	// Dedup semântico com embedder constante (tudo tem cosine 1): a paráfrase de B
	// NÃO pode supersede a de A; a paráfrase de A supersede só a de A.
	ws := NewIngestWorker(pool, constResolver{})
	require.NoError(t, ws.Work(ctx, scopedJob(6, org, "p", "texto um do usuario c", "", "user-c", nil)))
	require.NoError(t, ws.Work(ctx, scopedJob(7, org, "p", "texto dois do usuario d", "", "user-d", nil)))

	admin, err := pgxpool.New(ctx, adminURL)
	require.NoError(t, err)
	defer admin.Close()
	var c, d int
	require.NoError(t, admin.QueryRow(ctx,
		`SELECT count(*) FILTER (WHERE user_id='user-c'), count(*) FILTER (WHERE user_id='user-d')
		 FROM pages WHERE organization_id=$1 AND valid_to IS NULL`, org).Scan(&c, &d))
	assert.Equal(t, 1, c, "paráfrase de outro usuário não supersede a memória de user-c")
	assert.Equal(t, 1, d)

	require.NoError(t, ws.Work(ctx, scopedJob(8, org, "p", "texto tres do usuario c", "", "user-c", nil)))
	require.NoError(t, admin.QueryRow(ctx,
		`SELECT count(*) FROM pages WHERE organization_id=$1 AND user_id='user-c' AND valid_to IS NULL`, org).Scan(&c))
	assert.Equal(t, 1, c, "paráfrase do MESMO usuário ainda supersede (dedup semântico segue ativo)")
}

func TestScope_SearchIsolatesUsersInEveryChannel(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	ctx := context.Background()
	appURL, adminURL, cleanup := setupPG(ctx, t)
	defer cleanup()
	org := seedOrg(ctx, t, adminURL)
	pool, err := pgxpool.New(ctx, appURL)
	require.NoError(t, err)
	w := NewIngestWorker(pool, nil)

	// Todas mencionam "Atlas" (FTS casa todas) e o embedder constante faz o vetor
	// casar todas. Só o filtro separa.
	require.NoError(t, w.Work(ctx, scopedJob(1, org, "a", "Atlas project kickoff for alice", "", "alice", map[string]any{"topic": "work", "priority": 5})))
	require.NoError(t, w.Work(ctx, scopedJob(2, org, "b", "Atlas project secret notes for bob", "", "bob", map[string]any{"topic": "work", "priority": 9})))
	require.NoError(t, w.Work(ctx, scopedJob(3, org, "o", "Atlas project shared handbook", "", "", map[string]any{"topic": "docs"})))

	admin, err := pgxpool.New(ctx, adminURL)
	require.NoError(t, err)
	defer admin.Close()

	// Embedding constante em todos os chunks (o EmbedBatchWorker não roda no teste).
	v := make([]float32, 1024)
	v[0] = 1
	_, err = admin.Exec(ctx, `UPDATE chunks SET embedding = $1 WHERE organization_id = $2`, pgvector.NewVector(v), org)
	require.NoError(t, err)

	// Entidade "Atlas" com aresta extraída SÓ da página do bob: sem filtro, o canal
	// entity-match devolveria o chunk do bob para qualquer pergunta sobre Atlas.
	var bobPage int64
	require.NoError(t, admin.QueryRow(ctx, `SELECT id FROM pages WHERE user_id='bob'`).Scan(&bobPage))
	var e1, e2 int64
	require.NoError(t, admin.QueryRow(ctx, `INSERT INTO entities (organization_id, slug, name, kind, aliases, attributes)
		VALUES ($1,'atlas','Atlas','project','{}'::text[],'{}'::jsonb) RETURNING id`, org).Scan(&e1))
	require.NoError(t, admin.QueryRow(ctx, `INSERT INTO entities (organization_id, slug, name, kind, aliases, attributes)
		VALUES ($1,'bob','Bob','person','{}'::text[],'{}'::jsonb) RETURNING id`, org).Scan(&e2))
	_, err = admin.Exec(ctx, `INSERT INTO edges (organization_id, from_entity_id, to_entity_id, kind, source_page_id)
		VALUES ($1,$2,$3,'works_on',$4)`, org, e2, e1, bobPage)
	require.NoError(t, err)

	svc := search.NewService(pool, constEmbedder{})
	users := func(rs []search.Result) map[string]bool {
		m := map[string]bool{}
		for _, r := range rs {
			m[r.UserID] = true
		}
		return m
	}

	for _, mode := range []search.Mode{search.ModeHybrid, search.ModeVector, search.ModeFTS} {
		rs, err := svc.Search(ctx, org, search.Options{Query: "Atlas project", Limit: 20, Mode: mode, UserID: "alice"})
		require.NoError(t, err, mode)
		got := users(rs)
		assert.True(t, got["alice"], "%s: traz a memória da alice", mode)
		assert.True(t, got[""], "%s: traz a memória da org", mode)
		assert.False(t, got["bob"], "%s: NUNCA traz a memória do bob", mode)
	}

	// Sem user_id: visão do dono da org, traz tudo (comportamento anterior).
	rs, err := svc.Search(ctx, org, search.Options{Query: "Atlas project", Limit: 20})
	require.NoError(t, err)
	assert.True(t, users(rs)["bob"], "sem user_id a busca continua vendo todas as memórias")

	// Metadata: eq + faixa, combinando com user_id.
	mf, err := search.ParseMetaFilter(json.RawMessage(`{"topic":"work","priority":{"gte":7}}`))
	require.NoError(t, err)
	rs, err = svc.Search(ctx, org, search.Options{Query: "Atlas project", Limit: 20, Metadata: mf})
	require.NoError(t, err)
	require.NotEmpty(t, rs)
	for _, r := range rs {
		assert.Equal(t, "bob", r.UserID, "só a memória com topic=work e priority>=7")
	}
	rs, err = svc.Search(ctx, org, search.Options{Query: "Atlas project", Limit: 20, Metadata: mf, UserID: "alice"})
	require.NoError(t, err)
	assert.Empty(t, rs, "filtro de metadata + user_id=alice: a única que casa é do bob")

	mf, err = search.ParseMetaFilter(json.RawMessage(`{"or":[{"topic":"docs"},{"priority":{"lt":6}}]}`))
	require.NoError(t, err)
	rs, err = svc.Search(ctx, org, search.Options{Query: "Atlas project", Limit: 20, Metadata: mf})
	require.NoError(t, err)
	got := users(rs)
	assert.True(t, got[""] && got["alice"] && !got["bob"], "or: docs (org) + priority<6 (alice)")

	// Compile: memória de usuário final não entra nas fontes da destilação.
	docs, _, err := gatherNewSources(ctx, pool, org, time.Time{}, 100)
	require.NoError(t, err)
	require.Len(t, docs, 1, "só a memória da org é fonte do compile")
	assert.Contains(t, docs[0].Content, "shared handbook")
}
