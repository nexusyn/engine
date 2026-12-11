package auth

import (
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
)

// Faixas oficiais da Cloudflare (https://www.cloudflare.com/ips-v4 e /ips-v6,
// conferidas em 2026-12-11). NEXUS_TRUSTED_PROXY_CIDRS substitui a lista (CSV).
var cloudflareCIDRs = []string{
	"173.245.48.0/20", "103.21.244.0/22", "103.22.200.0/22", "103.31.4.0/22",
	"141.101.64.0/18", "108.162.192.0/18", "190.93.240.0/20", "188.114.96.0/20",
	"197.234.240.0/22", "198.41.128.0/17", "162.158.0.0/15", "104.16.0.0/13",
	"104.24.0.0/14", "172.64.0.0/13", "131.0.72.0/22",
	"2400:cb00::/32", "2606:4700::/32", "2803:f800::/32", "2405:b500::/32",
	"2405:8100::/32", "2a06:98c0::/29", "2c0f:f248::/32",
}

var (
	cdnOnce     sync.Once
	cdnPrefixes []netip.Prefix
)

// cdnRanges devolve as faixas do CDN confiável (env ou Cloudflare).
func cdnRanges() []netip.Prefix {
	cdnOnce.Do(func() {
		list := cloudflareCIDRs
		if v := strings.TrimSpace(os.Getenv("NEXUS_TRUSTED_PROXY_CIDRS")); v != "" {
			list = strings.Split(v, ",")
		}
		for _, c := range list {
			if p, err := netip.ParsePrefix(strings.TrimSpace(c)); err == nil {
				cdnPrefixes = append(cdnPrefixes, p.Masked())
			}
		}
	})
	return cdnPrefixes
}

func inCDN(a netip.Addr) bool {
	for _, p := range cdnRanges() {
		if p.Contains(a) {
			return true
		}
	}
	return false
}

// internalHop: loopback/rede privada (Traefik, rede docker) — proxy nosso.
func internalHop(a netip.Addr) bool {
	return a.IsLoopback() || a.IsPrivate() || a.IsLinkLocalUnicast()
}

func parseAddr(s string) (netip.Addr, bool) {
	s = strings.TrimSpace(s)
	if host, _, err := net.SplitHostPort(s); err == nil {
		s = host
	}
	a, err := netip.ParseAddr(strings.Trim(s, "[]"))
	if err != nil {
		return netip.Addr{}, false
	}
	return a.Unmap(), true
}

// ClientIP devolve o IP real do cliente sem confiar em cabeçalho forjável.
//
// Caminho em produção: cliente → Cloudflare → Traefik → engine. O Traefik remove
// os X-Forwarded-* de quem ele não confia e grava o IP de quem conectou (o nó da
// Cloudflare). Por isso a cadeia é lida da DIREITA para a esquerda, pulando os
// saltos confiáveis (rede interna e faixas do CDN); o 1º salto não confiável é o
// cliente. Quando o salto confiável mais externo é o CDN, vale o CF-Connecting-IP
// — e SÓ nesse caso (quem acessa a origem direto não consegue forjá-lo).
//
// Antes (até 2026-12-11) a chave do limitador de falhas de auth era o nó da
// Cloudflare: tokens inválidos em massa bloqueavam todo cliente daquele nó,
// inclusive quem tinha token válido. E o middleware.RealIP do chi confiava no
// X-Forwarded-For mais à esquerda (forjável).
func ClientIP(r *http.Request) string {
	hops := []string{}
	for _, h := range r.Header.Values("X-Forwarded-For") {
		for _, part := range strings.Split(h, ",") {
			if p := strings.TrimSpace(part); p != "" {
				hops = append(hops, p)
			}
		}
	}
	hops = append(hops, r.RemoteAddr)

	for i := len(hops) - 1; i >= 0; i-- {
		a, ok := parseAddr(hops[i])
		if !ok {
			continue
		}
		switch {
		case internalHop(a):
			continue
		case inCDN(a):
			// Chegou do CDN: o IP do cliente é o que o CDN informa (o que estiver
			// à esquerda no X-Forwarded-For pode ter vindo do próprio cliente).
			if c, ok := parseAddr(r.Header.Get("CF-Connecting-IP")); ok {
				return c.String()
			}
			continue
		default:
			return a.String()
		}
	}
	// Tudo confiável e sem cabeçalho do CDN: o salto mais externo conhecido.
	for _, h := range hops {
		if a, ok := parseAddr(h); ok {
			return a.String()
		}
	}
	return r.RemoteAddr
}

// RealClientIP substitui o middleware.RealIP do chi: grava em r.RemoteAddr o IP
// calculado por ClientIP (logs e demais consumidores veem o mesmo valor).
func RealClientIP(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = net.JoinHostPort(ClientIP(r), "0")
		next.ServeHTTP(w, r)
	})
}
