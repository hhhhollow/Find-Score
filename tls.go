package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"syscall"
	"time"

	"github.com/emmansun/gmsm/pkcs7"
)

func certificates(data []byte) []*x509.Certificate {
	var result []*x509.Certificate
	for block, rest := pem.Decode(data); block != nil; block, rest = pem.Decode(rest) {
		if c, err := x509.ParseCertificate(block.Bytes); err == nil {
			result = append(result, c)
		}
	}
	if len(result) > 0 || len(data) == 0 {
		return result
	}
	if cs, err := x509.ParseCertificates(data); err == nil {
		return cs
	}
	if p, err := pkcs7.Parse(data); err == nil {
		for _, c := range p.Certificates {
			if x, err := x509.ParseCertificate(c.Raw); err == nil {
				result = append(result, x)
			}
		}
	}
	return result
}

func intermediate(c *x509.Certificate) bool {
	now := time.Now()
	return c.IsCA && !bytes.Equal(c.RawSubject, c.RawIssuer) && now.Before(c.NotAfter) && !now.Before(c.NotBefore)
}

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	for _, block := range []string{"0.0.0.0/8", "100.64.0.0/10", "192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20"} {
		if netip.MustParsePrefix(block).Contains(ip) {
			return false
		}
	}
	return ip.Is4() || netip.MustParsePrefix("2000::/3").Contains(ip)
}

func safeIssuer(u *url.URL) bool {
	return u != nil && u.User == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https") && (u.Port() == "" || u.Port() == "80" || u.Port() == "443")
}

func fetchIssuer(raw string) []*x509.Certificate {
	u, err := url.Parse(raw)
	if err != nil || !safeIssuer(u) {
		return nil
	}
	// Check the resolved address of each socket before connecting, including redirects.
	dialer := net.Dialer{Control: func(_, addr string, _ syscall.RawConn) error {
		peer, err := netip.ParseAddrPort(addr)
		if err != nil || !publicIP(peer.Addr()) {
			return errors.New("拒绝非公网证书地址")
		}
		return nil
	}}
	client := http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DialContext: dialer.DialContext, DisableKeepAlives: true},
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) > 2 || !safeIssuer(r.URL) {
				return http.ErrUseLastResponse
			}
			return nil
		}}
	res, err := client.Get(raw)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != 200 {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	if err != nil || len(data) > 65536 {
		return nil
	}
	return certificates(data)
}

func verifyChain(state tls.ConnectionState, roots *x509.CertPool, fetch func(string) []*x509.Certificate) error {
	if state.ServerName == "" || len(state.PeerCertificates) == 0 {
		return errors.New("缺少 TLS 主机名或证书")
	}
	leaf := state.PeerCertificates[0]
	if err := leaf.VerifyHostname(state.ServerName); err != nil {
		return err
	}
	pool := x509.NewCertPool()
	opts := x509.VerifyOptions{DNSName: state.ServerName, Intermediates: pool, Roots: roots}
	frontier := state.PeerCertificates
	for _, c := range frontier[1:] {
		pool.AddCert(c)
	}
	data, _ := os.ReadFile(caFile)
	cached := certificates(data)
	for _, c := range cached {
		if intermediate(c) {
			pool.AddCert(c)
		}
	}
	seen := map[string]bool{}
	count := 0
	for depth := 0; ; depth++ {
		chains, err := leaf.Verify(opts)
		if err == nil {
			if depth > 0 {
				var buf bytes.Buffer
				saved := map[string]bool{}
				for _, c := range append(chains[0][1:], cached...) {
					key := string(c.Raw)
					if intermediate(c) && !saved[key] && len(saved) < 16 {
						saved[key] = true
						pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
					}
				}
				if buf.Len() > 0 {
					_ = atomicWrite(caFile, buf.Bytes())
				}
			}
			return nil
		}
		var unknown x509.UnknownAuthorityError
		if !errors.As(err, &unknown) || depth >= 4 {
			return err
		}
		var next []*x509.Certificate
		for _, c := range frontier {
			for _, raw := range c.IssuingCertificateURL {
				if seen[raw] || len(seen) >= 8 || count >= 8 {
					continue
				}
				seen[raw] = true
				for _, issuer := range fetch(raw) {
					if count < 8 && intermediate(issuer) {
						pool.AddCert(issuer)
						next = append(next, issuer)
						count++
					}
				}
			}
		}
		if len(next) == 0 {
			return err
		}
		frontier = next
	}
}

func schoolTransport() *http.Transport {
	// VerifyConnection performs full hostname and system-root verification with extra intermediates.
	return &http.Transport{TLSHandshakeTimeout: 15 * time.Second, TLSClientConfig: &tls.Config{
		InsecureSkipVerify: true, VerifyConnection: func(s tls.ConnectionState) error { return verifyChain(s, nil, fetchIssuer) },
	}}
}
