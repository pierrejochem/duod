package config

import (
	"strings"
	"testing"
)

func TestUnknownKeysAreRejected(t *testing.T) {
	_, err := Parse([]byte(`
reconcileIntervall: 5s
apps:
  - name: shop
    source: {repoURL: /repo, pollIntervall: 1m}
    strategy: {autoPromotonEnabled: true}
    proxy:
      type: traefik
      routes:
        - {name: web, port: 80, rule: x, x-note: nope}
`))
	if err == nil {
		t.Fatal("expected errors")
	}
	for _, want := range []string{"reconcileIntervall", "apps[0].source.pollIntervall", "apps[0].strategy.autoPromotonEnabled", "apps[0].proxy.routes[0].x-note"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %q in:\n%v", want, err)
		}
	}
}

func TestExtensionKeysAnchorsAndTLSStayAllowed(t *testing.T) {
	c, err := Parse([]byte(`
x-source: &source {repoURL: /repo, revision: stable}
apps:
  - name: shop
    source: {<<: *source, path: apps/shop}
    strategy: {postPromotionAnalysis: {url: "http://x", duration: 5s}}
    proxy:
      type: traefik
      routes:
        - {name: web, port: 80, rule: x, tls: {certResolver: le, anything: 1}}
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Apps[0].Source.Revision != "stable" {
		t.Fatalf("anchor lost: %+v", c.Apps[0].Source)
	}
}
