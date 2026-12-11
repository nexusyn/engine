package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/nexusyn/engine/internal/config"
)

// CLIBridgeProvider manda o texto para uma ponte de CLIs que roda no host
// (endpoint POST /v1/text). A ponte executa uma CLI de IA logada
// por assinatura (codex, claude, agy, grok, cursor) em modo só leitura e devolve o texto.
//
// Uso restrito: só o OPERADOR liga, gravando provider=clibridge direto em org_model_config.
// O PUT /v1/config/models recusa esse provider (orgconfig.ModelChoice.Validate), porque a
// ponte gasta assinaturas pessoais e passa o texto por agentes com acesso ao host.
//
// Config (CLIBRIDGE_*): BASE_URL (ex. http://host-gateway:PORT), API_KEY (= o BRIDGE_TOKEN
// da ponte, mandado no X-Bridge-Token), MODEL (= qual CLI: codex, claude, agy, grok,
// cursor), TIMEOUT.
//
// Erros viram *HTTPError com o status da ponte (429 ocupada, 502 CLI falhou): o Router
// trata como retryable e passa para o próximo provedor.
type CLIBridgeProvider struct {
	token   string
	cli     string
	baseURL string
	timeout time.Duration
	client  *http.Client
}

// cliBridgeCLIRe — a CLI vira argumento na ponte; aceita só nomes simples.
var cliBridgeCLIRe = regexp.MustCompile(`^[a-z][a-z0-9.@\-]{1,40}$`)

func NewCLIBridge(cfg config.ProviderConfig) *CLIBridgeProvider {
	cli := strings.TrimSpace(cfg.Model)
	if cli == "" {
		cli = "codex"
	}
	timeout := cfg.Timeout
	if timeout <= 0 || timeout == 60*time.Second {
		// O default global de 60s é curto para uma CLI (~4-12s típico, picos de 1 min
		// com a ponte ocupada). 180s dá folga sem segurar o job demais.
		timeout = 180 * time.Second
	}
	return &CLIBridgeProvider{
		token:   cfg.APIKey,
		cli:     cli,
		baseURL: strings.TrimRight(cfg.BaseURL, "/"),
		timeout: timeout,
		// +30s: a ponte mata a CLI no timeout_sec; o client espera a resposta de erro dela.
		client: &http.Client{Timeout: timeout + 30*time.Second},
	}
}

func (p *CLIBridgeProvider) Name() string  { return "clibridge" }
func (p *CLIBridgeProvider) Model() string { return p.cli }

type cliBridgeReq struct {
	Provider   string `json:"provider"`
	System     string `json:"system"`
	User       string `json:"user"`
	TimeoutSec int    `json:"timeout_sec"`
}

type cliBridgeResp struct {
	OK        bool   `json:"ok"`
	Text      string `json:"text"`
	Provider  string `json:"provider"`
	ElapsedMS int64  `json:"elapsed_ms"`
	Error     string `json:"error"`
}

// Complete manda system+user para a CLI escolhida. MaxTokens, Temperature e
// ThinkingBudget não têm equivalente nas CLIs e são ignorados. JSONMode também: o
// pedido de JSON já vem no system prompt, e a ponte desembrulha cerca de markdown.
func (p *CLIBridgeProvider) Complete(ctx context.Context, prompt Prompt) (Result, error) {
	start := time.Now()
	if p.baseURL == "" || p.token == "" {
		return Result{}, errors.New("clibridge: CLIBRIDGE_BASE_URL/CLIBRIDGE_API_KEY não configurados")
	}
	if !cliBridgeCLIRe.MatchString(p.cli) {
		return Result{}, fmt.Errorf("clibridge: CLI inválida %q", p.cli)
	}

	body, err := json.Marshal(cliBridgeReq{
		Provider:   p.cli,
		System:     prompt.System,
		User:       prompt.User,
		TimeoutSec: int(p.timeout / time.Second),
	})
	if err != nil {
		return Result{}, fmt.Errorf("clibridge: marshal: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.baseURL+"/v1/text", bytes.NewReader(body))
	if err != nil {
		return Result{}, fmt.Errorf("clibridge: request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Bridge-Token", p.token)

	resp, err := p.client.Do(req)
	if err != nil {
		return Result{}, fmt.Errorf("clibridge: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))

	var out cliBridgeResp
	_ = json.Unmarshal(raw, &out)
	if resp.StatusCode != http.StatusOK || !out.OK {
		status := resp.StatusCode
		if status != http.StatusTooManyRequests {
			// Tudo que não é "ponte ocupada" vira 502 para o Router cair no próximo
			// provedor. A ponte é sempre reserva barata, nunca a única saída: até um
			// 401 (token errado) deve deixar a extração seguir no provedor seguinte.
			status = http.StatusBadGateway
		}
		msg := out.Error
		if msg == "" {
			msg = clipBody(string(raw), 300)
		}
		return Result{}, &HTTPError{Status: status, Body: msg, Provider: "clibridge"}
	}
	text := strings.TrimSpace(out.Text)
	if text == "" {
		return Result{}, &HTTPError{Status: http.StatusBadGateway, Body: "CLI não devolveu texto", Provider: "clibridge"}
	}
	return Result{
		Content:   text,
		Provider:  "clibridge",
		Model:     p.cli,
		LatencyMs: int(time.Since(start).Milliseconds()),
	}, nil
}

func clipBody(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
