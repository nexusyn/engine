package query

import "github.com/nexusyn/engine/internal/core/search"

// pinCurrentTopics fixa no topo as fontes que são a versão VIGENTE de um assunto
// (topic) citado inteiro na pergunta — e as traz de volta do pool pré-rerank se
// o rerank as cortou. O rerank só olha o texto: uma memória "Reachyn prod em X"
// cujo corpo fala de outro detalhe perdia para wikis antigas sobre deploy, e a
// resposta saía com um commit velho (2026-12-11). Sem topic citado → no-op.
func pinCurrentTopics(question string, results, pool []search.Result, limit int) []search.Result {
	isPin := func(r search.Result) bool { return search.TopicMatchesQuery(r.Topic, question) }
	var pinned []search.Result
	seen := map[int64]bool{}
	for _, src := range [][]search.Result{results, pool} {
		for _, r := range src {
			if isPin(r) && !seen[r.ChunkID] {
				seen[r.ChunkID] = true
				pinned = append(pinned, r)
			}
		}
	}
	if len(pinned) == 0 {
		return results
	}
	out := make([]search.Result, 0, len(results)+len(pinned))
	out = append(out, pinned...)
	for _, r := range results {
		if !seen[r.ChunkID] {
			out = append(out, r)
		}
	}
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}
