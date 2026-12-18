package main

import (
	"bytes"
	"context"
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
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/emmansun/gmsm/pkcs7"
)

const (
	maxAIACertBytes   = 65536
	maxAIADepth       = 4
	maxAIAURLs        = 8
	maxAIACerts       = 8
	maxCachedCACerts  = 16
	aiaTotalTimeout   = 12 * time.Second
	aiaRequestTimeout = 5 * time.Second
)

var (
	nonPublicPrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("192.88.99.0/24"),
		netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"),
		netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2001:db8::/32"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("3fff::/20"),
	}
	globalIPv6Prefix = netip.MustParsePrefix("2000::/3")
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
	if c == nil || !c.BasicConstraintsValid || !c.IsCA || bytes.Equal(c.RawSubject, c.RawIssuer) {
		return false
	}
	now := time.Now()
	return now.Before(c.NotAfter) && !now.Before(c.NotBefore)
}

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
		return false
	}
	for _, prefix := range nonPublicPrefixes {
		if prefix.Contains(ip) {
			return false
		}
	}
	return ip.Is4() || globalIPv6Prefix.Contains(ip)
}

func safeIssuer(u *url.URL) bool {
	return u != nil && u.User == nil && u.Hostname() != "" && (u.Scheme == "http" || u.Scheme == "https") && (u.Port() == "" || u.Port() == "80" || u.Port() == "443")
}

func fetchIssuer(ctx context.Context, raw string) []*x509.Certificate {
	u, err := url.Parse(raw)
	if err != nil || !safeIssuer(u) {
		return nil
	}
	// Check the resolved address of each socket before connecting, including redirects.
	// Deliberately disable proxy so HTTP_PROXY cannot bypass the public IP check.
	dialer := net.Dialer{
		Timeout: aiaRequestTimeout,
		Control: func(_, addr string, _ syscall.RawConn) error {
			peer, err := netip.ParseAddrPort(addr)
			if err != nil || !publicIP(peer.Addr()) {
				return errors.New("拒绝非公网证书地址")
			}
			return nil
		},
	}
	tr := &http.Transport{
		DialContext:         dialer.DialContext,
		DisableKeepAlives:   true,
		TLSHandshakeTimeout: aiaRequestTimeout,
	}
	defer tr.CloseIdleConnections()
	client := http.Client{
		Timeout:   aiaRequestTimeout,
		Transport: tr,
		CheckRedirect: func(r *http.Request, via []*http.Request) error {
			if len(via) > 2 || !safeIssuer(r.URL) {
				return http.ErrUseLastResponse
			}
			return nil
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil
	}
	res, err := client.Do(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxAIACertBytes+1))
	if err != nil || len(data) > maxAIACertBytes {
		return nil
	}
	return certificates(data)
}

func missingAuthority(err error, leaf *x509.Certificate) bool {
	if err == nil || leaf == nil {
		return false
	}
	now := time.Now()
	if now.Before(leaf.NotBefore) || now.After(leaf.NotAfter) {
		return false
	}
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &unknown) {
		return true
	}
	var invalid x509.CertificateInvalidError
	var hostErr x509.HostnameError
	var sysErr x509.SystemRootsError
	// macOS SecTrustEvaluateWithError returns a plain "x509: ..." error when an intermediate is missing.
	return runtime.GOOS == "darwin" && !errors.As(err, &invalid) && !errors.As(err, &hostErr) && !errors.As(err, &sysErr) && strings.HasPrefix(err.Error(), "x509: ")
}

func expandCachedFrontier(frontier, cached []*x509.Certificate) []*x509.Certificate {
	// Include cached intermediates that actually sign the current chain so multi-hop AIA recovery can continue upward.
	matched := append([]*x509.Certificate(nil), frontier...)
	usedCached := make([]bool, len(cached))
	for progress := true; progress; {
		progress = false
		for i, c := range cached {
			if usedCached[i] || !intermediate(c) {
				continue
			}
			for _, child := range matched {
				if bytes.Equal(child.RawIssuer, c.RawSubject) && child.CheckSignatureFrom(c) == nil {
					usedCached[i] = true
					matched = append(matched, c)
					progress = true
					break
				}
			}
		}
	}
	return matched
}

func saveVerifiedIntermediates(caPath string, chain, cached []*x509.Certificate) {
	if caPath == "" || len(chain) <= 1 {
		return
	}
	var buf bytes.Buffer
	saved := map[string]bool{}
	for _, c := range slices.Concat(chain[1:], cached) {
		key := string(c.Raw)
		if intermediate(c) && !saved[key] && len(saved) < maxCachedCACerts {
			saved[key] = true
			_ = pem.Encode(&buf, &pem.Block{Type: "CERTIFICATE", Bytes: c.Raw})
		}
	}
	if buf.Len() > 0 {
		_ = atomicWrite(caPath, buf.Bytes())
	}
}

func verifyChain(state tls.ConnectionState, roots *x509.CertPool, caPath string, fetch func(context.Context, string) []*x509.Certificate) error {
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
	// Fast path: verify without disk I/O when peer + system roots already form a complete chain.
	_, err := leaf.Verify(opts)
	if err == nil || !missingAuthority(err, leaf) {
		return err
	}

	var cached []*x509.Certificate
	if caPath != "" {
		if data, readErr := os.ReadFile(caPath); readErr == nil {
			cached = certificates(data)
			added := false
			for _, c := range cached {
				if intermediate(c) {
					pool.AddCert(c)
					added = true
				}
			}
			if added {
				_, err = leaf.Verify(opts)
				if err == nil || !missingAuthority(err, leaf) {
					return err
				}
			}
		}
	}

	frontier = expandCachedFrontier(frontier, cached)
	knownCerts := make(map[string]bool, len(frontier))
	for _, c := range frontier {
		knownCerts[string(c.Raw)] = true
	}

	// Bound total AIA fetch time below TLSHandshakeTimeout so background fetches do not linger.
	ctx, cancel := context.WithTimeout(context.Background(), aiaTotalTimeout)
	defer cancel()
	seenURLs := map[string]bool{}
	fetchedCount := 0
	for depth := 0; depth < maxAIADepth && ctx.Err() == nil; depth++ {
		var next []*x509.Certificate
		for _, c := range frontier {
			for _, raw := range c.IssuingCertificateURL {
				if ctx.Err() != nil || seenURLs[raw] || len(seenURLs) >= maxAIAURLs || fetchedCount >= maxAIACerts {
					continue
				}
				seenURLs[raw] = true
				for _, issuer := range fetch(ctx, raw) {
					if fetchedCount >= maxAIACerts || !intermediate(issuer) {
						continue
					}
					key := string(issuer.Raw)
					if knownCerts[key] {
						continue
					}
					knownCerts[key] = true
					pool.AddCert(issuer)
					next = append(next, issuer)
					fetchedCount++
				}
			}
		}
		if len(next) == 0 {
			return err
		}
		chains, verifyErr := leaf.Verify(opts)
		if verifyErr == nil {
			saveVerifiedIntermediates(caPath, chains[0], cached)
			return nil
		}
		err = verifyErr
		if !missingAuthority(err, leaf) {
			return err
		}
		frontier = next
	}
	return err
}

func schoolTransport(caPath string) *http.Transport {
	// VerifyConnection performs full hostname and system-root verification with extra intermediates.
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.TLSHandshakeTimeout = 15 * time.Second
	t.TLSClientConfig = &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: true,
		VerifyConnection: func(s tls.ConnectionState) error {
			return verifyChain(s, nil, caPath, fetchIssuer)
		},
	}
	return t
}
