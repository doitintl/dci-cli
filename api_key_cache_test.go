package main

import (
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/rest-sh/restish/cli"
	"github.com/spf13/viper"
)

func TestAPIKeyFileAppliesWithoutReplacingCachedOAuth(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte("fixture-file-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(apiKeyEnvName, "")
	t.Setenv(apiKeyFileEnvName, keyFile)
	previous := cli.Cache
	t.Cleanup(func() { cli.Cache = previous })
	cli.Cache = viper.New()
	cli.Cache.Set("dci:default.token", "fixture-cached-oauth")
	cli.Cache.Set("dci:default.refresh", "fixture-oauth-refresh")
	applyAPIKeyAuth()

	req, err := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := (&authorizationCodeHandler{}).OnRequest(req, "dci:default", nil); err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("Authorization") != "Bearer fixture-file-key" {
		t.Fatal("request did not use the key file")
	}
	if cli.Cache.GetString("dci:default.token") != "fixture-cached-oauth" ||
		cli.Cache.GetString("dci:default.refresh") != "fixture-oauth-refresh" {
		t.Fatal("the key file changed the persistent OAuth cache state")
	}
}

func TestAPIKeyFailureDoesNotExemptCancelledHelp(t *testing.T) {
	for _, args := range [][]string{
		{"dci", "status", "--help", "--help=false"},
		{"dci", "status", "-h", "-h=false"},
		{"dci", "status", "--", "--help"},
	} {
		if got := apiKeyFailureExemption(args); got != apiKeyNotExempt {
			t.Errorf("%v was exempted despite not being an unambiguous help invocation", args)
		}
	}
}
