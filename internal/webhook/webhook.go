// Package webhook tem as peças da entrega de webhooks que não dependem de banco:
// eventos suportados, segredo, assinatura HMAC e o cliente HTTP anti-SSRF.
package webhook

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Eventos.
const (
	// EventIngestIndexed: a memória terminou de ser indexada e já é pesquisável.
	// O ingest é assíncrono; este evento avisa quando o add "pegou".
	EventIngestIndexed = "ingest.indexed"
	// EventPing: entrega de teste disparada pelo cliente (POST /v1/webhooks/{id}/ping).
	// Vai para o webhook alvo independente do evento assinado.
	EventPing = "webhook.ping"
	// EventAll: assina todos os eventos.
	EventAll = "*"
)

// SubscribableEvents são os valores aceitos no campo `event` de um webhook.
var SubscribableEvents = map[string]bool{EventAll: true, EventIngestIndexed: true}

// Cabeçalhos da entrega.
const (
	HeaderEvent     = "X-Nexusyn-Event"
	HeaderDelivery  = "X-Nexusyn-Delivery"
	HeaderTimestamp = "X-Nexusyn-Timestamp"
	HeaderSignature = "X-Nexusyn-Signature"
)

// SecretPrefix identifica o segredo de webhook (facilita detectar vazamento por scanner).
const SecretPrefix = "whsec_"

// NewSecret gera um segredo aleatório de 32 bytes.
func NewSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("webhook: gerar segredo: %w", err)
	}
	return SecretPrefix + hex.EncodeToString(b), nil
}

// NewDeliveryID gera o id estável de uma entrega (igual em todas as tentativas).
func NewDeliveryID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "dlv_" + hex.EncodeToString(b), nil
}

// Sign devolve o valor do cabeçalho X-Nexusyn-Signature: "sha256=" + hex(HMAC-SHA256(
// secret, "<timestamp>.<body>")). Assinar o timestamp junto impede replay com
// timestamp trocado.
func Sign(secret string, timestamp int64, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(strconv.FormatInt(timestamp, 10)))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// ErrInvalidSignature indica assinatura ausente, errada ou fora da janela de tempo.
var ErrInvalidSignature = errors.New("webhook: assinatura inválida")

// Verify confere a assinatura em tempo constante e rejeita timestamps fora da
// tolerância (anti-replay). É o que o cliente roda do lado dele; fica aqui para os
// testes e como referência dos SDKs.
func Verify(secret string, body []byte, timestampHeader, signatureHeader string, tolerance time.Duration, now time.Time) error {
	ts, err := strconv.ParseInt(strings.TrimSpace(timestampHeader), 10, 64)
	if err != nil {
		return ErrInvalidSignature
	}
	if d := now.Sub(time.Unix(ts, 0)); d > tolerance || d < -tolerance {
		return ErrInvalidSignature
	}
	want := Sign(secret, ts, body)
	if !hmac.Equal([]byte(want), []byte(strings.TrimSpace(signatureHeader))) {
		return ErrInvalidSignature
	}
	return nil
}
