package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nexusyn/engine/internal/secret"
	"github.com/nexusyn/engine/internal/tenant"
)

// As validações rodam antes de qualquer acesso ao banco, então pool nil basta.
func TestWebhookCreate_ValidatesBeforeDB(t *testing.T) {
	c, err := secret.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		cipher *secret.Cipher
		body   string
		want   int
	}{
		{"sem CONFIG_ENC_KEY", nil, `{"url":"https://example.com/h"}`, http.StatusServiceUnavailable},
		{"http", c, `{"url":"http://example.com/h"}`, http.StatusBadRequest},
		{"metadata de nuvem", c, `{"url":"https://169.254.169.254/latest"}`, http.StatusBadRequest},
		{"localhost", c, `{"url":"https://localhost:8044/v1/admin"}`, http.StatusBadRequest},
		{"evento inválido", c, `{"url":"https://example.com/h","event":"memory.deleted"}`, http.StatusBadRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/webhooks", strings.NewReader(tc.body))
			req = req.WithContext(tenant.WithOrgID(req.Context(), 1))
			rec := httptest.NewRecorder()
			WebhookCreateHandler(nil, tc.cipher)(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status %d, esperado %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
		})
	}
}
