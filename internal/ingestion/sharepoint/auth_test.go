package sharepoint

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"strings"
	"testing"
	"time"
)

func TestCertificateAssertionDoesNotUseASecretGrant(t *testing.T) {
	pemText, err := certPEM(t)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := NewConnector(ConnectorConfig{
		SourceID: "sp", Token: pemText, TenantID: "tenant", ClientID: "client", SiteID: "site-1", Auth: "certificate",
		Hosts: []string{"login.microsoftonline.com", "graph.microsoft.com"},
	})
	if err != nil {
		t.Fatal(err)
	}
	form, err := conn.tokenForm()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(form, "client_secret") || !strings.Contains(form, "client_assertion=") {
		t.Fatalf("form: %s", form)
	}
}

func certPEM(t *testing.T) (string, error) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return "", err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "akf-test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	_ = pem.Encode(&b, &pem.Block{Type: "CERTIFICATE", Bytes: der})
	_ = pem.Encode(&b, &pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return b.String(), nil
}
