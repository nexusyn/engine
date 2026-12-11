// Package memver mantém a memória atualizada sem perder o passado: versão anterior
// guardada a cada edição (page_revisions), substituição com elo antiga→nova
// (pages.superseded_by + valid_to), chave de assunto (pages.topic) e restauração.
//
// É a fonte única usada pelo HTTP (api/memory_edit.go), pelo MCP (mcp/server.go),
// pelo ingest (job/ingest_job.go) e pelos jobs de detecção e recompilação. Toda
// função recebe a tx já com o tenant aplicado (tenant.RunWithTenant): o RLS garante
// o isolamento, e o filtro por organization_id fica explícito por defesa em
// profundidade.
//
// Estudo e decisões: docs/estudo-2026-12-11-memoria-sempre-atualizada.md.
package memver

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/nexusyn/engine/internal/core/ingest"
	"github.com/nexusyn/engine/internal/dateutil"
)

// Motivos gravados em page_revisions.reason e em metadata.closed_reason.
const (
	ReasonUpdate   = "update"  // edição por update_memory / PUT /v1/memories/{id}
	ReasonCompile  = "compile" // o compile reescreveu a página derivada
	ReasonRefresh  = "refresh" // derivado refeito porque uma fonte mudou
	ReasonRestore  = "restore" // versão antiga restaurada
	ReasonDelete   = "delete"  // apagada pelo usuário/agente
	ReasonExplicit = "supersedes"
	ReasonTopic    = "topic"
	ReasonParaphr  = "paraphrase"
	ReasonAuto     = "auto"   // detecção automática (Fase 2, modo on)
	ReasonReview   = "review" // aplicada após revisão humana (candidato)
	ReasonOrphan   = "sources-removed"
)

// MaxSupersedes limita quantos ids um único add_memory pode fechar.
const MaxSupersedes = 20

var topicRe = regexp.MustCompile(`^[a-z0-9][a-z0-9/_.-]{0,99}$`)

// ErrInvalidTopic é devolvido quando o topic não casa a allowlist.
var ErrInvalidTopic = errors.New("topic inválido: use minúsculas, números e / _ . - (até 100 caracteres), ex.: reachyn/prod")

// NormalizeTopic aplica trim + lowercase e valida pela allowlist. "" = sem topic.
func NormalizeTopic(s string) (string, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	if t == "" {
		return "", nil
	}
	if !topicRe.MatchString(t) {
		return "", ErrInvalidTopic
	}
	return t, nil
}

// NormalizeSupersedes remove ids inválidos/repetidos e aplica o teto.
func NormalizeSupersedes(ids []int64) ([]int64, error) {
	seen := map[int64]bool{}
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	if len(out) > MaxSupersedes {
		return nil, fmt.Errorf("supersedes aceita no máximo %d ids", MaxSupersedes)
	}
	return out, nil
}

// Snapshot copia o estado atual da page para page_revisions e devolve o número da
// versão gravada. Chamar ANTES de sobrescrever. Page inexistente → (0, nil).
func Snapshot(ctx context.Context, tx pgx.Tx, orgID, pageID, agentID int64, reason string) (int, error) {
	var v int
	err := tx.QueryRow(ctx, `
		INSERT INTO page_revisions (organization_id, page_id, version, title, content, project, metadata, reason, agent_id)
		SELECT p.organization_id, p.id,
		       COALESCE((SELECT max(version) FROM page_revisions r WHERE r.page_id = p.id), 0) + 1,
		       p.title, p.content, p.project, p.metadata, $3, NULLIF($4::bigint, 0)
		FROM pages p WHERE p.id = $1 AND p.organization_id = $2
		RETURNING version`, pageID, orgID, reason, agentID).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("memver snapshot %d: %w", pageID, err)
	}
	return v, nil
}

// Rechunk troca os chunks de texto da page pelos do conteúdo novo (embedding NULL →
// o EmbedBatch recalcula). Os chunks de fato (metadata.kind=fact) saem junto e são
// re-extraídos pelo chamador, se a extração estiver ligada.
func Rechunk(ctx context.Context, tx pgx.Tx, orgID, pageID int64, content string) (int, error) {
	if _, err := tx.Exec(ctx, `DELETE FROM chunks WHERE page_id = $1 AND organization_id = $2`, pageID, orgID); err != nil {
		return 0, fmt.Errorf("memver rechunk delete: %w", err)
	}
	// Título ATUAL (os chamadores fazem o UPDATE do título antes, na mesma tx).
	var title string
	if err := tx.QueryRow(ctx, `SELECT title FROM pages WHERE id = $1 AND organization_id = $2`, pageID, orgID).Scan(&title); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("memver rechunk title: %w", err)
	}
	chunks := ingest.WithTitle(title, ingest.ChunkText(content, ingest.DefaultChunkConfig()))
	for _, c := range chunks {
		if _, err := tx.Exec(ctx,
			`INSERT INTO chunks (organization_id, page_id, position, content, dates) VALUES ($1, $2, $3, $4, $5)`,
			orgID, pageID, c.Position, c.Content, dateutil.DateSearchTokens(c.Content)); err != nil {
			return 0, fmt.Errorf("memver rechunk insert: %w", err)
		}
	}
	return len(chunks), nil
}

// InvalidateEdges fecha as arestas do grafo extraídas desta page (elas descreviam
// um texto que não vale mais). O re-extract do texto novo cria as atuais.
func InvalidateEdges(ctx context.Context, tx pgx.Tx, orgID, pageID int64) (int64, error) {
	ct, err := tx.Exec(ctx,
		`UPDATE edges SET valid_to = now() WHERE organization_id = $1 AND source_page_id = $2 AND valid_to IS NULL`,
		orgID, pageID)
	if err != nil {
		return 0, fmt.Errorf("memver invalidate edges: %w", err)
	}
	return ct.RowsAffected(), nil
}

// Prev é o estado de uma page antes de uma mudança (para auditoria).
type Prev struct {
	Domain  string
	Title   string
	Content string
	Project string
}

// UpdateInput descreve uma edição in-place com versão guardada.
type UpdateInput struct {
	OrgID   int64
	PageID  int64
	AgentID int64
	Title   string // "" mantém
	Content string
	Project string // "" mantém (já sanitizado pelo chamador)
	Topic   *string
	Reason  string // default ReasonUpdate
}

// UpdateResult devolve o que mudou.
type UpdateResult struct {
	Found   bool
	Version int // versão guardada (a anterior); 0 se a page não existia
	Chunks  int
	Prev    Prev
}

// Update guarda a versão atual em page_revisions, sobrescreve a page vigente,
// re-chunka e invalida as arestas do texto antigo. O chamador enfileira re-embed,
// re-extract de entidades/fatos e a recompilação dos derivados (EnqueueAfterChange).
func Update(ctx context.Context, tx pgx.Tx, in UpdateInput) (UpdateResult, error) {
	var res UpdateResult
	err := tx.QueryRow(ctx,
		`SELECT domain, title, content, COALESCE(project, '') FROM pages
		 WHERE id = $1 AND organization_id = $2 AND valid_to IS NULL FOR UPDATE`,
		in.PageID, in.OrgID).Scan(&res.Prev.Domain, &res.Prev.Title, &res.Prev.Content, &res.Prev.Project)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, nil
	}
	if err != nil {
		return res, fmt.Errorf("memver update read: %w", err)
	}
	reason := in.Reason
	if reason == "" {
		reason = ReasonUpdate
	}
	if res.Version, err = Snapshot(ctx, tx, in.OrgID, in.PageID, in.AgentID, reason); err != nil {
		return res, err
	}
	var topicArg any // nil = mantém
	setTopic := false
	if in.Topic != nil {
		setTopic = true
		if *in.Topic != "" {
			topicArg = *in.Topic
		}
	}
	if _, err := tx.Exec(ctx,
		`UPDATE pages SET content = $2, title = COALESCE(NULLIF($3, ''), title), content_changed_at = now(),
		        project = COALESCE(NULLIF($5, ''), project),
		        topic = CASE WHEN $6 THEN $7::text ELSE topic END
		 WHERE id = $1 AND organization_id = $4 AND valid_to IS NULL`,
		in.PageID, in.Content, in.Title, in.OrgID, in.Project, setTopic, topicArg); err != nil {
		return res, fmt.Errorf("memver update: %w", err)
	}
	res.Found = true
	if res.Chunks, err = Rechunk(ctx, tx, in.OrgID, in.PageID, in.Content); err != nil {
		return res, err
	}
	if _, err := InvalidateEdges(ctx, tx, in.OrgID, in.PageID); err != nil {
		return res, err
	}
	return res, nil
}

// Close fecha uma page vigente: valid_to = now(), superseded_by (se newID > 0),
// motivo em metadata.closed_reason, remove os chunks do recall e invalida as
// arestas. Devolve false se a page não estava vigente (ou é a própria newID).
func Close(ctx context.Context, tx pgx.Tx, orgID, pageID, newID int64, reason string) (bool, error) {
	if pageID <= 0 || pageID == newID {
		return false, nil
	}
	ct, err := tx.Exec(ctx,
		`UPDATE pages SET valid_to = now(), superseded_by = NULLIF($3::bigint, 0),
		        metadata = COALESCE(metadata, '{}'::jsonb) || jsonb_build_object('closed_reason', $4::text)
		 WHERE id = $1 AND organization_id = $2 AND valid_to IS NULL`,
		pageID, orgID, newID, reason)
	if err != nil {
		return false, fmt.Errorf("memver close %d: %w", pageID, err)
	}
	if ct.RowsAffected() == 0 {
		return false, nil
	}
	if _, err := tx.Exec(ctx, `DELETE FROM chunks WHERE page_id = $1 AND organization_id = $2`, pageID, orgID); err != nil {
		return false, fmt.Errorf("memver close chunks: %w", err)
	}
	if _, err := InvalidateEdges(ctx, tx, orgID, pageID); err != nil {
		return false, err
	}
	return true, nil
}

// Scope é o escopo de uma memória: só se substitui memória do mesmo escopo
// (um usuário final nunca fecha a memória de outro).
type Scope struct {
	OrgID   int64
	Project string
	UserID  string
}

// SupersedeExplicit fecha os ids que o agente apontou (add_memory supersedes),
// restrito ao mesmo user_id da memória nova (memória de usuário não fecha a da org
// nem a de outro usuário). Projeto pode diferir: o agente escolheu o id.
func SupersedeExplicit(ctx context.Context, tx pgx.Tx, sc Scope, newID int64, ids []int64) ([]int64, error) {
	var closed []int64
	for _, id := range ids {
		var ok bool
		if err := tx.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM pages WHERE id = $1 AND organization_id = $2 AND valid_to IS NULL
			   AND user_id IS NOT DISTINCT FROM NULLIF($3, ''))`, id, sc.OrgID, sc.UserID).Scan(&ok); err != nil {
			return closed, fmt.Errorf("memver supersede check %d: %w", id, err)
		}
		if !ok {
			continue
		}
		done, err := Close(ctx, tx, sc.OrgID, id, newID, ReasonExplicit)
		if err != nil {
			return closed, err
		}
		if done {
			closed = append(closed, id)
		}
	}
	return closed, nil
}

// SupersedeTopic fecha as outras memórias vigentes do mesmo (org, project, user_id,
// topic) e grava o topic na memória nova. topic "" = no-op.
func SupersedeTopic(ctx context.Context, tx pgx.Tx, sc Scope, newID int64, topic string) ([]int64, error) {
	if topic == "" {
		return nil, nil
	}
	if _, err := tx.Exec(ctx, `UPDATE pages SET topic = $2 WHERE id = $1 AND organization_id = $3`, newID, topic, sc.OrgID); err != nil {
		return nil, fmt.Errorf("memver set topic: %w", err)
	}
	rows, err := tx.Query(ctx,
		`SELECT id FROM pages
		 WHERE organization_id = $1 AND topic = $2 AND valid_to IS NULL AND id <> $3
		   AND project IS NOT DISTINCT FROM NULLIF($4, '')
		   AND user_id IS NOT DISTINCT FROM NULLIF($5, '')
		 ORDER BY id FOR UPDATE`, sc.OrgID, topic, newID, sc.Project, sc.UserID)
	if err != nil {
		return nil, fmt.Errorf("memver topic list: %w", err)
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var closed []int64
	for _, id := range ids {
		done, err := Close(ctx, tx, sc.OrgID, id, newID, ReasonTopic)
		if err != nil {
			return closed, err
		}
		if done {
			closed = append(closed, id)
		}
	}
	return closed, nil
}

// Restore volta uma memória ao ar.
//   - version == 0: reabre a page fechada (substituída ou apagada) com o conteúdo
//     que ela tinha ao fechar.
//   - version > 0: a page continua vigente e o conteúdo volta ao da versão pedida
//     (a versão atual é guardada antes, então nada se perde).
//
// Devolve o conteúdo restaurado (para o chamador re-embedar/re-extrair).
func Restore(ctx context.Context, tx pgx.Tx, orgID, pageID, agentID int64, version int) (string, error) {
	if version > 0 {
		var title, content string
		err := tx.QueryRow(ctx,
			`SELECT title, content FROM page_revisions WHERE page_id = $1 AND organization_id = $2 AND version = $3`,
			pageID, orgID, version).Scan(&title, &content)
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		if err != nil {
			return "", fmt.Errorf("memver restore read: %w", err)
		}
		res, err := Update(ctx, tx, UpdateInput{OrgID: orgID, PageID: pageID, AgentID: agentID, Title: title, Content: content, Reason: ReasonRestore})
		if err != nil {
			return "", err
		}
		if !res.Found {
			return "", ErrNotFound
		}
		return content, nil
	}
	var content string
	err := tx.QueryRow(ctx,
		`UPDATE pages SET valid_to = NULL, superseded_by = NULL, content_changed_at = now(),
		        metadata = (COALESCE(metadata, '{}'::jsonb) - 'closed_reason') || jsonb_build_object('restored_at', now())
		 WHERE id = $1 AND organization_id = $2 AND valid_to IS NOT NULL
		 RETURNING content`, pageID, orgID).Scan(&content)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("memver reopen: %w", err)
	}
	if _, err := Rechunk(ctx, tx, orgID, pageID, content); err != nil {
		return "", err
	}
	// Candidatos aplicados que fecharam esta page passam a "reverted".
	if _, err := tx.Exec(ctx,
		`UPDATE supersede_candidates SET status = 'reverted', decided_at = now()
		 WHERE organization_id = $1 AND old_page_id = $2 AND status = 'applied'`, orgID, pageID); err != nil {
		return "", fmt.Errorf("memver restore candidates: %w", err)
	}
	return content, nil
}

// ErrNotFound: page/versão inexistente (ou já no estado pedido).
var ErrNotFound = errors.New("memória ou versão não encontrada")

// PageState é o estado de uma page para a tela de histórico.
type PageState struct {
	ID           int64      `json:"id"`
	Title        string     `json:"title"`
	Content      string     `json:"content"`
	Domain       string     `json:"domain"`
	Project      string     `json:"project,omitempty"`
	Topic        string     `json:"topic,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	ValidTo      *time.Time `json:"valid_to,omitempty"` // nil = vigente
	SupersededBy *int64     `json:"superseded_by,omitempty"`
	ClosedReason string     `json:"closed_reason,omitempty"`
	Current      bool       `json:"current"`
}

// Revision é uma versão anterior guardada.
type Revision struct {
	Version   int       `json:"version"`
	Title     string    `json:"title"`
	Content   string    `json:"content"`
	Reason    string    `json:"reason"`
	CreatedAt time.Time `json:"created_at"`
}

// ChainItem é uma memória antes ou depois desta na cadeia de substituição.
type ChainItem struct {
	ID        int64      `json:"id"`
	Title     string     `json:"title"`
	CreatedAt time.Time  `json:"created_at"`
	ValidTo   *time.Time `json:"valid_to,omitempty"`
	Reason    string     `json:"reason,omitempty"`
}

// History é tudo o que se sabe do passado de uma memória.
type History struct {
	Page       PageState   `json:"page"`
	Revisions  []Revision  `json:"revisions"`   // mais nova primeiro
	Replaces   []ChainItem `json:"replaces"`    // memórias que esta substituiu
	ReplacedBy []ChainItem `json:"replaced_by"` // cadeia até a vigente (1º = sucessor direto)
	CurrentID  int64       `json:"current_id"`  // a vigente no fim da cadeia (0 = nenhuma)
}

const maxChain = 20

// GetHistory lê a page (vigente ou fechada), as versões guardadas e a cadeia de
// substituição nos dois sentidos.
func GetHistory(ctx context.Context, tx pgx.Tx, orgID, pageID int64) (History, error) {
	var h History
	var project, topic, closed *string
	err := tx.QueryRow(ctx,
		`SELECT id, title, content, domain, project, topic, created_at, valid_to, superseded_by, metadata->>'closed_reason'
		 FROM pages WHERE id = $1 AND organization_id = $2`, pageID, orgID).
		Scan(&h.Page.ID, &h.Page.Title, &h.Page.Content, &h.Page.Domain, &project, &topic,
			&h.Page.CreatedAt, &h.Page.ValidTo, &h.Page.SupersededBy, &closed)
	if errors.Is(err, pgx.ErrNoRows) {
		return h, ErrNotFound
	}
	if err != nil {
		return h, fmt.Errorf("memver history page: %w", err)
	}
	h.Page.Project, h.Page.Topic, h.Page.ClosedReason = deref(project), deref(topic), deref(closed)
	h.Page.Current = h.Page.ValidTo == nil

	rows, err := tx.Query(ctx,
		`SELECT version, title, content, reason, created_at FROM page_revisions
		 WHERE page_id = $1 AND organization_id = $2 ORDER BY version DESC LIMIT 50`, pageID, orgID)
	if err != nil {
		return h, fmt.Errorf("memver history revisions: %w", err)
	}
	for rows.Next() {
		var r Revision
		if err := rows.Scan(&r.Version, &r.Title, &r.Content, &r.Reason, &r.CreatedAt); err != nil {
			rows.Close()
			return h, err
		}
		h.Revisions = append(h.Revisions, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return h, err
	}

	rows, err = tx.Query(ctx,
		`SELECT id, title, created_at, valid_to, COALESCE(metadata->>'closed_reason', '') FROM pages
		 WHERE superseded_by = $1 AND organization_id = $2 ORDER BY created_at DESC LIMIT 50`, pageID, orgID)
	if err != nil {
		return h, fmt.Errorf("memver history replaces: %w", err)
	}
	for rows.Next() {
		var c ChainItem
		if err := rows.Scan(&c.ID, &c.Title, &c.CreatedAt, &c.ValidTo, &c.Reason); err != nil {
			rows.Close()
			return h, err
		}
		h.Replaces = append(h.Replaces, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return h, err
	}

	if h.Page.Current {
		h.CurrentID = h.Page.ID
	}
	next := h.Page.SupersededBy
	seen := map[int64]bool{pageID: true}
	for i := 0; next != nil && i < maxChain && !seen[*next]; i++ {
		seen[*next] = true
		var c ChainItem
		var sb *int64
		err := tx.QueryRow(ctx,
			`SELECT id, title, created_at, valid_to, superseded_by FROM pages WHERE id = $1 AND organization_id = $2`,
			*next, orgID).Scan(&c.ID, &c.Title, &c.CreatedAt, &c.ValidTo, &sb)
		if errors.Is(err, pgx.ErrNoRows) {
			break
		}
		if err != nil {
			return h, fmt.Errorf("memver history chain: %w", err)
		}
		h.ReplacedBy = append(h.ReplacedBy, c)
		if c.ValidTo == nil {
			h.CurrentID = c.ID
		}
		next = sb
	}
	return h, nil
}

// CurrentOf segue superseded_by até a page vigente (0 = a cadeia termina fechada,
// ex.: a última foi apagada).
func CurrentOf(ctx context.Context, tx pgx.Tx, orgID, pageID int64) (int64, error) {
	id := pageID
	seen := map[int64]bool{}
	for i := 0; i < maxChain; i++ {
		if seen[id] {
			return 0, nil
		}
		seen[id] = true
		var validTo *time.Time
		var sb *int64
		err := tx.QueryRow(ctx, `SELECT valid_to, superseded_by FROM pages WHERE id = $1 AND organization_id = $2`, id, orgID).
			Scan(&validTo, &sb)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		if err != nil {
			return 0, err
		}
		if validTo == nil {
			return id, nil
		}
		if sb == nil {
			return 0, nil
		}
		id = *sb
	}
	return 0, nil
}

// ReplacesOf devolve, para cada id vigente pedido, os ids que ele substituiu
// (usado para anotar resultados de busca: "esta substitui #X").
func ReplacesOf(ctx context.Context, tx pgx.Tx, orgID int64, ids []int64) (map[int64][]int64, error) {
	out := map[int64][]int64{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := tx.Query(ctx,
		`SELECT superseded_by, id FROM pages WHERE organization_id = $1 AND superseded_by = ANY($2) ORDER BY id DESC`,
		orgID, ids)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var by, id int64
		if err := rows.Scan(&by, &id); err != nil {
			return out, err
		}
		if len(out[by]) < 10 {
			out[by] = append(out[by], id)
		}
	}
	return out, rows.Err()
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// ClosedHit é uma memória fora de vigência que casou com a busca no histórico.
type ClosedHit struct {
	ID           int64     `json:"id"`
	Title        string    `json:"title"`
	Snippet      string    `json:"snippet"`
	Project      string    `json:"project,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	ValidTo      time.Time `json:"valid_to"`
	SupersededBy *int64    `json:"superseded_by,omitempty"`
	ClosedReason string    `json:"closed_reason,omitempty"`
}

var wordRe = regexp.MustCompile(`[\p{L}\p{N}]{3,}`)

// historyQuery monta um tsquery OR seguro: só palavras (letras/números, ≥ 3), sem
// a sintaxe do tsquery (nada do texto do usuário vira operador).
func historyQuery(q string) string {
	words := wordRe.FindAllString(strings.ToLower(q), 12)
	return strings.Join(words, " | ")
}

// SearchClosed busca por palavras nas memórias FECHADAS (substituídas/apagadas).
// Os chunks delas saem do recall ao fechar, então a busca no histórico é lexical
// sobre pages.content_tsv. Mesmo escopo da busca normal: project → projeto +
// globais; userID → do usuário + da org.
func SearchClosed(ctx context.Context, tx pgx.Tx, orgID int64, query, project, userID string, limit int) ([]ClosedHit, error) {
	tsq := historyQuery(query)
	if tsq == "" {
		return nil, nil
	}
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	rows, err := tx.Query(ctx,
		`SELECT id, title, left(content, 400), COALESCE(project, ''), created_at, valid_to, superseded_by,
		        COALESCE(metadata->>'closed_reason', '')
		 FROM pages
		 WHERE organization_id = $1 AND valid_to IS NOT NULL
		   AND content_tsv @@ to_tsquery('english', $2)
		   AND ($3 = '' OR project = $3 OR project IS NULL)
		   AND ($4 = '' OR user_id = $4 OR user_id IS NULL)
		 ORDER BY ts_rank(content_tsv, to_tsquery('english', $2)) DESC, valid_to DESC
		 LIMIT $5`, orgID, tsq, project, userID, limit)
	if err != nil {
		return nil, fmt.Errorf("memver search closed: %w", err)
	}
	defer rows.Close()
	var out []ClosedHit
	for rows.Next() {
		var h ClosedHit
		if err := rows.Scan(&h.ID, &h.Title, &h.Snippet, &h.Project, &h.CreatedAt, &h.ValidTo, &h.SupersededBy, &h.ClosedReason); err != nil {
			return nil, err
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
