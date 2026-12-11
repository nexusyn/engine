package memver

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// Origem de um candidato a substituição.
const (
	SourceShadow = "shadow" // detecção ao gravar, modo sombra: só registra
	SourceAuto   = "auto"   // detecção ao gravar, modo ligado: aplicado na hora
	SourceScan   = "scan"   // varredura retroativa (nexus supersede-scan)
)

// Candidate é uma substituição sugerida.
type Candidate struct {
	ID         int64      `json:"id"`
	NewPageID  int64      `json:"new_page_id"`
	NewTitle   string     `json:"new_title"`
	NewCreated time.Time  `json:"new_created_at"`
	OldPageID  int64      `json:"old_page_id"`
	OldTitle   string     `json:"old_title"`
	OldCreated time.Time  `json:"old_created_at"`
	Project    string     `json:"project,omitempty"`
	Verdict    string     `json:"verdict"`
	Confidence float64    `json:"confidence"`
	Reason     string     `json:"reason"`
	Source     string     `json:"source"`
	Status     string     `json:"status"`
	CreatedAt  time.Time  `json:"created_at"`
	DecidedAt  *time.Time `json:"decided_at,omitempty"`
}

// RecordCandidate grava (ou ignora se o par já existe) e devolve o id.
func RecordCandidate(ctx context.Context, tx pgx.Tx, orgID, newID, oldID int64, verdict string, conf float64, reason, source, status string) (int64, error) {
	var id int64
	err := tx.QueryRow(ctx,
		`INSERT INTO supersede_candidates (organization_id, new_page_id, old_page_id, verdict, confidence, reason, source, status, decided_at)
		 VALUES ($1, $2, $3, $4, $5, $6, $7, $8, CASE WHEN $8 = 'pending' THEN NULL ELSE now() END)
		 ON CONFLICT (new_page_id, old_page_id) DO NOTHING
		 RETURNING id`, orgID, newID, oldID, verdict, conf, reason, source, status).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("memver record candidate: %w", err)
	}
	return id, nil
}

// ListFilter filtra a fila de revisão.
type ListFilter struct {
	Status  string // "" = pending
	Verdict string // "" = todos
	Project string
	Limit   int
	Offset  int
}

// ListCandidates lista candidatos com os títulos das duas memórias.
func ListCandidates(ctx context.Context, tx pgx.Tx, orgID int64, f ListFilter) ([]Candidate, int, error) {
	if f.Status == "" {
		f.Status = "pending"
	}
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	where := `c.organization_id = $1 AND c.status = $2
	          AND ($3 = '' OR c.verdict = $3)
	          AND ($4 = '' OR np.project = $4)`
	var total int
	if err := tx.QueryRow(ctx,
		`SELECT count(*) FROM supersede_candidates c JOIN pages np ON np.id = c.new_page_id WHERE `+where,
		orgID, f.Status, f.Verdict, f.Project).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("memver count candidates: %w", err)
	}
	rows, err := tx.Query(ctx,
		`SELECT c.id, c.new_page_id, np.title, np.created_at, c.old_page_id, op.title, op.created_at,
		        COALESCE(np.project, ''), c.verdict, c.confidence, c.reason, c.source, c.status, c.created_at, c.decided_at
		 FROM supersede_candidates c
		 JOIN pages np ON np.id = c.new_page_id
		 JOIN pages op ON op.id = c.old_page_id
		 WHERE `+where+`
		 ORDER BY c.confidence DESC, c.created_at DESC
		 LIMIT $5 OFFSET $6`, orgID, f.Status, f.Verdict, f.Project, f.Limit, f.Offset)
	if err != nil {
		return nil, 0, fmt.Errorf("memver list candidates: %w", err)
	}
	defer rows.Close()
	var out []Candidate
	for rows.Next() {
		var c Candidate
		if err := rows.Scan(&c.ID, &c.NewPageID, &c.NewTitle, &c.NewCreated, &c.OldPageID, &c.OldTitle, &c.OldCreated,
			&c.Project, &c.Verdict, &c.Confidence, &c.Reason, &c.Source, &c.Status, &c.CreatedAt, &c.DecidedAt); err != nil {
			return nil, 0, err
		}
		out = append(out, c)
	}
	return out, total, rows.Err()
}

// ApplyResult diz o que aconteceu ao aplicar um candidato.
type ApplyResult struct {
	Applied   bool   `json:"applied"`
	OldPageID int64  `json:"old_page_id"`
	NewPageID int64  `json:"new_page_id"`
	Note      string `json:"note,omitempty"`
}

// ApplyCandidate fecha a memória antiga apontando para a nova. Só aplica
// veredicto supersede pendente. Se a nova já foi substituída, segue a cadeia
// (superseded_by) até a versão vigente; se a antiga já estava
// fechada, só marca o candidato.
func ApplyCandidate(ctx context.Context, tx pgx.Tx, orgID, candID int64) (ApplyResult, error) {
	var r ApplyResult
	var verdict, status string
	err := tx.QueryRow(ctx,
		`SELECT new_page_id, old_page_id, verdict, status FROM supersede_candidates
		 WHERE id = $1 AND organization_id = $2 FOR UPDATE`, candID, orgID).Scan(&r.NewPageID, &r.OldPageID, &verdict, &status)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	if err != nil {
		return r, fmt.Errorf("memver apply read: %w", err)
	}
	if status != "pending" {
		r.Note = "candidato já decidido (" + status + ")"
		return r, nil
	}
	if verdict != "supersede" {
		r.Note = "veredicto 'extends' não fecha memória; use reject para tirar da fila"
		return r, nil
	}
	// A nova pode ter sido substituída depois (cadeia A→B→C): a antiga passa a
	// apontar para a versão vigente no fim da cadeia, não fica de fora.
	head, err := liveHead(ctx, tx, orgID, r.NewPageID)
	if err != nil {
		return r, err
	}
	if head == 0 {
		r.Note = "a memória nova não está mais vigente; nada aplicado"
		return r, nil
	}
	if head == r.OldPageID {
		r.Note = "a cadeia da memória nova volta para a antiga; nada aplicado"
		return r, nil
	}
	r.NewPageID = head
	closed, err := Close(ctx, tx, orgID, r.OldPageID, r.NewPageID, ReasonReview)
	if err != nil {
		return r, err
	}
	r.Applied = closed
	if !closed {
		r.Note = "a memória antiga já estava fechada"
	}
	if _, err := tx.Exec(ctx, `UPDATE supersede_candidates SET status = 'applied', decided_at = now() WHERE id = $1`, candID); err != nil {
		return r, fmt.Errorf("memver apply mark: %w", err)
	}
	return r, nil
}

// maxChainDepth limita a caminhada por superseded_by (proteção contra ciclo).
const maxChainDepth = 50

// liveHead segue superseded_by a partir de id até a versão vigente. Devolve 0
// se a cadeia termina numa memória fechada sem sucessor (apagada) ou passa do
// limite.
func liveHead(ctx context.Context, tx pgx.Tx, orgID, id int64) (int64, error) {
	for range maxChainDepth {
		var live bool
		var next *int64
		err := tx.QueryRow(ctx,
			`SELECT valid_to IS NULL, superseded_by FROM pages WHERE id = $1 AND organization_id = $2`,
			id, orgID).Scan(&live, &next)
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		if err != nil {
			return 0, fmt.Errorf("memver chain: %w", err)
		}
		if live {
			return id, nil
		}
		if next == nil || *next == id {
			return 0, nil
		}
		id = *next
	}
	return 0, nil
}

// RejectCandidate tira o candidato da fila sem mexer nas memórias.
func RejectCandidate(ctx context.Context, tx pgx.Tx, orgID, candID int64) error {
	ct, err := tx.Exec(ctx,
		`UPDATE supersede_candidates SET status = 'rejected', decided_at = now()
		 WHERE id = $1 AND organization_id = $2 AND status = 'pending'`, candID, orgID)
	if err != nil {
		return fmt.Errorf("memver reject: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}
