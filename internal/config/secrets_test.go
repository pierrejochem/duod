package config

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

const oneApp = `
apps:
  - name: shop
    source: {repoURL: "%REPO%", webhookSecret: "${APP_HOOK}"}
    slots: {blue: {port: 18081}, green: {port: 18082}}
    proxy: {configFile: /tmp/x.conf}
`

func parse(t *testing.T, top, repo string) *Config {
	t.Helper()
	c, err := Parse([]byte(top + strings.Replace(oneApp, "%REPO%", repo, 1)))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestCheckAuth(t *testing.T) {
	t.Setenv("SET_TOKEN", "abc")
	t.Setenv("UNSET_TOKEN", "")
	for _, tc := range []struct {
		top string
		ok  bool
	}{
		{"", true}, // loopback by default, no token asked for
		{"listen: localhost:9800", true},
		{"listen: '[::1]:9800'", true},
		{"listen: 0.0.0.0:9800", false},
		{"listen: ':9800'", false},
		{"listen: 10.0.0.5:9800", false},
		{"listen: 0.0.0.0:9800\napiToken: ${SET_TOKEN}", true},
		{"apiToken: ${UNSET_TOKEN}", false}, // asked for a token, got none
	} {
		if err := parse(t, tc.top, "/repo").CheckAuth(); (err == nil) != tc.ok {
			t.Errorf("%q: err = %v, want ok=%v", tc.top, err, tc.ok)
		}
	}
}

func TestScrubEnvHidesSecretsFromChildProcesses(t *testing.T) {
	secrets := []string{"DUOD_TOKEN", "DUOD_WEBHOOK_SECRET", "MY_API", "MY_HOOK", "APP_HOOK", "GIT_PAT"}
	for _, n := range append(secrets, "KEEP_ME") {
		t.Setenv(n, "value-"+n)
	}
	c := parse(t, "apiToken: ${MY_API}\nwebhookSecret: $MY_HOOK", "https://x:${GIT_PAT}@example.com/repo.git")
	c.ScrubEnv()

	out, err := exec.Command("env").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range secrets {
		if strings.Contains(string(out), n+"=") {
			t.Errorf("child process still sees %s", n)
		}
	}
	if !strings.Contains(string(out), "KEEP_ME=") {
		t.Error("unrelated variables must be kept")
	}
	// the values stay usable inside duod
	if c.APIToken != "value-MY_API" || !strings.Contains(c.Apps[0].Source.RepoURL, "value-GIT_PAT") {
		t.Errorf("config lost its values: %q %q", c.APIToken, c.Apps[0].Source.RepoURL)
	}
}

func TestScrubEnvKeepsPathVariables(t *testing.T) {
	t.Setenv("REPO_ROOT", "/srv")
	parse(t, "", "${REPO_ROOT}/repo").ScrubEnv()
	if os.Getenv("REPO_ROOT") == "" {
		t.Error("a path variable is not a secret")
	}
}
