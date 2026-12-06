package config_test

import (
	"strings"
	"testing"
	"time"
)

// Review escalation and release notifications are off unless configured, and
// a bad setting fails startup instead of silently defaulting.
func TestReviewAndNotificationsConfig(t *testing.T) {
	cfg, err := loadYAML(t, base)
	if err != nil {
		t.Fatal(err)
	}
	if d, err := cfg.Review.Escalation(); err != nil || d != 0 || cfg.Notifications.Enabled() {
		t.Fatalf("absent sections are on: %v %v %+v", d, err, cfg.Notifications)
	}
	on := base + "review:\n  escalate_after: 72h\n  reviewers: [alice]\n  team_reviewers: [knowledge-owners]\n" +
		"notifications:\n  webhooks:\n    - name: consumers\n      url: https://hooks.example.com/akf\n      secret: env:AKF_NOTIFY_SECRET\n"
	cfg, err = loadYAML(t, on)
	if err != nil {
		t.Fatal(err)
	}
	if d, _ := cfg.Review.Escalation(); d != 72*time.Hour || len(cfg.Review.Reviewers) != 1 {
		t.Fatalf("review %+v", cfg.Review)
	}
	interval, attempts, err := cfg.Notifications.Settings()
	if err != nil || !cfg.Notifications.Enabled() || interval != 15*time.Second || attempts != 10 {
		t.Fatalf("notifications %+v %v %v %v", cfg.Notifications, interval, attempts, err)
	}
	hook := func(url, secret string) string {
		return base + "notifications:\n  webhooks:\n    - name: a\n      url: " + url + "\n      secret: " + secret + "\n"
	}
	for name, tc := range map[string]struct{ body, want string }{
		"short deadline":        {base + "review:\n  escalate_after: 5m\n", "at least 1h"},
		"bad deadline":          {base + "review:\n  escalate_after: soon\n", "escalate_after"},
		"reviewers without sla": {base + "review:\n  reviewers: [alice]\n", "need review.escalate_after"},
		"bad login":             {base + "review:\n  escalate_after: 1h\n  reviewers: ['a b']\n", "logins"},
		"plain http":            {hook("http://hooks.example.com/x", "env:S"), "https"},
		"credentials in url":    {hook("https://u:p@hooks.example.com/x", "env:S"), "https"},
		"literal secret":        {hook("https://hooks.example.com/x", "hunter2"), "env:NAME"},
		"bad interval":          {hook("https://hooks.example.com/x", "env:S") + "  interval: 1ms\n", "interval"},
	} {
		if _, err := loadYAML(t, tc.body); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
