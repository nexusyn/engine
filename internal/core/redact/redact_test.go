package redact

import (
	"strings"
	"testing"
)

func TestRedact_MascaraSegredos(t *testing.T) {
	cases := []struct {
		name string
		in   string
	}{
		{"openai", "minha chave é sk-proj-ABCDEFGHIJKLMNOPQRSTUVWX1234567890 ok"},
		{"stripe", "use sk_live_abcdef1234567890ABCDEF agora"},
		{"github", "token ghp_ABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"},
		{"aws", "id AKIAIOSFODNN7EXAMPLE fim"},
		{"google", "key AIzaSyA1234567890abcdefABCDEF_ghijklmnop"},
		{"jwt", "bearer eyJhbGciOiJIUzI1Ni1.eyJzdWIiOiIxMjM0NTY.SflKxwRJSMeKKF2QT4"},
		{"pem", "-----BEGIN RSA PRIVATE KEY-----"},
		{"anthropic", "ANTHROPIC_API_KEY=sk-ant-api03-ABCDEFGHIJKLMNOPQRSTUVWXYZ012345"},
		{"gitlab", "git clone com glpat-ABCDEFGHIJKLMNOPQRST12"},
		{"huggingface", "HF_TOKEN=hf_ABCDEFGHIJKLMNOPQRSTUVWXYZ01234567"},
		{"1password", "OP_SERVICE_ACCOUNT_TOKEN=ops_eyJzaWduSW5BZGRyZXNzIjoibXkuMXBhc3N3b3JkLmNvbSJ9xyz"},
		{"nexusyn", "token 42|" + strings.Repeat("a1b2c3d4", 8) + " na config"},
		{"bearer", "curl -H 'Authorization: Bearer 3f9a8b7c6d5e4f3a2b1c0d9e8f7a6b5c'"},
		{"url-senha", "DATABASE_URL=postgres://app:Sup3rS3nh4@db:5432/app"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, n := Redact(c.in)
			if n == 0 {
				t.Fatalf("%s: nada mascarado em %q", c.name, c.in)
			}
			if !strings.Contains(out, Mask) {
				t.Errorf("%s: saída sem máscara: %q", c.name, out)
			}
		})
	}
}

func TestRedact_NaoMutilaProsaLegitima(t *testing.T) {
	// Conservador: texto normal não pode ser tocado (dados > código).
	for _, s := range []string{
		"A reunião foi ótima e decidimos usar o plano Pro.",
		"O preço subiu para 37 dólares em março de 2026.",
		"sk é o início de muitas palavras como skate e skill.",
	} {
		out, n := Redact(s)
		if n != 0 || out != s {
			t.Errorf("prosa legítima alterada: %q -> %q (n=%d)", s, out, n)
		}
	}
}

// Bearer e senha em endereço: só o SEGREDO some; o contexto (esquema, usuário, host, a palavra
// Bearer) continua legível — a memória ainda diz o que era aquilo.
func TestRedact_MantemOContexto(t *testing.T) {
	for in, want := range map[string]string{
		"DATABASE_URL=postgres://app:Sup3rS3nh4@db:5432/app":     "DATABASE_URL=postgres://app:" + Mask + "@db:5432/app",
		"redis://:s3nh4forte@cache:6379":                         "redis://:" + Mask + "@cache:6379",
		"Authorization: Bearer 3f9a8b7c6d5e4f3a2b1c0d9e8f7a6b5c": "Authorization: Bearer " + Mask,
	} {
		out, n := Redact(in)
		if out != want || n != 1 {
			t.Errorf("%q -> %q (n=%d), queria %q", in, out, n, want)
		}
	}
}

// Rodar de novo sobre o texto já mascarado não muda nada (a ingestão pode reprocessar).
func TestRedact_Idempotente(t *testing.T) {
	in := "postgres://app:Sup3rS3nh4@db e Bearer 3f9a8b7c6d5e4f3a2b1c0d9e8f7a6b5c e 42|" + strings.Repeat("ab", 32)
	uma, _ := Redact(in)
	duas, n := Redact(uma)
	if duas != uma || n != 0 {
		t.Errorf("segunda passada mudou o texto (n=%d): %q -> %q", n, uma, duas)
	}
}

// Endereços e textos comuns de memória técnica NÃO são segredo.
func TestRedact_NaoMascaraTextoTecnicoComum(t *testing.T) {
	for _, s := range []string{
		"acesse https://app.nexusyn.ai/dashboard para ver",
		"o host é http://localhost:8080/v1/health",
		"git@github.com:nexusyn/nexusyn.git",
		"mande e-mail para suporte@exemplo.com.br",
		"o bearer token fica no header",
		"versão 1.2|3 e hash abc123",
		"use ssh://git@host/repo",
	} {
		out, n := Redact(s)
		if n != 0 || out != s {
			t.Errorf("texto comum alterado: %q -> %q (n=%d)", s, out, n)
		}
	}
}
