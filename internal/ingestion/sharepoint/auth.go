package sharepoint

import (
	"crypto/rsa"
	"crypto/sha1" // #nosec G505 G401 -- Microsoft client-assertion x5t is the SHA-1 thumbprint of the certificate
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func (c *Connector) tokenForm() (string, error) {
	scope := "https://graph.microsoft.com/.default"
	switch c.cfg.Auth {
	case "client_secret":
		return url.Values{
			"client_id": {c.cfg.ClientID}, "client_secret": {c.cfg.Token},
			"scope": {scope}, "grant_type": {"client_credentials"},
		}.Encode(), nil
	case "certificate":
		assertion, err := c.clientAssertion()
		if err != nil {
			return "", err
		}
		return url.Values{
			"client_id": {c.cfg.ClientID}, "scope": {scope}, "grant_type": {"client_credentials"},
			"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"},
			"client_assertion":      {assertion},
		}.Encode(), nil
	default:
		return "", fmt.Errorf("%w: auth", ingestion.ErrUnauthorized)
	}
}

func (c *Connector) clientAssertion() (string, error) {
	key, cert, err := parseCertPEM(c.cfg.Token)
	if err != nil {
		return "", err
	}
	sum := sha1.Sum(cert.Raw) // #nosec G401 -- x5t thumbprint required by Microsoft identity platform
	claims := jwt.MapClaims{
		"aud": c.tokenEndpoint(),
		"iss": c.cfg.ClientID,
		"sub": c.cfg.ClientID,
		"jti": uuid.NewString(),
		"nbf": c.now().Add(-time.Minute).Unix(),
		"exp": c.now().Add(10 * time.Minute).Unix(),
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["x5t"] = base64.RawURLEncoding.EncodeToString(sum[:])
	signed, err := tok.SignedString(key)
	if err != nil {
		return "", fmt.Errorf("%w: assertion", ingestion.ErrUnauthorized)
	}
	return signed, nil
}

func parseCertPEM(raw string) (*rsa.PrivateKey, *x509.Certificate, error) {
	var key *rsa.PrivateKey
	var cert *x509.Certificate
	rest := []byte(raw)
	for {
		var block *pem.Block
		block, rest = pem.Decode(rest)
		if block == nil {
			break
		}
		switch block.Type {
		case "CERTIFICATE":
			parsed, err := x509.ParseCertificate(block.Bytes)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: certificate", ingestion.ErrUnauthorized)
			}
			cert = parsed
		case "PRIVATE KEY":
			parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: key", ingestion.ErrUnauthorized)
			}
			rsaKey, ok := parsed.(*rsa.PrivateKey)
			if !ok {
				return nil, nil, fmt.Errorf("%w: key type", ingestion.ErrUnauthorized)
			}
			key = rsaKey
		case "RSA PRIVATE KEY":
			parsed, err := x509.ParsePKCS1PrivateKey(block.Bytes)
			if err != nil {
				return nil, nil, fmt.Errorf("%w: key", ingestion.ErrUnauthorized)
			}
			key = parsed
		}
	}
	if key == nil || cert == nil {
		return nil, nil, fmt.Errorf("%w: certificate pem", ingestion.ErrUnauthorized)
	}
	return key, cert, nil
}

func permissionTags(perms []permission) []string {
	var tags []string
	add := func(kind, id string) {
		id = strings.ToLower(strings.TrimSpace(id))
		if len(id) < 8 || strings.ContainsAny(id, " /") {
			return
		}
		tags = append(tags, kind+":"+id)
	}
	for _, p := range perms {
		add("user", p.GrantedToV2.User.ID)
		add("group", p.GrantedToV2.Group.ID)
		for _, id := range p.GrantedToIdentitiesV2 {
			add("user", id.User.ID)
			add("group", id.Group.ID)
		}
	}
	if tags == nil {
		return []string{}
	}
	return tags
}
