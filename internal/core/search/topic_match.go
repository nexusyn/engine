package search

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/jackc/pgx/v5"
)

// TopicMatchWeight pesa o canal de assunto no RRF. Alto de propósito: a page
// com topic é, por construção, A versão vigente daquele assunto (a anterior com
// o mesmo topic foi fechada no ingest) — "qual commit está em produção?" quer
// exatamente ela, mesmo quando o corpo fala de outro detalhe do deploy.
const TopicMatchWeight = 2.0

// maxTopicsScanned limita quantos topics distintos a org pode ter avaliados por
// query (custo previsível; acima disso o canal só olha os mais recentes).
const maxTopicsScanned = 500

// topicSearch é o canal de assunto: se TODOS os termos de um topic ("reachyn/prod")
// aparecem na query (como prefixo de uma palavra: "prod" casa "produção"), traz o
// 1º chunk das pages vigentes com esse topic. Sem topic na org → no-op barato.
func topicSearch(ctx context.Context, tx pgx.Tx, query string, limit int, f PageFilter) ([]int64, error) {
	words := topicWords(query)
	if len(words) == 0 {
		return nil, nil
	}
	q := `SELECT p.topic FROM pages p JOIN chunks c ON c.page_id = p.id AND c.position = 0
	       WHERE p.topic IS NOT NULL AND p.valid_to IS NULL`
	args := make([]any, 0, 4)
	q, args = f.appendSQL(q, args)
	q += fmt.Sprintf(` GROUP BY p.topic ORDER BY max(p.created_at) DESC LIMIT %d`, maxTopicsScanned)
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("topic list: %w", err)
	}
	var matched []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return nil, err
		}
		if topicMatches(t, words) {
			matched = append(matched, t)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(matched) == 0 {
		return nil, nil
	}
	q = `SELECT c.id FROM chunks c JOIN pages p ON p.id = c.page_id
	      WHERE c.position = 0 AND p.valid_to IS NULL`
	args = args[:0]
	q, args = f.appendSQL(q, args)
	args = append(args, matched)
	q += fmt.Sprintf(` AND p.topic = ANY($%d) ORDER BY p.created_at DESC LIMIT $%d`, len(args), len(args)+1)
	args = append(args, limit)
	rows, err = tx.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("topic search: %w", err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// TopicMatchesQuery diz se a pergunta cita o assunto inteiro (mesma regra do
// canal de assunto). Usado pelo query para fixar a versão vigente no topo.
func TopicMatchesQuery(topic, query string) bool {
	return topic != "" && topicMatches(topic, topicWords(query))
}

// topicMatches: cada termo do topic (≥2 letras) é prefixo de alguma palavra da query.
func topicMatches(topic string, words []string) bool {
	terms := topicWords(topic)
	if len(terms) == 0 {
		return false
	}
	for _, t := range terms {
		ok := false
		for _, w := range words {
			if strings.HasPrefix(w, t) {
				ok = true
				break
			}
		}
		if !ok {
			return false
		}
	}
	return true
}

// topicWords normaliza (minúsculas, sem acento) e quebra em palavras de ≥2 letras.
func topicWords(s string) []string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if base, ok := accentFold[r]; ok {
			r = base
		}
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		} else {
			b.WriteRune(' ')
		}
	}
	var out []string
	for _, w := range strings.Fields(b.String()) {
		if len([]rune(w)) >= 2 {
			out = append(out, w)
		}
	}
	return out
}

var accentFold = map[rune]rune{
	'á': 'a', 'à': 'a', 'â': 'a', 'ã': 'a', 'ä': 'a',
	'é': 'e', 'è': 'e', 'ê': 'e', 'ë': 'e',
	'í': 'i', 'ì': 'i', 'î': 'i', 'ï': 'i',
	'ó': 'o', 'ò': 'o', 'ô': 'o', 'õ': 'o', 'ö': 'o',
	'ú': 'u', 'ù': 'u', 'û': 'u', 'ü': 'u',
	'ç': 'c', 'ñ': 'n',
}
