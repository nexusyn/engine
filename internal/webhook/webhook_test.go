package webhook

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestSignVerify(t *testing.T) {
	body := []byte(`{"event":"ingest.indexed"}`)
	now := time.Unix(1_800_000_000, 0)
	sig := Sign("whsec_x", now.Unix(), body)
	if !strings.HasPrefix(sig, "sha256=") || len(sig) != len("sha256=")+64 {
		t.Fatalf("formato inesperado: %s", sig)
	}
	ts := strconv.FormatInt(now.Unix(), 10)
	if err := Verify("whsec_x", body, ts, sig, 5*time.Minute, now); err != nil {
		t.Fatalf("assinatura válida rejeitada: %v", err)
	}
	cases := map[string]func() error{
		"segredo errado": func() error { return Verify("whsec_y", body, ts, sig, 5*time.Minute, now) },
		"corpo alterado": func() error { return Verify("whsec_x", []byte(`{}`), ts, sig, 5*time.Minute, now) },
		"timestamp trocado": func() error {
			return Verify("whsec_x", body, strconv.FormatInt(now.Unix()+1, 10), sig, 5*time.Minute, now)
		},
		"fora da janela": func() error { return Verify("whsec_x", body, ts, sig, 5*time.Minute, now.Add(10*time.Minute)) },
		"timestamp lixo": func() error { return Verify("whsec_x", body, "abc", sig, 5*time.Minute, now) },
	}
	for name, fn := range cases {
		if err := fn(); !errors.Is(err, ErrInvalidSignature) {
			t.Errorf("%s: esperava ErrInvalidSignature, veio %v", name, err)
		}
	}
}

func TestNewSecret(t *testing.T) {
	a, _ := NewSecret()
	b, _ := NewSecret()
	if a == b || !strings.HasPrefix(a, SecretPrefix) || len(a) != len(SecretPrefix)+64 {
		t.Fatalf("segredos ruins: %q %q", a, b)
	}
}

func TestValidateURL(t *testing.T) {
	ok := []string{"https://example.com/hook", "https://hooks.example.com:8443/a?b=c", "https://93.184.216.34/x"}
	for _, u := range ok {
		if _, err := ValidateURL(u, false); err != nil {
			t.Errorf("%s deveria passar: %v", u, err)
		}
	}
	bad := []string{
		"http://example.com/hook", // http sem allowHTTP
		"ftp://example.com", "javascript:alert(1)", "https://", "not a url",
		"https://user:pass@example.com", "https://localhost/x", "https://api.localhost/x",
		"https://127.0.0.1/x", "https://10.1.2.3/x", "https://192.168.0.1/x", "https://172.16.5.5/x",
		"https://169.254.169.254/latest/meta-data", "https://[::1]/x", "https://[fd00::1]/x",
		"https://100.64.0.1/x", "https://0.0.0.0/x", "https://metadata.google.internal/x",
		"https://[::ffff:127.0.0.1]/x",
	}
	for _, u := range bad {
		if _, err := ValidateURL(u, false); !errors.Is(err, ErrBlockedURL) {
			t.Errorf("%s deveria ser bloqueada, veio %v", u, err)
		}
	}
	if _, err := ValidateURL("http://example.com/hook", true); err != nil {
		t.Errorf("http com allowHTTP deveria passar: %v", err)
	}
	if _, err := ValidateURL("http://127.0.0.1/hook", true); err == nil {
		t.Error("allowHTTP não libera IP interno")
	}
}

func TestHTTPClientBlocksInternalAtDialTime(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	defer srv.Close()

	// Sem liberação: o dial para 127.0.0.1 é recusado mesmo a URL tendo passado
	// por qualquer validação (é o caso de um DNS que aponta para dentro).
	resp0, err := NewHTTPClient(2*time.Second, nil).Get(srv.URL)
	if resp0 != nil {
		_ = resp0.Body.Close()
	}
	if err == nil || !errors.Is(err, ErrBlockedURL) {
		t.Fatalf("esperava bloqueio no dial, veio %v", err)
	}

	allowLoopback := func(a netip.Addr) bool { return a.IsLoopback() }
	resp, err := NewHTTPClient(2*time.Second, allowLoopback).Get(srv.URL)
	if err != nil {
		t.Fatalf("com liberação de teste deveria conectar: %v", err)
	}
	_ = resp.Body.Close()
}

func TestHTTPClientDoesNotFollowRedirects(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "/other", http.StatusFound)
	}))
	defer srv.Close()
	c := NewHTTPClient(2*time.Second, func(a netip.Addr) bool { return a.IsLoopback() })
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, nil)
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound || hits != 1 {
		t.Fatalf("redirect seguido: status=%d hits=%d", resp.StatusCode, hits)
	}
}
