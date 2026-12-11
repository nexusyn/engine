// Package facts extrai FATOS ATÔMICOS de uma memória (Trilha 2.1 do plano
// competitivo de 2026-11-18).
//
// A página bruta continua sendo a fonte de verdade; os fatos são frases curtas e
// autocontidas guardadas como chunks extras da própria página (metadata
// kind=fact). Ficam visíveis aos cinco canais de busca sem canal novo, herdam o
// escopo da página (user_id/projeto) e somem junto com ela no dedup/remoção.
//
// ADD-only: um fato novo nunca apaga um antigo. Conflito entre fatos é assunto da
// resolução de contradições (2.3).
package facts

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/nexusyn/engine/internal/provider/llm"
)

// MaxFacts limita quantos fatos uma página gera (custo de embedding/ruído).
const MaxFacts = 40

// maxFactChars corta fato longo demais (fato atômico é uma frase).
const maxFactChars = 400

// maxInputRunes limita o texto mandado ao LLM (páginas são até ~6k chars no
// uso comum; o teto protege contra páginas enormes).
const maxInputRunes = 24_000

// Fact é um fato extraído.
type Fact struct {
	Text string `json:"text"`
	// Date é a data a que o fato se refere (YYYY-MM-DD), quando a conversa permite
	// determinar; vazio caso contrário.
	Date string `json:"date,omitempty"`
}

const systemPrompt = `You extract durable, atomic facts from a memory (often a chat between a user and an assistant) so they can be recalled later.

Rules:
- One fact per item, one short self-contained sentence. Resolve pronouns ("I", "my project") to explicit subjects ("The user", "The user's budget tracker").
- Keep exact specifics: numbers, amounts, names, versions, dates, places, deadlines, quantities.
- Capture: facts about the user and their world, preferences and dislikes, decisions, plans and deadlines, changes ("switched from X to Y", "moved the deadline to Z"), constraints and instructions the user gave about how to be answered.
- Facts stated only by the assistant count only if the user accepted or acted on them.
- If a fact updates an earlier one, state the new value explicitly ("The user now ...").
- Skip greetings, generic advice, code bodies and anything not specific to this user.
- If the text has a "[Session date: YYYY/MM/DD]" header, use it to resolve relative dates and fill "date" as YYYY-MM-DD; otherwise leave "date" empty.
- At most 40 facts; prefer the most specific ones.

Output ONLY JSON: {"facts":[{"text":"...","date":"YYYY-MM-DD"}]}`

// Extract chama o LLM e devolve os fatos (deduplicados, limpos, no máximo MaxFacts).
func Extract(ctx context.Context, provider llm.Provider, content string, observedAt time.Time) ([]Fact, error) {
	if provider == nil {
		return nil, fmt.Errorf("facts: llm provider nil")
	}
	if r := []rune(content); len(r) > maxInputRunes {
		content = string(r[:maxInputRunes])
	}
	user := content
	if !observedAt.IsZero() {
		user = fmt.Sprintf("[Observed: %s]\n%s", observedAt.UTC().Format("2006-01-02"), content)
	}
	res, err := provider.Complete(ctx, llm.Prompt{
		System:      systemPrompt,
		User:        user,
		MaxTokens:   8192,
		Temperature: 0,
		JSONMode:    true,
	})
	if err != nil {
		return nil, fmt.Errorf("facts: llm: %w", err)
	}
	return Parse(res.Content)
}

// Parse lê a saída do LLM (tolerante a cerca de código e texto em volta).
func Parse(raw string) ([]Fact, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(s, "```") {
		s = strings.TrimPrefix(s, "```json")
		s = strings.TrimPrefix(s, "```")
		s = strings.TrimSuffix(strings.TrimSpace(s), "```")
	}
	if i, j := strings.Index(s, "{"), strings.LastIndex(s, "}"); i >= 0 && j > i {
		s = s[i : j+1]
	}
	var out struct {
		Facts []Fact `json:"facts"`
	}
	if err := json.Unmarshal([]byte(s), &out); err != nil {
		return nil, fmt.Errorf("facts: json inválido: %w", err)
	}
	seen := make(map[string]bool, len(out.Facts))
	facts := make([]Fact, 0, len(out.Facts))
	for _, f := range out.Facts {
		t := strings.Join(strings.Fields(f.Text), " ")
		if t == "" {
			continue
		}
		if r := []rune(t); len(r) > maxFactChars {
			t = string(r[:maxFactChars])
		}
		key := strings.ToLower(t)
		if seen[key] {
			continue
		}
		seen[key] = true
		d := strings.TrimSpace(f.Date)
		if _, err := time.Parse("2006-01-02", d); err != nil {
			d = ""
		}
		facts = append(facts, Fact{Text: t, Date: d})
		if len(facts) == MaxFacts {
			break
		}
	}
	return facts, nil
}

// ChunkText é o texto do chunk de um fato. A data vai no começo no formato do
// cabeçalho de sessão, para o canal de datas e a ordenação temporal enxergarem.
func ChunkText(f Fact) string {
	if f.Date != "" {
		return "[Session date: " + strings.ReplaceAll(f.Date, "-", "/") + "] " + f.Text
	}
	return f.Text
}
