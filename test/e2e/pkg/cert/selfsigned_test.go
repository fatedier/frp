package cert

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"k8s.io/client-go/util/cert"
)

func requireP256KeyPair(t *testing.T, certPEM, keyPEM []byte) tls.Certificate {
	t.Helper()
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	require.IsType(t, &ecdsa.PrivateKey{}, pair.PrivateKey)
	require.Equal(t, elliptic.P256(), pair.PrivateKey.(*ecdsa.PrivateKey).Curve)
	return pair
}

func generateAndVerify(t *testing.T, gen *SelfSignedCertGenerator, name string) (*Artifacts, *x509.Certificate) {
	t.Helper()
	a, err := gen.Generate(name)
	require.NoError(t, err)
	require.True(t, ValidCACert(a.CAKey, a.CACert, a.CACert, "", time.Now().AddDate(1, 0, 0)))

	leaf := requireP256KeyPair(t, a.Cert, a.Key).Leaf
	require.Equal(t, x509.KeyUsageDigitalSignature, leaf.KeyUsage)
	usages := []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth}
	require.ElementsMatch(t, usages, leaf.ExtKeyUsage)
	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(a.CACert))
	for _, usage := range usages {
		_, err := leaf.Verify(x509.VerifyOptions{Roots: roots, DNSName: name, KeyUsages: []x509.ExtKeyUsage{usage}})
		require.NoError(t, err)
	}
	return a, leaf
}

func TestGenerate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		dnsNames []string
		ips      []net.IP
	}{
		{"frp.test", []string{"localhost", "frp.test"}, nil},
		{"localhost", []string{"localhost"}, nil},
		{"127.0.0.1", []string{"localhost"}, []net.IP{net.IPv4(127, 0, 0, 1).To4()}},
		{"::1", []string{"localhost"}, []net.IP{net.IPv6loopback}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, leaf := generateAndVerify(t, &SelfSignedCertGenerator{}, tc.name)
			requireP256KeyPair(t, a.CACert, a.CAKey)
			require.Equal(t, tc.dnsNames, leaf.DNSNames)
			require.Equal(t, tc.ips, leaf.IPAddresses)
		})
	}
}

func TestSetCA(t *testing.T) {
	ecKey, err := NewPrivateKey()
	require.NoError(t, err)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	for name, key := range map[string]crypto.Signer{"ECDSA": ecKey, "RSA": rsaKey} {
		t.Run(name, func(t *testing.T) {
			ca, err := cert.NewSelfSignedCACert(cert.Config{CommonName: "test CA"}, key)
			require.NoError(t, err)
			keyPEM, err := EncodePrivateKeyPEM(key)
			require.NoError(t, err)
			certPEM := EncodeCertPEM(ca)

			gen := &SelfSignedCertGenerator{}
			gen.SetCA(keyPEM, certPEM)
			a, _ := generateAndVerify(t, gen, "frp.test")
			require.Equal(t, keyPEM, a.CAKey)
			require.Equal(t, certPEM, a.CACert)
		})
	}
}

func TestNewSignedCertRSALeaf(t *testing.T) {
	caKey, err := NewPrivateKey()
	require.NoError(t, err)
	ca, err := cert.NewSelfSignedCACert(cert.Config{CommonName: "test CA"}, caKey)
	require.NoError(t, err)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	leaf, err := NewSignedCert(cert.Config{
		CommonName: "frp.test",
		Usages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}, key, ca, caKey)
	require.NoError(t, err)
	require.Equal(t, x509.KeyUsageKeyEncipherment|x509.KeyUsageDigitalSignature, leaf.KeyUsage)
}

func TestSetCAFallback(t *testing.T) {
	a, err := (&SelfSignedCertGenerator{}).Generate("ca.test")
	require.NoError(t, err)
	ca := requireP256KeyPair(t, a.CACert, a.CAKey)
	now := time.Now()
	withExpiry := func(expiry time.Time) []byte {
		tmpl := *ca.Leaf
		tmpl.NotBefore = now.AddDate(-1, 0, 0)
		tmpl.NotAfter = expiry
		der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, tmpl.PublicKey, ca.PrivateKey)
		require.NoError(t, err)
		return EncodeCertPEM(&x509.Certificate{Raw: der})
	}
	soon := withExpiry(now.AddDate(0, 6, 0))
	require.True(t, ValidCACert(a.CAKey, soon, soon, "", now))

	for _, tc := range []struct {
		name string
		key  []byte
		cert []byte
	}{
		{"invalid key", []byte("invalid PEM"), a.CACert},
		{"invalid certificate", a.CAKey, []byte("invalid PEM")},
		{"mismatched key", a.Key, a.CACert},
		{"expired", a.CAKey, withExpiry(now.Add(-time.Hour))},
		{"expires soon", a.CAKey, soon},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gen := &SelfSignedCertGenerator{}
			gen.SetCA(tc.key, tc.cert)
			fresh, _ := generateAndVerify(t, gen, "frp.test")
			require.NotEqual(t, tc.key, fresh.CAKey)
			require.NotEqual(t, tc.cert, fresh.CACert)
			requireP256KeyPair(t, fresh.CACert, fresh.CAKey)
		})
	}
}
