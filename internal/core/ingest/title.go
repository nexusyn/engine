package ingest

import (
	"os"
	"regexp"
	"strings"
	"unicode/utf8"
)

// maxTitleRunes limita o título copiado para o chunk (títulos longos viram ruído).
const maxTitleRunes = 300

// ChunkTitleEnabled diz se o título da page vai no início do 1º chunk.
// NEXUS_CHUNK_TITLE=off desliga (ex.: bench que quer o corpo cru).
//
// Por quê: o chunk é o que a busca enxerga (vetor + texto). Memória de estado
// costuma carregar o fato principal no título ("Reachyn prod em ada994f") e o
// corpo só detalha — sem o título no chunk, a memória vigente nem entrava no
// pool de candidatos de "em qual commit está a produção?" (2026-12-11).
func ChunkTitleEnabled() bool {
	return !strings.EqualFold(strings.TrimSpace(os.Getenv("NEXUS_CHUNK_TITLE")), "off")
}

// idHeaderRe casa o cabeçalho que os prompts internos usam para listar fontes
// ("### [id 4620] Título"). Se um LLM o devolve como título, ele não é título.
var idHeaderRe = regexp.MustCompile(`^[#\s]*\[id \d+\]\s*`)

// idHeaderLineRe casa uma linha inteira desse cabeçalho no início de um chunk.
var idHeaderLineRe = regexp.MustCompile(`^#*\s*\[id \d+\][^\n]*\n\n`)

// CleanTitle tira marcas de markdown e o cabeçalho "[id N]" do início do título.
func CleanTitle(title string) string {
	t := strings.TrimSpace(title)
	t = idHeaderRe.ReplaceAllString(t, "")
	return strings.TrimSpace(strings.TrimLeft(t, "# "))
}

// TitledContent devolve o conteúdo com o título (limpo) na frente
// ("título\n\ncorpo") e true; ou o conteúdo intacto e false quando não há título
// útil ou o corpo já começa por ele (idempotente, inclusive com "#" no título).
func TitledContent(title, content string) (string, bool) {
	t := CleanTitle(title)
	if t == "" || strings.EqualFold(t, "untitled") {
		return content, false
	}
	if utf8.RuneCountInString(t) > maxTitleRunes {
		t = string([]rune(t)[:maxTitleRunes])
	}
	body := strings.TrimLeft(strings.TrimSpace(content), "# ")
	if strings.HasPrefix(strings.ToLower(body), strings.ToLower(t)) {
		return content, false
	}
	return t + "\n\n" + content, true
}

// CanonicalFirstChunk devolve o 1º chunk na forma canônica: título limpo + corpo,
// tirando cópias repetidas do título e cabeçalhos "[id N]" que ficaram no início
// (conserto do backfill de 2026-12-11, que duplicou títulos começados por "#").
func CanonicalFirstChunk(title, content string) string {
	t := CleanTitle(title)
	if utf8.RuneCountInString(t) > maxTitleRunes {
		t = string([]rune(t)[:maxTitleRunes])
	}
	body := content
	for {
		if loc := idHeaderLineRe.FindStringIndex(body); loc != nil {
			body = body[loc[1]:]
			continue
		}
		if t != "" && strings.HasPrefix(body, t+"\n\n") {
			body = body[len(t)+2:]
			continue
		}
		break
	}
	out, _ := TitledContent(t, body)
	return out
}

// WithTitle aplica TitledContent ao 1º chunk (se ligado). Os demais ficam
// como estão: o título só precisa estar uma vez para a page ser achada.
func WithTitle(title string, chunks []Chunk) []Chunk {
	if len(chunks) == 0 || !ChunkTitleEnabled() {
		return chunks
	}
	if c, ok := TitledContent(title, chunks[0].Content); ok {
		chunks[0].Content = c
	}
	return chunks
}
