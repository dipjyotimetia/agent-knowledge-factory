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
	"github.com/dipjyotimetia/agent-knowledge-factory/sdk/go/akfsource"
	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
)

func (c *Connector) tokenForm() (string, error) {
	scope := c.scope()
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

// permissionTags maps Graph item permissions to authz tags:
//
//   - an Entra user or group becomes user:<object-id> or group:<object-id>;
//   - a SharePoint site group (Owners, Members, Visitors and custom groups,
//     which is how inherited site permissions appear) becomes
//     spgroup:<web-id>:<group-id>, where web-id is the last component of the
//     site id, so the site-local group number cannot collide across sites.
//
// Any other grant (a site user, an application, a device, a sharing link
// that names no one, or an id that does not parse) cannot be mapped to a
// caller principal. It adds acl:unknown, so an item whose only grants are
// unmappable is hidden rather than stored with no tags, which acl: workspace
// would read as visible to everyone. acl:unknown next to mapped tags hides
// nothing from the principals that are mapped.
func permissionTags(site string, perms []permission) []string {
	var tags []string
	unknown := false
	add := func(kind, id string) {
		id = strings.ToLower(strings.TrimSpace(id))
		if len(id) < 8 || strings.ContainsAny(id, " /:") {
			unknown = true
			return
		}
		tags = append(tags, kind+":"+id)
	}
	web := siteWebID(site)
	addSet := func(set identitySet) bool {
		found := false
		if set.User != nil {
			add("user", set.User.ID)
			found = true
		}
		if set.Group != nil {
			add("group", set.Group.ID)
			found = true
		}
		if set.SiteGroup != nil {
			id := strings.TrimSpace(set.SiteGroup.ID)
			if web == "" || !siteGroupID(id) {
				unknown = true
			} else {
				tags = append(tags, "spgroup:"+web+":"+id)
			}
			found = true
		}
		if set.SiteUser != nil || set.Application != nil || set.Device != nil {
			if set.User == nil && set.Group == nil && set.SiteGroup == nil {
				unknown = true
			}
			found = true
		}
		return found
	}
	for _, p := range perms {
		found := addSet(p.GrantedToV2)
		for _, set := range p.GrantedToIdentitiesV2 {
			if addSet(set) {
				found = true
			}
		}
		if !found && p.Link != nil {
			// A sharing link that names no identity (an organization or
			// anonymous link) reaches people this connector cannot list.
			unknown = true
		}
	}
	if unknown {
		tags = append(tags, akfsource.TagACLUnknown)
	}
	if tags == nil {
		return []string{}
	}
	return tags
}

// siteWebID is the web id of a Graph site id ("host,site-guid,web-guid"),
// lowercased, or the whole id when it has no commas. It is "" when the id
// cannot form a tag.
func siteWebID(site string) string {
	if i := strings.LastIndex(site, ","); i >= 0 {
		site = site[i+1:]
	}
	site = strings.ToLower(strings.TrimSpace(site))
	if site == "" || len(site) > 64 {
		return ""
	}
	for _, r := range site {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '.' && r != '_' {
			return ""
		}
	}
	return site
}

// siteGroupID accepts the numeric id Graph gives a SharePoint site group.
func siteGroupID(id string) bool {
	if id == "" || len(id) > 12 {
		return false
	}
	for _, r := range id {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
