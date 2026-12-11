package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/nexusyn/engine/internal/config"
)

// MiniMaxProvider chama api.minimax.io/v1/text/chatcompletion_v2.
//
// Diferenças de outros providers:
//   - Schema OpenAI-compatible (messages array com role+content)
//   - System prompt vai como primeira mensagem com role="system"
//   - Auth via Bearer token (igual OpenAI)
//   - Default model `MiniMax-M3.1-Flash`
type MiniMaxProvider struct {
	apiKey string
	model  string
	// fallbackModel é o modelo reserva (default MiniMax-M4): assume quando o
	// model principal falha com erro transitório ou some do catálogo. Vazio = sem reserva.
	fallbackModel string
	baseURL       string
	timeout       time.Duration
	client        *http.Client
	limiter       *rate.Limiter
}

func NewMiniMax(cfg config.ProviderConfig) *MiniMaxProvider {
	// Normaliza espaço em branco (ex: "MiniMax-M3.1 Flash" → "MiniMax-M3.1-Flash",
	// já que a API /v1/text/chatcompletion_v2 exige hífen e rejeita espaço com 2013).
	model := strings.ReplaceAll(strings.TrimSpace(cfg.Model), " ", "-")
	if model == "" {
		model = "MiniMax-M3.1-Flash"
	}
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = "https://api.minimax.io"
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	fallback := strings.ReplaceAll(strings.TrimSpace(cfg.FallbackModel), " ", "-")
	switch {
	case fallback == "":
		fallback = DefaultMiniMaxFallbackModel
	case strings.EqualFold(fallback, "off"), strings.EqualFold(fallback, "none"):
		fallback = ""
	}
	if strings.EqualFold(fallback, model) {
		fallback = ""
	}
	return &MiniMaxProvider{
		apiKey:        cfg.APIKey,
		model:         model,
		fallbackModel: fallback,
		baseURL:       baseURL,
		timeout:       timeout,
		client:        &http.Client{Timeout: timeout},
		limiter:       newLimiter(cfg.RateLimitRPS),
	}
}

func (m *MiniMaxProvider) Name() string  { return "minimax" }
func (m *MiniMaxProvider) Model() string { return m.model }

type minimaxMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type minimaxRequest struct {
	Model           string           `json:"model"`
	Messages        []minimaxMessage `json:"messages"`
	MaxTokens       int              `json:"max_tokens,omitempty"`
	Temperature     float64          `json:"temperature,omitempty"`
	Stream          bool             `json:"stream,omitempty"`
	ReasoningEffort string           `json:"reasoning_effort,omitempty"`
}

// minimaxReasoningAndTokens traduz Prompt.ThinkingBudget para reasoning_effort
// e garante folga em max_tokens. MiniMax M3.1 exige adaptive thinking (rejeita
// reasoning_effort="none" com erro 2013) e, sem reasoning_effort="low", pode
// consumir todos os 8192 max_tokens em reasoning_content em prompts longos
// (como extract_entities), deixando content vazio.
func minimaxReasoningAndTokens(prompt Prompt) (string, int) {
	maxOut := prompt.MaxTokens
	if prompt.ThinkingBudget > 0 {
		if maxOut > 0 && maxOut < prompt.ThinkingBudget+2048 {
			maxOut = prompt.ThinkingBudget + 2048
		}
		return "medium", maxOut
	}
	return "low", maxOut
}

type minimaxResponse struct {
	Choices []struct {
		Message minimaxMessage `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
		TotalTokens      int `json:"total_tokens"`
	} `json:"usage"`
	BaseResp struct {
		StatusCode int    `json:"status_code"`
		StatusMsg  string `json:"status_msg"`
	} `json:"base_resp"`
}

// DefaultMiniMaxFallbackModel é a reserva padrão do MiniMax (M4, lançado 2026-12-03).
const DefaultMiniMaxFallbackModel = "MiniMax-M4"

// minimaxShouldFallback diz se vale repetir a chamada no modelo reserva:
// erro transitório (429/408/5xx/rede/timeout, igual ao Router) OU o modelo
// principal saiu do catálogo ("unknown model", que a API devolve como 400 /
// app err 2013 e o Router trataria como não-retryable).
func minimaxShouldFallback(err error) bool {
	if err == nil {
		return false
	}
	if isRetryable(err) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unknown model") || strings.Contains(msg, "model not found") ||
		strings.Contains(msg, "model does not exist") || strings.Contains(msg, "invalid model")
}

// Complete chama o modelo principal; se ele falhar por indisponibilidade ou
// descontinuação, repete uma vez no modelo reserva (MINIMAX_FALLBACK_MODEL).
func (m *MiniMaxProvider) Complete(ctx context.Context, prompt Prompt) (Result, error) {
	res, err := m.completeWith(ctx, prompt, m.model)
	if err == nil || m.fallbackModel == "" || !minimaxShouldFallback(err) || ctx.Err() != nil {
		return res, err
	}
	slog.Warn("minimax: modelo principal falhou, usando reserva",
		"model", m.model, "fallback", m.fallbackModel, "err", err)
	res2, err2 := m.completeWith(ctx, prompt, m.fallbackModel)
	if err2 != nil {
		return Result{}, err2
	}
	return res2, nil
}

func (m *MiniMaxProvider) completeWith(ctx context.Context, prompt Prompt, model string) (Result, error) {
	if m.apiKey == "" {
		return Result{}, errors.New("minimax: API key não configurada")
	}
	if err := waitLimiter(ctx, m.limiter); err != nil {
		return Result{}, fmt.Errorf("minimax: rate limit: %w", err)
	}
	start := time.Now()

	messages := make([]minimaxMessage, 0, 2)
	if prompt.System != "" {
		messages = append(messages, minimaxMessage{Role: "system", Content: prompt.System})
	}
	messages = append(messages, minimaxMessage{Role: "user", Content: prompt.User})

	effort, maxOut := minimaxReasoningAndTokens(prompt)
	body := minimaxRequest{
		Model:           model,
		Messages:        messages,
		MaxTokens:       maxOut,
		Temperature:     prompt.Temperature,
		ReasoningEffort: effort,
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return Result{}, fmt.Errorf("minimax: marshal: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.baseURL+"/v1/text/chatcompletion_v2", bytes.NewReader(raw))
	if err != nil {
		return Result{}, fmt.Errorf("minimax: new req: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+m.apiKey)

	resp, err := m.client.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("minimax: http: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		msg := string(b)
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return Result{}, &HTTPError{Status: resp.StatusCode, Body: msg, Provider: "minimax"}
	}

	var mr minimaxResponse
	if err := json.NewDecoder(resp.Body).Decode(&mr); err != nil {
		return Result{}, fmt.Errorf("minimax: decode: %w", err)
	}

	// MiniMax sinaliza erro de aplicação via base_resp mesmo com HTTP 200.
	// Erros server-side/transitórios (1000 unknown/"520", 1002 rate-limited, 1027,
	// 1039/1042 rate, etc.) viram *HTTPError 5xx → o Router cai pro fallback
	// (ollama-turbo). Request-bugs (auth, saldo, params inválidos) ficam
	// não-retryable: trocar de provider não resolve.
	if err := minimaxAppErr(mr.BaseResp.StatusCode, mr.BaseResp.StatusMsg); err != nil {
		return Result{}, err
	}

	if len(mr.Choices) == 0 {
		return Result{}, errors.New("minimax: resposta vazia (no choices)")
	}

	return Result{
		Content:   stripThinking(mr.Choices[0].Message.Content),
		Provider:  m.Name(),
		Model:     model,
		TokensIn:  mr.Usage.PromptTokens,
		TokensOut: mr.Usage.CompletionTokens,
		LatencyMs: int(time.Since(start).Milliseconds()),
	}, nil
}

// minimaxAppErr traduz o base_resp do MiniMax (erro de aplicação com HTTP 200).
// Erros server-side/transitórios (1000 unknown/"520", 1002 rate-limited, 1027,
// 1039/1042 rate, etc.) viram *HTTPError 5xx → fallback. Request-bugs (auth,
// saldo, params inválidos) ficam não-retryable: trocar de provider não resolve
// (exceto "unknown model", tratado por minimaxShouldFallback → modelo reserva).
func minimaxAppErr(code int, msg string) error {
	if code == 0 || code == 200 {
		return nil
	}
	switch code {
	case 1004, 1008, 2013, 2049: // auth / saldo / params inválidos / key inválida
		return fmt.Errorf("minimax: app err %d: %s", code, msg)
	default:
		return &HTTPError{
			Status:   http.StatusBadGateway,
			Body:     fmt.Sprintf("app err %d: %s", code, msg),
			Provider: "minimax",
		}
	}
}

// stripThinking remove blocos <think>...</think> que modelos reasoning
// (MiniMax M3.1 / M2.7, DeepSeek R1, etc.) emitem antes da resposta final.
// Esses blocos são chain-of-thought interno — não devem entrar na resposta
// ao usuário/judge. Caso o bloco esteja inacabado (LLM truncou no meio do
// raciocínio), descarta apenas o que veio depois do <think> SEM remover
// nada — o restante já é a resposta válida.
func stripThinking(s string) string {
	for {
		i := strings.Index(s, "<think>")
		if i < 0 {
			break
		}
		j := strings.Index(s[i:], "</think>")
		if j < 0 {
			// Bloco aberto sem fechamento — drop tudo depois do <think>
			s = strings.TrimSpace(s[:i])
			break
		}
		s = s[:i] + s[i+j+len("</think>"):]
	}
	return strings.TrimSpace(s)
}
