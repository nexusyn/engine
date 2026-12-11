package webhook

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// ErrBlockedURL indica URL de webhook recusada (esquema, host interno, credenciais…).
var ErrBlockedURL = errors.New("webhook: URL não permitida")

// blockedPrefixes são faixas que um webhook nunca pode alcançar: loopback, redes
// privadas, link-local (inclui o metadata de nuvem 169.254.169.254), CGNAT,
// multicast, reservadas e os equivalentes IPv6.
var blockedPrefixes = func() []netip.Prefix {
	cidrs := []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
		"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15",
		"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"::/128", "::1/128", "64:ff9b::/96", "100::/64", "2001:db8::/32", "fc00::/7", "fe80::/10", "ff00::/8",
	}
	out := make([]netip.Prefix, 0, len(cidrs))
	for _, c := range cidrs {
		out = append(out, netip.MustParsePrefix(c))
	}
	return out
}()

// IsBlockedIP diz se o IP é interno/reservado (não pode ser destino de webhook).
func IsBlockedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return true
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	return false
}

// ValidateURL faz a checagem estática na criação: só https (http só com allowHTTP,
// para desenvolvimento), sem credenciais na URL, sem host local e sem IP literal
// interno. A checagem de DNS acontece na CONEXÃO (ver NewHTTPClient), porque um
// nome que resolve para IP público hoje pode resolver para 127.0.0.1 amanhã.
func ValidateURL(raw string, allowHTTP bool) (*url.URL, error) {
	return ValidateURLWith(raw, allowHTTP, nil)
}

// ValidateURLWith é ValidateURL com liberação explícita de IPs (só testes — o
// servidor de teste escuta em 127.0.0.1). nil = nenhuma liberação.
func ValidateURLWith(raw string, allowHTTP bool, allowIP func(netip.Addr) bool) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) > 2048 {
		return nil, fmt.Errorf("%w: URL longa demais", ErrBlockedURL)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("%w: URL inválida", ErrBlockedURL)
	}
	switch u.Scheme {
	case "https":
	case "http":
		if !allowHTTP {
			return nil, fmt.Errorf("%w: use https", ErrBlockedURL)
		}
	default:
		return nil, fmt.Errorf("%w: use https", ErrBlockedURL)
	}
	if u.User != nil {
		return nil, fmt.Errorf("%w: credenciais na URL não são aceitas", ErrBlockedURL)
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip, perr := netip.ParseAddr(host); perr == nil && allowIP != nil && allowIP(ip) {
		return u, nil
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".internal") ||
		strings.HasSuffix(host, ".local") {
		return nil, fmt.Errorf("%w: host interno", ErrBlockedURL)
	}
	if ip, perr := netip.ParseAddr(host); perr == nil && IsBlockedIP(ip) {
		return nil, fmt.Errorf("%w: endereço interno", ErrBlockedURL)
	}
	return u, nil
}

// NewHTTPClient devolve o cliente usado na entrega. A proteção que importa está no
// Dialer.Control: ele roda depois da resolução de DNS, sobre o IP que vai ser
// efetivamente conectado — cobre DNS rebinding e nomes que apontam para a rede
// interna. Redirects não são seguidos (um 302 para 127.0.0.1 contornaria tudo) e
// proxy de ambiente é ignorado (o destino tem que ser o IP checado).
//
// allowIP, se não nil, libera IPs específicos (só testes).
func NewHTTPClient(timeout time.Duration, allowIP func(netip.Addr) bool) *http.Client {
	dialer := &net.Dialer{
		Timeout: 5 * time.Second,
		Control: func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil {
				return fmt.Errorf("%w: endereço %q", ErrBlockedURL, address)
			}
			if IsBlockedIP(ap.Addr()) && (allowIP == nil || !allowIP(ap.Addr())) {
				return fmt.Errorf("%w: destino interno %s", ErrBlockedURL, ap.Addr())
			}
			return nil
		},
	}
	tr := &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, addr)
		},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          50,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: timeout,
	}
	return &http.Client{
		Timeout:   timeout,
		Transport: tr,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}
