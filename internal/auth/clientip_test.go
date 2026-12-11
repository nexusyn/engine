package auth

import (
	"net/http/httptest"
	"testing"
)

func TestClientIPCadeiaConfiavel(t *testing.T) {
	cases := []struct {
		name, remote, xff, cf, want string
	}{
		{"produção: Traefik grava o nó CF, CF manda o cliente", "172.18.0.5:4000", "162.158.10.1", "200.1.2.3", "200.1.2.3"},
		{"IP falso à esquerda é ignorado", "172.18.0.5:4000", "6.6.6.6, 162.158.10.1", "200.1.2.3", "200.1.2.3"},
		{"acesso direto à origem: CF-Connecting-IP forjado é ignorado", "172.18.0.5:4000", "9.9.9.9", "1.1.1.1", "9.9.9.9"},
		{"sem CDN, cliente atrás do Traefik", "172.18.0.5:4000", "200.1.2.3", "", "200.1.2.3"},
		{"cadeia com cliente forjando à esquerda, sem CDN", "172.18.0.5:4000", "6.6.6.6, 200.1.2.3", "", "200.1.2.3"},
		{"direto, sem proxy", "200.1.2.3:5555", "", "", "200.1.2.3"},
		{"IPv6 CF", "172.18.0.5:4000", "2606:4700::1", "2001:db8::7", "2001:db8::7"},
		{"só rede interna", "127.0.0.1:1", "", "", "127.0.0.1"},
	}
	for _, c := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = c.remote
		if c.xff != "" {
			r.Header.Set("X-Forwarded-For", c.xff)
		}
		if c.cf != "" {
			r.Header.Set("CF-Connecting-IP", c.cf)
		}
		if got := ClientIP(r); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}
