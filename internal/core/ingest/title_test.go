package ingest

import "testing"

func TestTitledContent(t *testing.T) {
	cases := []struct {
		title, content, want string
		changed              bool
	}{
		{"Reachyn prod em ada994f", "ESTADO VIGENTE.", "Reachyn prod em ada994f\n\nESTADO VIGENTE.", true},
		{"", "corpo", "corpo", false},
		{"Untitled", "corpo", "corpo", false},
		{"Plano X", "Plano X — detalhes", "Plano X — detalhes", false},
		{"Plano X", "## plano x\n\ndetalhes", "## plano x\n\ndetalhes", false},
	}
	for _, c := range cases {
		got, ok := TitledContent(c.title, c.content)
		if got != c.want || ok != c.changed {
			t.Errorf("TitledContent(%q,%q) = %q,%v; want %q,%v", c.title, c.content, got, ok, c.want, c.changed)
		}
	}
	// idempotente
	once, _ := TitledContent("T1", "corpo")
	if twice, ok := TitledContent("T1", once); ok || twice != once {
		t.Errorf("não idempotente: %q", twice)
	}
}

func TestWithTitleSoNoPrimeiro(t *testing.T) {
	t.Setenv("NEXUS_CHUNK_TITLE", "")
	ch := WithTitle("T", []Chunk{{Position: 0, Content: "a"}, {Position: 1, Content: "b"}})
	if ch[0].Content != "T\n\na" || ch[1].Content != "b" {
		t.Fatalf("got %+v", ch)
	}
	t.Setenv("NEXUS_CHUNK_TITLE", "off")
	ch = WithTitle("T", []Chunk{{Position: 0, Content: "a"}})
	if ch[0].Content != "a" {
		t.Fatalf("off não respeitado: %+v", ch)
	}
}

func TestTitleComCerquilhaIdempotente(t *testing.T) {
	once, ok := TitledContent("### [id 4620] GenPayload", "## Sintoma\n\nx")
	if !ok || once != "GenPayload\n\n## Sintoma\n\nx" {
		t.Fatalf("got %q", once)
	}
	if twice, ok := TitledContent("### [id 4620] GenPayload", once); ok || twice != once {
		t.Fatalf("duplicou: %q", twice)
	}
	if twice, ok := TitledContent("# Título", "Título\n\ncorpo"); ok || twice != "Título\n\ncorpo" {
		t.Fatalf("título com # duplicou: %q", twice)
	}
}

func TestCanonicalFirstChunk(t *testing.T) {
	cases := []struct{ title, content, want string }{
		{"### [id 4620] GenPayload", "### [id 4620] GenPayload\n\n### [id 4620] GenPayload\n\n## Sintoma", "GenPayload\n\n## Sintoma"},
		{"GenPayload", "### [id 4620] GenPayload\n\n## Sintoma", "GenPayload\n\n## Sintoma"},
		{"Título", "Título\n\nTítulo\n\ncorpo", "Título\n\ncorpo"},
		{"Título", "Título\n\ncorpo", "Título\n\ncorpo"},
		{"Título", "corpo", "Título\n\ncorpo"},
		{"", "corpo", "corpo"},
	}
	for _, c := range cases {
		if got := CanonicalFirstChunk(c.title, c.content); got != c.want {
			t.Errorf("CanonicalFirstChunk(%q,%q) = %q, want %q", c.title, c.content, got, c.want)
		}
	}
}
