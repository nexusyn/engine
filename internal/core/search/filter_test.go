package search

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestParseMetaFilter_Valid(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		wantSQL string
		nArgs   int
	}{
		{"vazio", `{}`, "", 0},
		{"null", `null`, "", 0},
		{"eq atalho", `{"topic":"work"}`,
			"(p.metadata #> $1::text[]) = $2::jsonb", 2},
		{"faixa", `{"priority":{"gte":7}}`,
			"(jsonb_typeof((p.metadata #> $1::text[])) = jsonb_typeof($2::jsonb) AND (p.metadata #> $1::text[]) >= $2::jsonb)", 2},
		{"in", `{"tag":{"in":["a","b"]}}`,
			"$2::jsonb @> jsonb_build_array((p.metadata #> $1::text[]))", 2},
		{"exists", `{"tag":{"exists":false}}`,
			"(p.metadata #> $1::text[]) IS NULL", 1},
		{"dois campos = AND em ordem", `{"b":1,"a":2}`,
			"((p.metadata #> $1::text[]) = $2::jsonb AND (p.metadata #> $3::text[]) = $4::jsonb)", 4},
		{"or aninhado", `{"or":[{"a":1},{"b":{"ne":2}}]}`,
			"((p.metadata #> $1::text[]) = $2::jsonb OR (p.metadata #> $3::text[]) IS DISTINCT FROM $4::jsonb)", 4},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, err := ParseMetaFilter(json.RawMessage(tc.in))
			if err != nil {
				t.Fatalf("erro inesperado: %v", err)
			}
			if tc.wantSQL == "" {
				if f != nil {
					t.Fatalf("esperava nil, veio %+v", f)
				}
				return
			}
			sql, args := f.sql(nil)
			if sql != tc.wantSQL {
				t.Fatalf("sql:\n got %s\nwant %s", sql, tc.wantSQL)
			}
			if len(args) != tc.nArgs {
				t.Fatalf("args: got %d want %d", len(args), tc.nArgs)
			}
		})
	}
}

func TestParseMetaFilter_PathSplitsOnDot(t *testing.T) {
	f, err := ParseMetaFilter(json.RawMessage(`{"source.app":"slack"}`))
	if err != nil {
		t.Fatal(err)
	}
	_, args := f.sql(nil)
	path, ok := args[0].([]string)
	if !ok || len(path) != 2 || path[0] != "source" || path[1] != "app" {
		t.Fatalf("path: %#v", args[0])
	}
}

func TestParseMetaFilter_Invalid(t *testing.T) {
	deep := `{"a":1}`
	for i := 0; i < maxMetaFilterDepth; i++ {
		deep = `{"and":[` + deep + `]}`
	}
	many := make([]string, 0, maxMetaFilterConditions+1)
	for i := 0; i <= maxMetaFilterConditions; i++ {
		many = append(many, `{"k":1}`)
	}
	cases := map[string]string{
		"não é objeto":           `[1,2]`,
		"chave com aspas":        `{"a'; DROP TABLE pages; --":1}`,
		"chave com espaço":       `{"a b":1}`,
		"operador desconhecido":  `{"a":{"regex":".*"}}`,
		"valor objeto":           `{"a":{"x":{"y":1}}}`,
		"in vazio":               `{"a":{"in":[]}}`,
		"in com objeto":          `{"a":{"in":[{"x":1}]}}`,
		"faixa com bool":         `{"a":{"gt":true}}`,
		"exists sem bool":        `{"a":{"exists":"sim"}}`,
		"and vazio":              `{"and":[]}`,
		"profundidade":           deep,
		"condições demais":       `{"and":[` + strings.Join(many, ",") + `]}`,
		"objeto de filtro vazio": `{"or":[{}]}`,
	}
	for name, in := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := ParseMetaFilter(json.RawMessage(in))
			if !errors.Is(err, ErrInvalidFilter) {
				t.Fatalf("esperava ErrInvalidFilter, veio %v", err)
			}
		})
	}
}

func TestPageFilter_AppendSQL(t *testing.T) {
	f := PageFilter{Domain: "memory", Project: "nexusyn", UserID: "alice"}
	sql, args := f.appendSQL("WHERE TRUE", []any{"q"})
	want := "WHERE TRUE AND p.domain = $2 AND (p.project = $3 OR p.project IS NULL) AND (p.user_id = $4 OR p.user_id IS NULL)"
	if sql != want {
		t.Fatalf("got  %s\nwant %s", sql, want)
	}
	if len(args) != 4 || args[3] != "alice" {
		t.Fatalf("args: %#v", args)
	}
	// Filtro vazio não altera nada (busca idêntica à anterior).
	sql, args = PageFilter{}.appendSQL("X", []any{1})
	if sql != "X" || len(args) != 1 {
		t.Fatalf("filtro vazio alterou a query: %s %v", sql, args)
	}
}
