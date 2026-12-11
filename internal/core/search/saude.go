package search

import (
	"sync"
	"time"
)

// Saúde do canal VETORIAL da busca. A busca híbrida não cai quando o embedding da
// query falha: segue com texto, entidades e datas. Isso é bom para o cliente e ruim
// para o operador, porque a perda de qualidade fica invisível. Este registro guarda
// as falhas para o /health e o monitor de provedores tirarem isso do silêncio.
// Só em memória (por processo): reinício zera, e o monitor compara janelas.
type SaudeVetor struct {
	Falhas      int64     `json:"failures"`
	UltimaFalha time.Time `json:"last_failure_at,omitempty"`
	UltimoErro  string    `json:"last_error,omitempty"`
}

var (
	saudeMu    sync.Mutex
	saudeVetor SaudeVetor
)

func registrarFalhaVetor(err error) {
	if err == nil {
		return
	}
	msg := err.Error()
	if len(msg) > 300 {
		msg = msg[:300]
	}
	saudeMu.Lock()
	saudeVetor.Falhas++
	saudeVetor.UltimaFalha = time.Now().UTC()
	saudeVetor.UltimoErro = msg
	saudeMu.Unlock()
}

// SaudeDoVetor devolve uma cópia do estado atual.
func SaudeDoVetor() SaudeVetor {
	saudeMu.Lock()
	defer saudeMu.Unlock()
	return saudeVetor
}

// VetorDegradado diz se houve falha do canal vetorial na janela informada.
func VetorDegradado(janela time.Duration) bool {
	s := SaudeDoVetor()
	return !s.UltimaFalha.IsZero() && time.Since(s.UltimaFalha) < janela
}
