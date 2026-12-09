package sharepoint

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion"
	"github.com/dipjyotimetia/agent-knowledge-factory/internal/ingestion/safehttp"
)

type driveItem struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	ETag     string    `json:"eTag"`
	Modified string    `json:"lastModifiedDateTime"`
	Deleted  *struct{} `json:"deleted"`
	File     *struct {
		Mime string `json:"mimeType"`
	} `json:"file"`
	Folder      json.RawMessage `json:"folder"`
	DownloadURL string          `json:"@microsoft.graph.downloadUrl"`
}

type sitePageRef struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	ETag     string `json:"eTag"`
	Modified string `json:"lastModifiedDateTime"`
}

type sitePage struct {
	Title  string `json:"title"`
	ETag   string `json:"eTag"`
	Canvas struct {
		Sections []struct {
			Columns []struct {
				Webparts []struct {
					HTML string `json:"innerHtml"`
				} `json:"webparts"`
			} `json:"columns"`
		} `json:"horizontalSections"`
	} `json:"canvasLayout"`
}

func (p sitePage) html() string {
	var b strings.Builder
	for _, section := range p.Canvas.Sections {
		for _, col := range section.Columns {
			for _, part := range col.Webparts {
				b.WriteString(part.HTML)
				b.WriteByte('\n')
			}
		}
	}
	return b.String()
}

// identity is one Graph principal slot. Only the id is read; display names
// and login names are not stored.
type identity struct {
	ID string `json:"id"`
}

// identitySet is a Graph sharePointIdentitySet. A slot is non-nil when Graph
// returned it, which lets permissionTags tell an absent principal from one it
// cannot map.
type identitySet struct {
	User        *identity `json:"user"`
	Group       *identity `json:"group"`
	SiteUser    *identity `json:"siteUser"`
	SiteGroup   *identity `json:"siteGroup"`
	Application *identity `json:"application"`
	Device      *identity `json:"device"`
}

type permission struct {
	GrantedToV2           identitySet      `json:"grantedToV2"`
	GrantedToIdentitiesV2 []identitySet    `json:"grantedToIdentitiesV2"`
	Link                  *json.RawMessage `json:"link"`
}

// authorize fetches a token when the cached one is missing or expired.
// tokenMu is held across the request so concurrent callers fetch one token;
// mu is taken only to read and store it, so readers of the site, drive set
// and download clients do not wait on the token endpoint.
func (c *Connector) authorize(ctx context.Context) error {
	c.tokenMu.Lock()
	defer c.tokenMu.Unlock()
	if c.tokenValid() {
		return nil
	}
	form, err := c.tokenForm()
	if err != nil {
		return err
	}
	u, err := url.Parse(c.tokenEndpoint())
	if err != nil {
		return fmt.Errorf("%w: token url", ingestion.ErrNotAllowlisted)
	}
	resp, err := c.http.Post(ctx, safehttp.Request{URL: u}, []byte(form), "application/x-www-form-urlencoded")
	if err != nil {
		return graphErr(0, err)
	}
	if resp.Status == http.StatusBadRequest {
		// The login host answers a wrong tenant, client or assertion with
		// 400. That is a configuration or credential error, not an outage.
		return fmt.Errorf("%w: token request refused", ingestion.ErrUnauthorized)
	}
	if resp.Status != http.StatusOK {
		return graphErr(resp.Status, nil)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(resp.Body, &tok); err != nil || tok.AccessToken == "" {
		return ingestion.ErrUnauthorized
	}
	ttl := max(time.Duration(tok.ExpiresIn)*time.Second, time.Minute)
	c.mu.Lock()
	c.token = tok.AccessToken
	c.exp = c.now().Add(ttl - 30*time.Second)
	c.mu.Unlock()
	return nil
}

// tokenValid reports whether the cached token is set and not expired.
func (c *Connector) tokenValid() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token != "" && c.now().Before(c.exp)
}

// dropToken forgets token if it is still the cached one, so the next
// authorize fetches a new one. Graph answered 401 to it: it was revoked or
// expired early.
func (c *Connector) dropToken(token string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if token != "" && c.token == token {
		c.token, c.exp = "", time.Time{}
	}
}

// loginHosts maps each Microsoft Graph host to the login authority of its
// cloud: global, US Government (GCC High and DoD) and China (21Vianet).
var loginHosts = map[string]string{
	"graph.microsoft.com":             "login.microsoftonline.com",
	"graph.microsoft.us":              "login.microsoftonline.us",
	"dod-graph.microsoft.us":          "login.microsoftonline.us",
	"microsoftgraph.chinacloudapi.cn": "login.chinacloudapi.cn",
}

// authority returns the login host and the Graph host for base. A Graph host
// that is not a known Microsoft cloud is refused, so the client credential is
// never posted to it. A loopback base is the test fixture, which serves its
// own token endpoint, and is accepted only when loopback is allowed.
func authority(base string, loopback bool) (login, graph string, err error) {
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return "", "", fmt.Errorf("%w: graph base url", ingestion.ErrNotAllowlisted)
	}
	host := strings.ToLower(u.Hostname())
	if l, ok := loginHosts[host]; ok && u.Port() == "" {
		return l, host, nil
	}
	if loopback && (host == "127.0.0.1" || host == "localhost" || host == "::1") {
		return u.Host, u.Host, nil
	}
	return "", "", fmt.Errorf("%w: graph host is not a known Microsoft cloud", ingestion.ErrNotAllowlisted)
}

func (c *Connector) tokenEndpoint() string {
	if _, ok := loginHosts[c.graph]; !ok {
		// The loopback fixture serves the token endpoint on its own host.
		scheme := "https"
		if base, err := url.Parse(c.cfg.BaseURL); err == nil && base.Scheme != "" {
			scheme = base.Scheme
		}
		return scheme + "://" + c.login + "/oauth2/v2.0/token"
	}
	return "https://" + c.login + "/" + url.PathEscape(c.cfg.TenantID) + "/oauth2/v2.0/token"
}

// scope is the Graph resource of the configured cloud. The fixture uses the
// global one.
func (c *Connector) scope() string {
	if _, ok := loginHosts[c.graph]; ok {
		return "https://" + c.graph + "/.default"
	}
	return "https://graph.microsoft.com/.default"
}

// bearer is the cached access token.
func (c *Connector) bearer() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.token
}

// resolvedSite is the configured or resolved site id, or "".
func (c *Connector) resolvedSite() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.siteID
}

func (c *Connector) resolveSite(ctx context.Context) (string, error) {
	if site := c.resolvedSite(); site != "" {
		return site, nil
	}
	link := c.cfg.BaseURL + "/sites/" + url.PathEscape(c.cfg.SiteHost) + ":/" + strings.TrimPrefix(c.cfg.SitePath, "/")
	body, status, err := c.get(ctx, link)
	if err != nil || status != http.StatusOK {
		return "", graphErr(status, err)
	}
	var site struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &site); err != nil || site.ID == "" {
		return "", fmt.Errorf("%w: site", ingestion.ErrUnavailable)
	}
	c.mu.Lock()
	c.siteID = site.ID
	c.mu.Unlock()
	return site.ID, nil
}

// probeSite asks Graph for the site, so a permission check is proven by an
// answer about the site and not by the token alone. A site named by host and
// path is resolved, which is itself that request. A configured or already
// resolved id is read with GET /sites/{id}. Failures go through graphErr.
func (c *Connector) probeSite(ctx context.Context) error {
	site := c.resolvedSite()
	if site == "" {
		_, err := c.resolveSite(ctx)
		return err
	}
	body, status, err := c.get(ctx, c.cfg.BaseURL+"/sites/"+url.PathEscape(site))
	if err != nil || status != http.StatusOK {
		return graphErr(status, err)
	}
	var got struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &got); err != nil || got.ID == "" {
		return fmt.Errorf("%w: site", ingestion.ErrUnavailable)
	}
	return nil
}

// maxDrivePages bounds the @odata.nextLink pages of a site's drive list.
const maxDrivePages = 20

type driveRef struct {
	ID        string `json:"id"`
	DriveType string `json:"driveType"`
}

func (c *Connector) listDrives(ctx context.Context, site string) ([]string, error) {
	var all []driveRef
	err := c.eachPage(ctx, c.cfg.BaseURL+"/sites/"+url.PathEscape(site)+"/drives", maxDrivePages, func(body []byte) (string, error) {
		var page struct {
			Value []driveRef `json:"value"`
			Next  string     `json:"@odata.nextLink"`
		}
		if err := json.Unmarshal(body, &page); err != nil {
			return "", fmt.Errorf("%w: drives", ingestion.ErrUnavailable)
		}
		all = append(all, page.Value...)
		return page.Next, nil
	})
	if err != nil {
		return nil, err
	}
	allow := map[string]bool{}
	for _, id := range c.cfg.DriveIDs {
		allow[id] = true
	}
	var ids []string
	drives := map[string]bool{}
	for _, d := range all {
		if d.DriveType != "" && d.DriveType != "documentLibrary" {
			continue
		}
		if len(allow) > 0 && !allow[d.ID] {
			continue
		}
		ids = append(ids, d.ID)
		drives[d.ID] = true
	}
	c.mu.Lock()
	c.drives = drives
	c.mu.Unlock()
	return ids, nil
}

func (c *Connector) deltaStart(drive, previous string) string {
	if previous != "" {
		return previous
	}
	return c.cfg.BaseURL + "/drives/" + url.PathEscape(drive) + "/root/delta"
}

func (c *Connector) get(ctx context.Context, link string) ([]byte, int, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: url", ingestion.ErrNotAllowlisted)
	}
	bearer := c.bearer()
	resp, err := c.http.Do(ctx, safehttp.Request{URL: u, Bearer: bearer})
	if err != nil {
		return nil, 0, err
	}
	if resp.Status == http.StatusUnauthorized {
		// The request still fails; the next call refetches the token.
		c.dropToken(bearer)
	}
	return resp.Body, resp.Status, nil
}

func (c *Connector) allowLink(link string) error {
	u, err := url.Parse(link)
	if err != nil || u.User != nil || u.Host == "" {
		return fmt.Errorf("%w: link", ingestion.ErrNotAllowlisted)
	}
	base, err := url.Parse(c.cfg.BaseURL)
	if err != nil || !strings.EqualFold(u.Hostname(), base.Hostname()) {
		return fmt.Errorf("%w: link host", ingestion.ErrNotAllowlisted)
	}
	return nil
}

// errDrivesUnknown means a drive item was named before this connector listed
// the site's drives and no drive ids are configured, so there is nothing to
// check the drive against yet. checkLocation lists the drives and retries.
var errDrivesUnknown = errors.New("sharepoint drive set not loaded")

// allowLocation checks a location against the configured scope without a
// network call. A drive item must be in the listed drive set (once listed)
// and in DriveIDs (when set); a site page must be on the site. Any other
// shape is refused.
func (c *Connector) allowLocation(location string) error {
	if !strings.HasPrefix(location, "sharepoint://") || strings.Contains(location, "..") {
		return ingestion.ErrNotAllowlisted
	}
	c.mu.Lock()
	drives, site := c.drives, c.siteID
	c.mu.Unlock()
	if drive, _, err := parseItem(location); err == nil {
		if drives != nil && !drives[drive] {
			return ingestion.ErrNotAllowlisted
		}
		if len(c.cfg.DriveIDs) > 0 && !slices.Contains(c.cfg.DriveIDs, drive) {
			return ingestion.ErrNotAllowlisted
		}
		if drives == nil && len(c.cfg.DriveIDs) == 0 {
			return errDrivesUnknown
		}
		return nil
	}
	if !strings.Contains(location, "/pages/") {
		return ingestion.ErrNotAllowlisted
	}
	if site == "" {
		site = c.cfg.SiteHost
	}
	if site != "" && !strings.Contains(location, "/"+site+"/") {
		return ingestion.ErrNotAllowlisted
	}
	return nil
}

// checkLocation is allowLocation, listing the site's drives first when a
// drive item is named before any listing. The answer does not depend on
// whether Discover ran on this connector.
func (c *Connector) checkLocation(ctx context.Context, location string) error {
	err := c.allowLocation(location)
	if !errors.Is(err, errDrivesUnknown) {
		return err
	}
	if err := c.authorize(ctx); err != nil {
		return err
	}
	site, err := c.resolveSite(ctx)
	if err != nil {
		return err
	}
	if _, err := c.listDrives(ctx, site); err != nil {
		return err
	}
	if err := c.allowLocation(location); err != nil {
		if errors.Is(err, errDrivesUnknown) {
			return ingestion.ErrNotAllowlisted
		}
		return err
	}
	return nil
}

func (c *Connector) download(ctx context.Context, raw string) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || !downloadHostOK(u.Hostname(), c.cfg.Hosts, c.cfg.AllowLoopback) {
		return nil, ingestion.ErrNotAllowlisted
	}
	host := u.Host
	if host == "" {
		return nil, ingestion.ErrNotAllowlisted
	}
	resp, err := c.downloadClient(host).Do(ctx, safehttp.Request{URL: u})
	if err != nil {
		return nil, objectErr(0, err)
	}
	if resp.Status != http.StatusOK {
		return nil, graphErr(resp.Status, nil)
	}
	return resp.Body, nil
}

// downloadClient returns the capped client for one download host, built on
// first use. The policy names only that host, so a download URL cannot reach
// another one.
func (c *Connector) downloadClient(host string) *safehttp.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	if client, ok := c.downloads[host]; ok {
		return client
	}
	client := safehttp.New(safehttp.Policy{
		Hosts: []string{host}, AllowLoopback: c.cfg.AllowLoopback, MaxBytes: int64(c.cfg.MaxBytes),
		Budget: c.cfg.Budget, Sleep: c.cfg.Sleep, MaxRetries: 2, MaxRedirects: 0,
	})
	if c.downloads == nil {
		c.downloads = map[string]*safehttp.Client{}
	}
	c.downloads[host] = client
	return client
}

func downloadHostOK(host string, allowed []string, loopback bool) bool {
	host = strings.ToLower(host)
	if host == "sharepoint.com" || strings.HasSuffix(host, ".sharepoint.com") {
		return true
	}
	for _, a := range allowed {
		a = strings.ToLower(strings.TrimSpace(a))
		if a == host || strings.HasPrefix(a, host+":") {
			return true
		}
	}
	if loopback && (host == "127.0.0.1" || host == "localhost") {
		return true
	}
	return false
}

func itemLocation(drive, item string) string {
	return "sharepoint://drives/" + drive + "/items/" + item
}

func pageLocation(site, page string) string {
	return "sharepoint://sites/" + site + "/pages/" + page
}

func parseItem(location string) (drive, item string, err error) {
	const prefix = "sharepoint://drives/"
	if !strings.HasPrefix(location, prefix) {
		return "", "", ingestion.ErrNotAllowlisted
	}
	rest := strings.TrimPrefix(location, prefix)
	drive, rest, ok := strings.Cut(rest, "/items/")
	if !ok || drive == "" || rest == "" || strings.Contains(rest, "/") {
		return "", "", ingestion.ErrNotAllowlisted
	}
	return drive, rest, nil
}

func textFile(item driveItem) bool {
	name := strings.ToLower(item.Name)
	mime := strings.ToLower(mimeOf(item))
	return strings.HasSuffix(name, ".docx") || strings.HasSuffix(name, ".pdf") ||
		strings.Contains(mime, "wordprocessingml") || mime == "application/pdf"
}

func mimeOf(item driveItem) string {
	if item.File == nil {
		return ""
	}
	return item.File.Mime
}

func extractFile(name, mime string, raw []byte, limit int) (string, error) {
	switch {
	case strings.HasSuffix(strings.ToLower(name), ".docx") || strings.Contains(strings.ToLower(mime), "wordprocessingml"):
		return ExtractDocx(raw, limit)
	case strings.HasSuffix(strings.ToLower(name), ".pdf") || mime == "application/pdf":
		return ExtractPDF(raw, limit)
	default:
		return "", fmt.Errorf("%w: unsupported type", ingestion.ErrContentRejected)
	}
}
