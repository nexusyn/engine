// Package redact mascara segredos de ALTA CONFIANÇA no conteúdo ingerido, antes de
// persistir/chunkar/embeddar — pra que credenciais não virem chunk recuperável em
// texto claro (mitiga exfiltração via retrieval).
//
// Conservador de propósito: só formatos estruturados e inequívocos de credencial.
// Dados > código — não mutilamos prosa legítima com heurísticas frouxas tipo
// "password: <qualquer coisa>".
package redact

import "regexp"

// Mask substitui o segredo detectado.
const Mask = "«REDACTED-SECRET»"

// regra — um formato de segredo. `troca` vazio = o trecho inteiro vira Mask; senão é o modelo
// de substituição (com ${1}, ${2}) que mascara SÓ o segredo e mantém o contexto legível
// ("Bearer «REDACTED-SECRET»", "postgres://app:«REDACTED-SECRET»@db") — a memória continua
// dizendo o que era aquilo, sem o valor.
type regra struct {
	re    *regexp.Regexp
	troca string
}

// A ORDEM importa: formatos específicos antes dos genéricos (o token do 1Password tem um JWT
// dentro; o JWT de um "Bearer eyJ…" sai pelo padrão de JWT e o Bearer não casa de novo na
// máscara, porque « não está na classe de caracteres).
var patterns = []regra{
	{re: regexp.MustCompile(`sk-[A-Za-z0-9_\-]{20,}`)},                                              // OpenAI (inclui sk-proj-) e Anthropic (sk-ant-)
	{re: regexp.MustCompile(`\b(?:sk|pk|rk)_(?:live|test)_[A-Za-z0-9]{16,}\b`)},                     // Stripe
	{re: regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{20,}\b`)},                                      // GitHub tokens
	{re: regexp.MustCompile(`\bglpat-[A-Za-z0-9_\-]{20,}\b`)},                                       // GitLab personal access token
	{re: regexp.MustCompile(`\bhf_[A-Za-z0-9]{30,}\b`)},                                             // Hugging Face
	{re: regexp.MustCompile(`\bops_[A-Za-z0-9_\-]{40,}`)},                                           // 1Password service account
	{re: regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9-]{10,}\b`)},                                    // Slack
	{re: regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},                                                // AWS access key id
	{re: regexp.MustCompile(`\bAIza[0-9A-Za-z_\-]{30,}\b`)},                                         // Google API key
	{re: regexp.MustCompile(`\beyJ[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{6,}\b`)}, // JWT
	{re: regexp.MustCompile(`-----BEGIN (?:[A-Z ]+ )?PRIVATE KEY-----`)},                            // chave privada PEM
	// Token de API do PRÓPRIO Nexusyn ("{id}|{64 hex}", ver auth/token.go): o caso mais provável
	// de um agente colar na memória — e o que abre a memória inteira da org.
	{re: regexp.MustCompile(`\b\d{1,12}\|[a-f0-9]{64}\b`)},
	// Cabeçalho Authorization com Bearer: mascara o valor, mantém a palavra.
	{re: regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9._~+/\-]{16,}=*`), troca: "${1}" + Mask},
	// Senha dentro de endereço (postgres://app:SENHA@host, redis://:SENHA@host, https://u:p@…):
	// mascara só a senha, mantém esquema, usuário e host.
	{re: regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.\-]*://[^\s:/@]*:)[^\s@/«]+(@)`), troca: "${1}" + Mask + "${2}"},
}

// Redact mascara segredos de alta confiança. Retorna o texto tratado e quantos
// trechos foram mascarados (0 = nada mudou).
func Redact(s string) (string, int) {
	n := 0
	for _, r := range patterns {
		s = r.re.ReplaceAllStringFunc(s, func(m string) string {
			n++
			if r.troca == "" {
				return Mask
			}
			return r.re.ReplaceAllString(m, r.troca)
		})
	}
	return s, n
}
