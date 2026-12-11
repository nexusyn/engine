package facts

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/nexusyn/engine/internal/provider/llm"
)

func TestParse(t *testing.T) {
	raw := "```json\n{\"facts\":[" +
		"{\"text\":\"The user's first sprint ends on March 29.\",\"date\":\"2024-03-15\"}," +
		"{\"text\":\"  The user's   first sprint ends on March 29. \"}," + // duplicata (espaços/case)
		"{\"text\":\"\"}," + // vazio
		"{\"text\":\"The user prefers minimal dependencies.\",\"date\":\"março\"}" + // data inválida
		"]}\n```"
	got, err := Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("esperava 2 fatos, veio %d: %+v", len(got), got)
	}
	if got[0].Date != "2024-03-15" || got[1].Date != "" {
		t.Fatalf("datas: %+v", got)
	}
	if ChunkText(got[0]) != "[Session date: 2024/03/15] The user's first sprint ends on March 29." {
		t.Fatalf("chunk: %q", ChunkText(got[0]))
	}
	if ChunkText(got[1]) != "The user prefers minimal dependencies." {
		t.Fatalf("chunk sem data: %q", ChunkText(got[1]))
	}
}

func TestParseLimitsAndGarbage(t *testing.T) {
	var b strings.Builder
	b.WriteString(`texto antes {"facts":[`)
	for i := 0; i < MaxFacts+10; i++ {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`{"text":"fact number ` + strings.Repeat("x", i) + `"}`)
	}
	b.WriteString(`]} texto depois`)
	got, err := Parse(b.String())
	if err != nil || len(got) != MaxFacts {
		t.Fatalf("len=%d err=%v", len(got), err)
	}
	if _, err := Parse("sem json nenhum"); err == nil {
		t.Fatal("esperava erro em saída sem JSON")
	}
}

type fakeLLM struct{ got llm.Prompt }

func (f *fakeLLM) Complete(_ context.Context, p llm.Prompt) (llm.Result, error) {
	f.got = p
	return llm.Result{Content: `{"facts":[{"text":"The user lives in Lisbon."}]}`}, nil
}
func (f *fakeLLM) Name() string  { return "fake" }
func (f *fakeLLM) Model() string { return "fake" }

func TestExtractSendsObservedDateAndJSONMode(t *testing.T) {
	f := &fakeLLM{}
	got, err := Extract(context.Background(), f, "user: I live in Lisbon", time.Date(2024, 3, 15, 0, 0, 0, 0, time.UTC))
	if err != nil || len(got) != 1 {
		t.Fatalf("%v %+v", err, got)
	}
	if !f.got.JSONMode || f.got.Temperature != 0 || !strings.HasPrefix(f.got.User, "[Observed: 2024-03-15]") {
		t.Fatalf("prompt: %+v", f.got)
	}
}
