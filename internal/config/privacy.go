package config

import (
	"fmt"
	"net/url"
	"strings"
)

// DefaultModelBaseURL is the model endpoint used when neither
// AKF_MODEL_BASE_URL nor curation.model.base_url is set.
const DefaultModelBaseURL = "https://api.openai.com/v1"

// DefaultAnthropicBaseURL is the default endpoint of the anthropic provider.
const DefaultAnthropicBaseURL = "https://api.anthropic.com"

// ModelBaseURL is the endpoint the worker will call: AKF_MODEL_BASE_URL, then
// curation.model.base_url, then the provider's default.
func (m ModelConfig) ModelBaseURL(lookup Lookup) string {
	if lookup == nil {
		lookup = func(string) string { return "" }
	}
	def := DefaultModelBaseURL
	if m.ModelProviderName() == ModelProviderAnthropic {
		def = DefaultAnthropicBaseURL
	}
	return firstNonEmpty(strings.TrimSpace(lookup("AKF_MODEL_BASE_URL")), m.BaseURL, def)
}

// ValidHostPattern reports an allowed_hosts entry: a lowercase DNS name, or
// "*." and a DNS name to allow its subdomains (never the bare apex). No
// scheme, port, path, IP literal or bare wildcard.
func ValidHostPattern(p string) bool {
	name, wild := strings.CutPrefix(p, "*.")
	if name == "" || len(name) > 253 || (!strings.Contains(name, ".") && (wild || name != "localhost")) {
		return false
	}
	labels := strings.Split(name, ".")
	if strings.Trim(labels[len(labels)-1], "0123456789") == "" {
		return false // an IP literal, not a host name
	}
	for _, label := range labels {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

// HostAllowed reports whether host matches an allowed_hosts entry. A
// "*.example.com" entry matches a subdomain of example.com, not example.com.
func HostAllowed(host string, allowed []string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	for _, p := range allowed {
		if suffix, ok := strings.CutPrefix(p, "*."); ok {
			if strings.HasSuffix(host, "."+suffix) {
				return true
			}
			continue
		}
		if host == p {
			return true
		}
	}
	return false
}

// CheckEgress refuses a provider base URL whose host is not allowed. An empty
// list allows any host the provider's own TLS rule accepts.
func CheckEgress(setting, base string, allowed []string) error {
	if len(allowed) == 0 {
		return nil
	}
	u, err := url.Parse(base)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("%s: base url is invalid", setting)
	}
	if !HostAllowed(u.Hostname(), allowed) {
		return fmt.Errorf("%s: base url host %q is not in allowed_hosts", setting, u.Hostname())
	}
	return nil
}

func validHostList(setting string, hosts []string) error {
	if len(hosts) > 32 {
		return fmt.Errorf("%s.allowed_hosts has more than 32 entries", setting)
	}
	for _, h := range hosts {
		if !ValidHostPattern(h) {
			return fmt.Errorf("%s.allowed_hosts entry %q must be a lowercase host name or *.domain", setting, h)
		}
	}
	return nil
}

// validateEgress checks the provider egress allowlists against the resolved
// base URLs, so a process does not start pointed at a host the operator did not
// allow. A provider configured without an allowlist outside dev mode is
// allowed, with a warning.
func (c *Config) validateEgress(lookup Lookup) error {
	if mc := c.Curation.Model; mc != nil {
		if err := validHostList("curation.model", mc.AllowedHosts); err != nil {
			return err
		}
		if mc.Enabled {
			if err := CheckEgress("curation.model", mc.ModelBaseURL(lookup), mc.AllowedHosts); err != nil {
				return err
			}
			if len(mc.AllowedHosts) == 0 && !c.Dev {
				c.Warnings = append(c.Warnings, "curation.model.allowed_hosts is empty: set it to pin the model provider host")
			}
		}
	}
	e := c.Embeddings
	if err := validHostList("embeddings", e.AllowedHosts); err != nil {
		return err
	}
	if e.Provider == "openai" {
		if err := CheckEgress("embeddings", e.BaseURL, e.AllowedHosts); err != nil {
			return err
		}
		if len(e.AllowedHosts) == 0 && !c.Dev {
			c.Warnings = append(c.Warnings, "embeddings.allowed_hosts is empty: set it to pin the embedding provider host")
		}
	}
	return nil
}
