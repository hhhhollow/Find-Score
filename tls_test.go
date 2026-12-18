package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/emmansun/gmsm/pkcs7"
)

func TestIssuerGuard(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"ftp://host", "http://host:8080", "https://user@host", "https:///nohost"} {
		u, _ := url.Parse(raw)
		if safeIssuer(u) {
			t.Error(raw)
		}
	}
	for _, ip := range []string{"127.0.0.1", "::1", "0.0.0.0", "10.0.0.1", "192.168.0.1", "::ffff:127.0.0.1", "100.64.0.1", "169.254.169.254", "224.0.0.1", "192.0.2.1", "fc00::1", "fe80::1", "2001:db8::1", "64:ff9b::7f00:1"} {
		if publicIP(netip.MustParseAddr(ip)) {
			t.Error(ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		if !publicIP(netip.MustParseAddr(ip)) {
			t.Error(ip)
		}
	}
	if fetchIssuer(context.Background(), "http://127.0.0.1") != nil {
		t.Fatal("loopback")
	}
	if tr := schoolTransport(""); tr.Proxy == nil {
		t.Fatal("schoolTransport should preserve DefaultTransport Proxy")
	}
}

func TestVerifyChain(t *testing.T) {
	t.Parallel()
	caPath := filepath.Join(t.TempDir(), caFile)
	var parent *x509.Certificate
	var signer ed25519.PrivateKey
	issue := func(name string, ca bool) *x509.Certificate {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tpl := &x509.Certificate{SerialNumber: big.NewInt(int64(len(name))), Subject: pkix.Name{CommonName: name}, IsCA: ca, BasicConstraintsValid: true, DNSNames: []string{name}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
		if parent == nil {
			parent = tpl
			signer = key
		} else {
			tpl.IssuingCertificateURL = []string{"http://issuer.test/" + parent.Subject.CommonName}
		}
		der, err := x509.CreateCertificate(rand.Reader, tpl, parent, pub, signer)
		if err != nil {
			t.Fatal(err)
		}
		parent, err = x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		signer = key
		return parent
	}
	root := issue("root", true)
	upper := issue("upper", true)
	lower := issue("lower", true)
	leaf := issue(jwHost, false)
	if intermediate(root) || intermediate(leaf) || !intermediate(upper) {
		t.Fatal("invalid CA filtering")
	}
	expiredCA := *lower
	expiredCA.NotAfter = time.Now().Add(-time.Hour)
	if intermediate(&expiredCA) {
		t.Fatal("expired CA")
	}
	envelope, err := pkcs7.DegenerateCertificate(lower.Raw)
	if err != nil {
		t.Fatal(err)
	}
	ber := append([]byte{0x30, 0x80}, envelope[4:]...)
	ber = append(ber, 0, 0)
	for _, b := range [][]byte{lower.Raw, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: lower.Raw}), envelope, ber} {
		if cs := certificates(b); len(cs) != 1 || !lower.Equal(cs[0]) {
			t.Fatal("certificate format", len(b))
		}
	}
	if len(certificates([]byte("invalid"))) != 0 {
		t.Fatal("malformed certificate")
	}
	pool := x509.NewCertPool()
	pool.AddCert(root)
	// Fast path with full peer intermediates needs no AIA fetch and writes no cache file.
	fullState := tls.ConnectionState{ServerName: jwHost, PeerCertificates: []*x509.Certificate{leaf, lower, upper}}
	calls := 0
	fetch := func(ctx context.Context, raw string) []*x509.Certificate {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("expected shared AIA deadline on context")
		}
		calls++
		if raw == "http://issuer.test/lower" {
			return []*x509.Certificate{root, lower}
		}
		if raw == "http://issuer.test/upper" {
			return []*x509.Certificate{upper}
		}
		return nil
	}
	if err := verifyChain(fullState, pool, caPath, fetch); err != nil || calls != 0 {
		t.Fatal("fast path failed", err, calls)
	}
	if _, err := os.Stat(caPath); !os.IsNotExist(err) {
		t.Fatal("fast path wrote cache")
	}

	state := tls.ConnectionState{ServerName: "wrong.test", PeerCertificates: []*x509.Certificate{leaf}}
	if verifyChain(state, pool, caPath, fetch) == nil || calls != 0 {
		t.Fatal("hostname bypass")
	}
	state.ServerName = jwHost
	if verifyChain(state, x509.NewCertPool(), caPath, fetch) == nil {
		t.Fatal("untrusted root")
	}
	if _, err := os.Stat(caPath); !os.IsNotExist(err) {
		t.Fatal("cached unverified CA")
	}
	calls = 0
	if err := verifyChain(state, pool, caPath, fetch); err != nil || calls != 2 {
		t.Fatal("multihop", err, calls)
	}
	raw, err := os.ReadFile(caPath)
	if err != nil || len(certificates(raw)) != 2 {
		t.Fatal("cache", err)
	}
	if err := verifyChain(state, pool, caPath, fetch); err != nil || calls != 2 {
		t.Fatal("cached chain", err)
	}
	if verifyChain(state, x509.NewCertPool(), caPath, fetch) == nil {
		t.Fatal("cache became trusted root")
	}

	// Partial cache containing lower intermediate must allow AIA lookup of upper intermediate.
	partialPath := filepath.Join(t.TempDir(), caFile)
	if err := atomicWrite(partialPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: lower.Raw})); err != nil {
		t.Fatal(err)
	}
	partialFetch := func(_ context.Context, raw string) []*x509.Certificate {
		if raw == "http://issuer.test/upper" {
			return []*x509.Certificate{upper}
		}
		return nil
	}
	if err := verifyChain(state, pool, partialPath, partialFetch); err != nil {
		t.Fatalf("partial cached intermediate did not participate in upward AIA lookup: %v", err)
	}
}

func TestSystemVerifyAttemptsAIAAndTLSErrorClassification(t *testing.T) {
	t.Parallel()
	// Verify with roots=nil (real system verifier on macOS/Linux) so missing intermediates still trigger AIA.
	k1, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	t1 := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "root"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	d1, _ := x509.CreateCertificate(rand.Reader, t1, t1, &k1.PublicKey, k1)
	c1, _ := x509.ParseCertificate(d1)

	k2, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	t2 := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "inter"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	d2, _ := x509.CreateCertificate(rand.Reader, t2, c1, &k2.PublicKey, k1)
	c2, _ := x509.ParseCertificate(d2)

	k3, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	t3 := &x509.Certificate{SerialNumber: big.NewInt(3), Subject: pkix.Name{CommonName: jwHost}, DNSNames: []string{jwHost}, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IssuingCertificateURL: []string{"http://issuer.test/inter"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	d3, _ := x509.CreateCertificate(rand.Reader, t3, c2, &k3.PublicKey, k2)
	leaf, _ := x509.ParseCertificate(d3)

	calls := 0
	err := verifyChain(tls.ConnectionState{ServerName: jwHost, PeerCertificates: []*x509.Certificate{leaf}}, nil, "", func(_ context.Context, _ string) []*x509.Certificate {
		calls++
		return []*x509.Certificate{c2}
	})
	if err == nil || calls != 1 {
		t.Fatalf("expected system verifier to attempt AIA once and fail untrusted root, got err=%v calls=%d", err, calls)
	}
	if !isPermanentTLSErr(err) || safeNetErr(err) != "TLS 证书校验失败" {
		t.Fatalf("system TLS error not classified as permanent: err=%v safe=%q", err, safeNetErr(err))
	}

	// Expired leaf must not trigger AIA fetch.
	tExp := *t3
	tExp.NotBefore, tExp.NotAfter = time.Now().Add(-2*time.Hour), time.Now().Add(-time.Hour)
	dExp, _ := x509.CreateCertificate(rand.Reader, &tExp, c2, &k3.PublicKey, k2)
	expLeaf, _ := x509.ParseCertificate(dExp)
	expCalls := 0
	if verifyChain(tls.ConnectionState{ServerName: jwHost, PeerCertificates: []*x509.Certificate{expLeaf}}, nil, "", func(context.Context, string) []*x509.Certificate {
		expCalls++
		return nil
	}) == nil || expCalls != 0 {
		t.Fatalf("expired leaf triggered AIA fetch: calls=%d", expCalls)
	}

	cve := &url.Error{Op: "Get", URL: "https://notify.test/SECRET", Err: &tls.CertificateVerificationError{Err: errors.New("x509: “notify.test” certificate is not trusted")}}
	if !isPermanentTLSErr(cve) || safeNetErr(cve) != "TLS 证书校验失败" {
		t.Fatalf("CertificateVerificationError misclassified: %q", safeNetErr(cve))
	}
}

func TestTLSRefactorRegressions(t *testing.T) {
	t.Parallel()
	// BasicConstraintsValid=false rejects CA even if IsCA is true.
	if intermediate(&x509.Certificate{IsCA: true, BasicConstraintsValid: false, RawSubject: []byte("a"), RawIssuer: []byte("b"), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}) {
		t.Fatal("accepted CA with BasicConstraintsValid=false")
	}
	if intermediate(nil) || missingAuthority(nil, nil) {
		t.Fatal("nil guard failed")
	}

	// Expired leaf must not trigger AIA even with custom non-nil roots (Linux UnknownAuthorityError path).
	k1, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rootTpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "r"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-3 * time.Hour), NotAfter: time.Now().Add(time.Hour)}
	rootDER, _ := x509.CreateCertificate(rand.Reader, rootTpl, rootTpl, &k1.PublicKey, k1)
	root, _ := x509.ParseCertificate(rootDER)

	k2, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	interTpl := &x509.Certificate{SerialNumber: big.NewInt(2), Subject: pkix.Name{CommonName: "i"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-3 * time.Hour), NotAfter: time.Now().Add(time.Hour)}
	interDER, _ := x509.CreateCertificate(rand.Reader, interTpl, root, &k2.PublicKey, k1)
	inter, _ := x509.ParseCertificate(interDER)

	k3, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	leafTpl := &x509.Certificate{
		SerialNumber:          big.NewInt(3),
		Subject:               pkix.Name{CommonName: jwHost},
		DNSNames:              []string{jwHost},
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IssuingCertificateURL: []string{"http://issuer.test/i"},
		NotBefore:             time.Now().Add(-2 * time.Hour),
		NotAfter:              time.Now().Add(-time.Hour),
	}
	leafDER, _ := x509.CreateCertificate(rand.Reader, leafTpl, inter, &k3.PublicKey, k2)
	expLeaf, _ := x509.ParseCertificate(leafDER)
	roots := x509.NewCertPool()
	roots.AddCert(root)
	calls := 0
	if err := verifyChain(tls.ConnectionState{ServerName: jwHost, PeerCertificates: []*x509.Certificate{expLeaf}}, roots, "", func(context.Context, string) []*x509.Certificate {
		calls++
		return []*x509.Certificate{inter}
	}); err == nil || calls != 0 {
		t.Fatalf("expired leaf triggered AIA with custom roots: err=%v calls=%d", err, calls)
	}

	// Duplicate intermediates returned by earlier URLs do not exhaust the AIA fetch budget.
	k4, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	validLeafTpl := *leafTpl
	validLeafTpl.NotBefore = time.Now().Add(-time.Hour)
	validLeafTpl.NotAfter = time.Now().Add(time.Hour)
	validLeafTpl.IssuingCertificateURL = []string{"http://issuer.test/dup1", "http://issuer.test/dup2", "http://issuer.test/real"}
	validLeafDER, _ := x509.CreateCertificate(rand.Reader, &validLeafTpl, inter, &k4.PublicKey, k2)
	validLeaf, _ := x509.ParseCertificate(validLeafDER)

	kOther, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	otherTpl := &x509.Certificate{SerialNumber: big.NewInt(9), Subject: pkix.Name{CommonName: "other"}, IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour)}
	otherDER, _ := x509.CreateCertificate(rand.Reader, otherTpl, root, &kOther.PublicKey, k1)
	otherCA, _ := x509.ParseCertificate(otherDER)

	if err := verifyChain(tls.ConnectionState{ServerName: jwHost, PeerCertificates: []*x509.Certificate{validLeaf}}, roots, "", func(_ context.Context, raw string) []*x509.Certificate {
		switch raw {
		case "http://issuer.test/dup1", "http://issuer.test/dup2":
			// Return 6 copies of the same unrelated CA; deduplication should count it only once.
			return []*x509.Certificate{otherCA, otherCA, otherCA, otherCA, otherCA, otherCA}
		case "http://issuer.test/real":
			return []*x509.Certificate{inter}
		default:
			return nil
		}
	}); err != nil {
		t.Fatalf("duplicate AIA intermediates exhausted budget: %v", err)
	}
}
