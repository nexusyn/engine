package search

import (
	"errors"
	"strings"
	"testing"
	"time"
)

func TestSaudeVetor_RegistraFalhaEJanela(t *testing.T) {
	saudeMu.Lock()
	saudeVetor = SaudeVetor{}
	saudeMu.Unlock()

	registrarFalhaVetor(nil)
	if VetorDegradado(time.Minute) || SaudeDoVetor().Falhas != 0 {
		t.Fatal("erro nil não pode contar como falha")
	}

	registrarFalhaVetor(errors.New("jina: 429 " + strings.Repeat("x", 500)))
	s := SaudeDoVetor()
	if s.Falhas != 1 || len(s.UltimoErro) != 300 || s.UltimaFalha.IsZero() {
		t.Fatalf("falha mal registrada: %+v", s)
	}
	if !VetorDegradado(time.Minute) {
		t.Error("falha recente deveria deixar o vetor degradado")
	}

	saudeMu.Lock()
	saudeVetor.UltimaFalha = time.Now().Add(-2 * time.Hour)
	saudeMu.Unlock()
	if VetorDegradado(30 * time.Minute) {
		t.Error("falha antiga (fora da janela) não deveria degradar")
	}
}
