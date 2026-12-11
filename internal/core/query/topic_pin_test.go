package query

import (
	"testing"

	"github.com/nexusyn/engine/internal/core/search"
)

func TestPinCurrentTopics(t *testing.T) {
	old := search.Result{ChunkID: 1, PageTitle: "wiki antiga de deploy"}
	other := search.Result{ChunkID: 2}
	cur := search.Result{ChunkID: 3, Topic: "reachyn/prod"}
	q := "qual commit do Reachyn está em produção"

	// rerank cortou a vigente: volta do pool e vai para o topo
	got := pinCurrentTopics(q, []search.Result{old, other}, []search.Result{other, cur, old}, 2)
	if len(got) != 2 || got[0].ChunkID != 3 || got[1].ChunkID != 1 {
		t.Fatalf("got %+v", got)
	}
	// já presente no meio: sobe, sem duplicar
	got = pinCurrentTopics(q, []search.Result{old, cur, other}, nil, 10)
	if len(got) != 3 || got[0].ChunkID != 3 {
		t.Fatalf("got %+v", got)
	}
	// pergunta sem o assunto: intacto
	got = pinCurrentTopics("como está a produção", []search.Result{old, cur}, nil, 10)
	if got[0].ChunkID != 1 {
		t.Fatalf("não devia fixar: %+v", got)
	}
}
