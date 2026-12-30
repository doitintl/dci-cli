package main

import (
	"encoding/base64"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/rest-sh/restish/cli"
	"github.com/spf13/viper"
)

// Spec and help refreshes write cli.Cache to disk, so a key that reached it
// would replace the saved browser session.
func TestAPIKeyAppliesWithoutReplacingCachedOAuth(t *testing.T) {
	keyFile := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(keyFile, []byte("fixture-key\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string][2]string{
		apiKeyEnvName:     {"fixture-key", ""},
		apiKeyFileEnvName: {"", keyFile},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(apiKeyEnvName, env[0])
			t.Setenv(apiKeyFileEnvName, env[1])
			previous := cli.Cache
			t.Cleanup(func() { cli.Cache = previous })
			cli.Cache = viper.New()
			cli.Cache.Set("dci:default.token", "fixture-cached-oauth")
			cli.Cache.Set("dci:default.refresh", "fixture-oauth-refresh")

			req, err := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := (&authorizationCodeHandler{}).OnRequest(req, "dci:default", nil); err != nil {
				t.Fatal(err)
			}
			if req.Header.Get("Authorization") != "Bearer fixture-key" {
				t.Fatal("request did not use the API key")
			}
			if cli.Cache.GetString("dci:default.token") != "fixture-cached-oauth" ||
				cli.Cache.GetString("dci:default.refresh") != "fixture-oauth-refresh" {
				t.Fatal("the API key changed the persistent OAuth cache state")
			}
		})
	}
}

func TestCachedTokenClaimsPreferTheAPIKey(t *testing.T) {
	token := func(email string) string {
		return "h." + base64.RawURLEncoding.EncodeToString([]byte(`{"email":"`+email+`"}`)) + ".s"
	}
	previous := cli.Cache
	t.Cleanup(func() { cli.Cache = previous })
	cli.Cache = viper.New()
	cli.Cache.Set("dci:default.token", token("session@example.com"))
	t.Setenv(apiKeyEnvName, token("key@example.com"))
	if claims, ok := cachedTokenClaims(); !ok || claims.Email != "key@example.com" {
		t.Fatalf("claims = %+v, want those of the API key that requests use", claims)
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
