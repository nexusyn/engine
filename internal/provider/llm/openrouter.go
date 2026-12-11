package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"golang.org/x/time/rate"

	"github.com/nexusyn/engine/internal/config"
)

// OpenRouterProvider fala com o OpenRouter (openrouter.ai) via a API
// OpenAI-compatible em https://openrouter.ai/api/v1/chat/completions.
//
// Gateway pra centenas de modelos (Gemini, Claude, GPT, etc.) com UMA key —
// útil quando o billing direto do vendor cai (ex: Google sem faturamento →
// usar google/gemini-3.5-flash via OpenRouter). Reusa os tipos oai* (formato
// idêntico ao OllamaTurbo). Config via OPENROUTER_* (API_KEY/MODEL/BASE_URL).
type OpenRouterProvider struct {
	apiKey  string
	model   string
	baseURL string
	client  *http.Client
	limiter *rate.Limiter

	// effort = reasoning.effort quando o prompt não pede thinking ("" = não manda).
	// Sem isso, modelos que raciocinam (MiniMax M3.1, DeepSeek, Gemini) gastam
	// TODO o max_tokens em raciocínio e devolvem content vazio (finish=length).
	effort string
	// order fixa o provedor por trás do OpenRouter (ex.: "minimax"): cada um
	// trata reasoning.effort de um jeito; o próprio MiniMax é o único que respeita.
	order []string
}

// openRouterRequest = request OpenAI-compat + os campos próprios do OpenRouter.
type openRouterRequest struct {
	oaiRequest
	Reasoning *openRouterReasoning `json:"reasoning,omitempty"`
	Provider  *openRouterRouting   `json:"provider,omitempty"`
}

type openRouterReasoning struct {
	Effort string `json:"effort"`
}

type openRouterRouting struct {
	Order          []string `json:"order"`
	AllowFallbacks bool     `json:"allow_fallbacks"`
}

// openRouterEffort lê OPENROUTER_REASONING_EFFORT: vazio = "low"; "off" = não
// manda o campo (ex.: Claude, onde mandar effort LIGA o extended thinking).
func openRouterEffort() string {
	switch v := strings.TrimSpace(os.Getenv("OPENROUTER_REASONING_EFFORT")); v {
	case "":
		return "low"
	case "off", "none":
		return ""
	default:
		return v
	}
}

func openRouterOrder() []string {
	var out []string
	for _, p := range strings.Split(os.Getenv("OPENROUTER_PROVIDER_ORDER"), ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func NewOpenRouter(cfg config.ProviderConfig) *OpenRouterProvider {
	model := cfg.Model
	if model == "" {
		model = "google/gemini-3.5-flash"
	}
	baseURL := cfg.BaseURL
	if baseURL == "" {
		baseURL = "https://openrouter.ai/api"
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	return &OpenRouterProvider{
		apiKey:  cfg.APIKey,
		model:   model,
		baseURL: baseURL,
		client:  &http.Client{Timeout: timeout},
		limiter: newLimiter(cfg.RateLimitRPS),
		effort:  openRouterEffort(),
		order:   openRouterOrder(),
	}
}

func (p *OpenRouterProvider) Name() string  { return "openrouter" }
func (p *OpenRouterProvider) Model() string { return p.model }

// Complete envia chat completion ao OpenRouter (OpenAI-compatible).
func (p *OpenRouterProvider) Complete(ctx context.Context, prompt Prompt) (Result, error) {
	start := time.Now()

	if p.apiKey == "" {
		return Result{}, errors.New("openrouter: API key não configurada")
	}
	if p.limiter != nil {
		if err := p.limiter.Wait(ctx); err != nil {
			return Result{}, fmt.Errorf("openrouter: rate limit: %w", err)
		}
	}

	messages := make([]oaiMessage, 0, 2)
	if prompt.System != "" {
		messages = append(messages, oaiMessage{Role: "system", Content: prompt.System})
	}
	messages = append(messages, oaiMessage{Role: "user", Content: prompt.User})

	body := openRouterRequest{oaiRequest: oaiRequest{
		Model:       p.model,
		Messages:    messages,
		MaxTokens:   prompt.MaxTokens,
		Temperature: prompt.Temperature,
	}}
	if prompt.ThinkingBudget > 0 && p.effort != "" {
		body.Reasoning = &openRouterReasoning{Effort: "medium"}
	} else if p.effort != "" {
		body.Reasoning = &openRouterReasoning{Effort: p.effort}
	}
	if len(p.order) > 0 {
		body.Provider = &openRouterRouting{Order: p.order, AllowFallbacks: true}
	}
	if prompt.JSONMode {
		body.ResponseFormat = &oaiResponseFormat{Type: "json_object"}
	}

	raw, err := json.Marshal(body)
	if err != nil {
		return Result{}, fmt.Errorf("openrouter: marshal: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/chat/completions", bytes.NewReader(raw))
	if err != nil {
		return Result{}, fmt.Errorf("openrouter: new req: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+p.apiKey)
	// Headers opcionais de atribuição do OpenRouter (não obrigatórios).
	req.Header.Set("X-Title", "nexusyn")

	resp, err := p.client.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("openrouter: http: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		var errBody oaiErrorBody
		_ = json.Unmarshal(b, &errBody)
		msg := errBody.Error.Message
		if msg == "" {
			msg = string(b)
			if len(msg) > 300 {
				msg = msg[:300]
			}
		}
		return Result{}, &HTTPError{Status: resp.StatusCode, Body: msg, Provider: "openrouter"}
	}

	var tr oaiResponse
	if err := json.NewDecoder(resp.Body).Decode(&tr); err != nil {
		return Result{}, fmt.Errorf("openrouter: decode: %w", err)
	}
	if len(tr.Choices) == 0 {
		return Result{}, errors.New("openrouter: resposta vazia (no choices)")
	}

	content := stripThinking(tr.Choices[0].Message.Content)
	if strings.TrimSpace(content) == "" {
		// Resposta vazia NUNCA vai para o cliente: vira erro retryable (502) e o
		// router tenta o próximo provider. Caso típico: finish_reason=length com
		// todo o orçamento gasto em raciocínio.
		return Result{}, &HTTPError{Status: http.StatusBadGateway, Provider: "openrouter",
			Body: "resposta vazia (finish_reason=" + tr.Choices[0].FinishReason + ")"}
	}

	return Result{
		Content:   content,
		Provider:  p.Name(),
		Model:     p.model,
		TokensIn:  tr.Usage.PromptTokens,
		TokensOut: tr.Usage.CompletionTokens,
		LatencyMs: int(time.Since(start).Milliseconds()),
	}, nil
}
