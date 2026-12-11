package search

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// PageFilter é o filtro de página aplicado de forma IDÊNTICA em todos os canais da
// busca (vector, FTS, entity-match, data, graph-expansion). Centralizar aqui evita o
// bug clássico de um canal esquecido: um filtro de escopo que vale em 4 de 5 canais
// vaza memória pelo quinto.
//
// Todos os valores vão como parâmetro ($N). Nada de input do cliente é interpolado
// no SQL — só fragmentos literais deste arquivo.
type PageFilter struct {
	Domain   string      // "" = todos
	Project  string      // "" = todos; filtrado traz o projeto + globais (project IS NULL)
	UserID   string      // "" = todos; filtrado traz o usuário + as da org (user_id IS NULL)
	Metadata *MetaFilter // nil = sem filtro de metadata
	// ExcludeFacts esconde os chunks de fato atômico (metadata kind=fact) — A/B
	// da Trilha 2.1 sobre os MESMOS dados (NEXUS_FACT_CHANNEL=off).
	ExcludeFacts bool
}

// appendSQL acrescenta as condições do filtro (prefixadas com " AND ") sobre o alias
// `p` (pages) e devolve o SQL e os args atualizados. Os placeholders seguem len(args),
// então o caller pode continuar acrescentando parâmetros depois.
func (f PageFilter) appendSQL(sql string, args []any) (string, []any) {
	if f.Domain != "" {
		args = append(args, f.Domain)
		sql += fmt.Sprintf(" AND p.domain = $%d", len(args))
	}
	if f.Project != "" {
		args = append(args, f.Project)
		sql += fmt.Sprintf(" AND (p.project = $%d OR p.project IS NULL)", len(args))
	}
	if f.UserID != "" {
		args = append(args, f.UserID)
		sql += fmt.Sprintf(" AND (p.user_id = $%d OR p.user_id IS NULL)", len(args))
	}
	if f.Metadata != nil {
		var frag string
		frag, args = f.Metadata.sql(args)
		sql += " AND " + frag
	}
	if f.ExcludeFacts {
		sql += " AND c.metadata->>'kind' IS DISTINCT FROM 'fact'"
	}
	return sql, args
}

// ─── Filtros de metadata ────────────────────────────────────────────────────

// Limites anti-abuso do filtro de metadata (consulta cara / payload gigante).
const (
	maxMetaFilterDepth      = 4
	maxMetaFilterConditions = 20
	maxMetaFilterInValues   = 100
)

// metaKeyRe é a allowlist do nome de campo. Ponto separa níveis ("a.b" = metadata→a→b).
var metaKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}(\.[A-Za-z0-9_-]{1,64}){0,3}$`)

// ErrInvalidFilter indica filtro mal formado (vira 400 na borda).
var ErrInvalidFilter = errors.New("filtro inválido")

// MetaFilter é um nó da árvore de filtros: ou um grupo (and/or de filhos) ou uma
// condição sobre um campo.
type MetaFilter struct {
	Op       string        // "and" | "or" | operador de campo (eq, ne, in, nin, gt, gte, lt, lte, exists)
	Children []*MetaFilter // só em and/or
	Path     []string      // só em condição de campo
	Value    []byte        // JSON do valor (condição de campo)
}

var fieldOps = map[string]bool{
	"eq": true, "ne": true, "in": true, "nin": true,
	"gt": true, "gte": true, "lt": true, "lte": true, "exists": true,
}

// ParseMetaFilter valida e converte o JSON do cliente na árvore de filtros.
//
// Gramática:
//
//	filtro    := { "and": [filtro, ...] } | { "or": [filtro, ...] } | { campo: cond, ... }
//	cond      := valor-escalar                       (atalho de eq)
//	           | { operador: valor, ... }            (vários operadores = AND)
//	operador  := eq | ne | in | nin | gt | gte | lt | lte | exists
//
// Vários campos no mesmo objeto = AND. Retorna (nil, nil) para entrada vazia.
func ParseMetaFilter(raw json.RawMessage) (*MetaFilter, error) {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" || s == "{}" {
		return nil, nil
	}
	count := 0
	f, err := parseNode(raw, 1, &count)
	if err != nil {
		return nil, err
	}
	return f, nil
}

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidFilter, fmt.Sprintf(format, a...))
}

func parseNode(raw json.RawMessage, depth int, count *int) (*MetaFilter, error) {
	if depth > maxMetaFilterDepth {
		return nil, invalid("profundidade máxima é %d", maxMetaFilterDepth)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, invalid("cada filtro deve ser um objeto JSON")
	}
	if len(obj) == 0 {
		return nil, invalid("objeto de filtro vazio")
	}

	var parts []*MetaFilter
	for _, key := range sortedKeys(obj) {
		val := obj[key]
		lk := strings.ToLower(key)
		if lk == "and" || lk == "or" {
			var items []json.RawMessage
			if err := json.Unmarshal(val, &items); err != nil || len(items) == 0 {
				return nil, invalid("%q exige uma lista não vazia de filtros", key)
			}
			group := &MetaFilter{Op: lk}
			for _, it := range items {
				child, err := parseNode(it, depth+1, count)
				if err != nil {
					return nil, err
				}
				group.Children = append(group.Children, child)
			}
			parts = append(parts, group)
			continue
		}
		conds, err := parseField(key, val, count)
		if err != nil {
			return nil, err
		}
		parts = append(parts, conds...)
	}
	if len(parts) == 1 {
		return parts[0], nil
	}
	return &MetaFilter{Op: "and", Children: parts}, nil
}

func parseField(key string, val json.RawMessage, count *int) ([]*MetaFilter, error) {
	if !metaKeyRe.MatchString(key) {
		return nil, invalid("nome de campo %q inválido (use letras, números, _ e -, níveis separados por ponto)", key)
	}
	path := strings.Split(key, ".")

	// Objeto de operadores? Só se TODAS as chaves forem operadores conhecidos; senão
	// é um valor objeto comparado por igualdade — e isso não é suportado (escalares só).
	var ops map[string]json.RawMessage
	if err := json.Unmarshal(val, &ops); err == nil {
		if len(ops) == 0 {
			return nil, invalid("campo %q: objeto de operadores vazio", key)
		}
		var out []*MetaFilter
		for _, op := range sortedKeys(ops) {
			v := ops[op]
			lop := strings.ToLower(op)
			if !fieldOps[lop] {
				return nil, invalid("campo %q: operador %q desconhecido", key, op)
			}
			c, err := newCond(key, path, lop, v, count)
			if err != nil {
				return nil, err
			}
			out = append(out, c)
		}
		return out, nil
	}
	c, err := newCond(key, path, "eq", val, count)
	if err != nil {
		return nil, err
	}
	return []*MetaFilter{c}, nil
}

func newCond(key string, path []string, op string, v json.RawMessage, count *int) (*MetaFilter, error) {
	*count++
	if *count > maxMetaFilterConditions {
		return nil, invalid("máximo de %d condições por filtro", maxMetaFilterConditions)
	}
	var decoded any
	if err := json.Unmarshal(v, &decoded); err != nil {
		return nil, invalid("campo %q: valor inválido", key)
	}
	switch op {
	case "exists":
		if _, ok := decoded.(bool); !ok {
			return nil, invalid("campo %q: exists exige true ou false", key)
		}
	case "in", "nin":
		list, ok := decoded.([]any)
		if !ok || len(list) == 0 {
			return nil, invalid("campo %q: %s exige uma lista não vazia", key, op)
		}
		if len(list) > maxMetaFilterInValues {
			return nil, invalid("campo %q: %s aceita no máximo %d valores", key, op, maxMetaFilterInValues)
		}
		for _, item := range list {
			if !isScalar(item) {
				return nil, invalid("campo %q: %s aceita só valores escalares (texto, número, booleano)", key, op)
			}
		}
	case "gt", "gte", "lt", "lte":
		switch decoded.(type) {
		case float64, string:
		default:
			return nil, invalid("campo %q: %s exige número ou texto", key, op)
		}
	default: // eq, ne
		if !isScalar(decoded) {
			return nil, invalid("campo %q: %s aceita só valores escalares (texto, número, booleano)", key, op)
		}
	}
	return &MetaFilter{Op: op, Path: path, Value: []byte(v)}, nil
}

// sortedKeys devolve as chaves em ordem — SQL gerado determinístico (o Go itera
// mapas em ordem aleatória).
func sortedKeys(m map[string]json.RawMessage) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func isScalar(v any) bool {
	switch v.(type) {
	case string, float64, bool:
		return true
	}
	return false
}

// sql monta o fragmento parametrizado da árvore (sem o " AND " inicial).
func (m *MetaFilter) sql(args []any) (string, []any) {
	switch m.Op {
	case "and", "or":
		parts := make([]string, 0, len(m.Children))
		for _, c := range m.Children {
			var frag string
			frag, args = c.sql(args)
			parts = append(parts, frag)
		}
		return "(" + strings.Join(parts, " "+strings.ToUpper(m.Op)+" ") + ")", args
	}

	args = append(args, m.Path)
	field := fmt.Sprintf("(p.metadata #> $%d::text[])", len(args))

	if m.Op == "exists" {
		if string(m.Value) == "true" {
			return field + " IS NOT NULL", args
		}
		return field + " IS NULL", args
	}

	args = append(args, m.Value)
	val := fmt.Sprintf("$%d::jsonb", len(args))

	switch m.Op {
	case "eq":
		return fmt.Sprintf("%s = %s", field, val), args
	case "ne":
		return fmt.Sprintf("%s IS DISTINCT FROM %s", field, val), args
	case "in":
		return fmt.Sprintf("%s @> jsonb_build_array(%s)", val, field), args
	case "nin":
		return fmt.Sprintf("NOT COALESCE(%s @> jsonb_build_array(%s), false)", val, field), args
	}
	// Comparação de faixa: exige o mesmo tipo JSON dos dois lados, porque o jsonb
	// ordena tipos diferentes por tipo (texto < número) e daria resultado sem sentido.
	sqlOp := map[string]string{"gt": ">", "gte": ">=", "lt": "<", "lte": "<="}[m.Op]
	return fmt.Sprintf("(jsonb_typeof(%s) = jsonb_typeof(%s) AND %s %s %s)", field, val, field, sqlOp, val), args
}
