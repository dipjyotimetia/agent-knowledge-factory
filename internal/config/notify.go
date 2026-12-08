package config

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/dipjyotimetia/agent-knowledge-factory/internal/secretref"
)

// Notifications configures outbound release notifications. It is off unless
// at least one webhook is listed. When on, every release promotion writes an
// outbox row in the promotion transaction, and the worker delivers a signed
// POST to each webhook. The payload names the workspace, the release SHA, the
// publication generation and the time. It carries no knowledge content.
type Notifications struct {
	Webhooks []NotificationWebhook `yaml:"webhooks"`
	// Interval is how often the worker looks for due deliveries. Default 15s.
	Interval string `yaml:"interval"`
	// MaxAttempts is how many failed attempts mark a delivery failed.
	// Default 10. Backoff doubles from 30s up to 1h between attempts.
	MaxAttempts int `yaml:"max_attempts"`
}

// NotificationWebhook is one subscriber.
type NotificationWebhook struct {
	// Name is a stable identifier used in delivery state. Renaming a
	// subscriber starts its deliveries afresh.
	Name string `yaml:"name"`
	// URL must be https. The host is the only host the deliverer may reach
	// for this subscriber, and private, loopback and metadata addresses are
	// refused at connect time.
	URL string `yaml:"url"`
	// Secret is a reference such as env:AKF_NOTIFY_SECRET or
	// file:/run/secrets/notify, never the value.
	// It keys the HMAC-SHA256 signature.
	Secret string `yaml:"secret"`
}

var notifyName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// NotifySecretSchemes are the reference schemes a webhook secret may use.
func NotifySecretSchemes() []string { return []string{secretref.SchemeEnv, secretref.SchemeFile} }

// Enabled reports whether any webhook is configured.
func (n Notifications) Enabled() bool { return len(n.Webhooks) > 0 }

// Settings returns the interval and the attempt limit with defaults applied.
func (n Notifications) Settings() (time.Duration, int, error) {
	interval := 15 * time.Second
	if n.Interval != "" {
		d, err := time.ParseDuration(n.Interval)
		if err != nil || d < time.Second || d > time.Hour {
			return 0, 0, errors.New("notifications.interval must be a duration between 1s and 1h")
		}
		interval = d
	}
	attempts := n.MaxAttempts
	if attempts == 0 {
		attempts = 10
	}
	if attempts < 1 || attempts > 50 {
		return 0, 0, errors.New("notifications.max_attempts must be 1 to 50")
	}
	return interval, attempts, nil
}

// Validate checks the settings. It does not resolve secrets.
func (n Notifications) Validate() error {
	if _, _, err := n.Settings(); err != nil {
		return err
	}
	if len(n.Webhooks) > 20 {
		return errors.New("notifications allows at most 20 webhooks")
	}
	seen := map[string]bool{}
	for _, hook := range n.Webhooks {
		if !notifyName.MatchString(hook.Name) || seen[hook.Name] {
			return errors.New("notifications.webhooks names must be unique lowercase identifiers")
		}
		seen[hook.Name] = true
		if secretref.Validate(hook.Secret, NotifySecretSchemes()...) != nil {
			return fmt.Errorf("notifications.webhooks[%s].secret must be an env:NAME or file:/absolute/path reference", hook.Name)
		}
		u, err := url.Parse(hook.URL)
		if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Fragment != "" || strings.Contains(u.Host, "@") {
			return fmt.Errorf("notifications.webhooks[%s].url must be an https URL without credentials", hook.Name)
		}
	}
	return nil
}
