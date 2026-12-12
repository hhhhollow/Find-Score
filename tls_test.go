package main

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/netip"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/emmansun/gmsm/pkcs7"
)

func TestIssuerGuard(t *testing.T) {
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
	if fetchIssuer("http://127.0.0.1") != nil {
		t.Fatal("loopback")
	}
}

func TestVerifyChain(t *testing.T) {
	t.Chdir(t.TempDir())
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
	state := tls.ConnectionState{ServerName: "wrong.test", PeerCertificates: []*x509.Certificate{leaf}}
	calls := 0
	fetch := func(raw string) []*x509.Certificate {
		calls++
		if raw == "http://issuer.test/lower" {
			return []*x509.Certificate{root, lower}
		}
		if raw == "http://issuer.test/upper" {
			return []*x509.Certificate{upper}
		}
		return nil
	}
	if verifyChain(state, pool, fetch) == nil || calls != 0 {
		t.Fatal("hostname bypass")
	}
	state.ServerName = jwHost
	if verifyChain(state, x509.NewCertPool(), fetch) == nil {
		t.Fatal("untrusted root")
	}
	if _, err := os.Stat(caFile); !os.IsNotExist(err) {
		t.Fatal("cached unverified CA")
	}
	calls = 0
	if err := verifyChain(state, pool, fetch); err != nil || calls != 2 {
		t.Fatal("multihop", err, calls)
	}
	raw, err := os.ReadFile(caFile)
	if err != nil || len(certificates(raw)) != 2 {
		t.Fatal("cache", err)
	}
	if err := verifyChain(state, pool, fetch); err != nil || calls != 2 {
		t.Fatal("cached chain", err)
	}
	if verifyChain(state, x509.NewCertPool(), fetch) == nil {
		t.Fatal("cache became trusted root")
	}
}
