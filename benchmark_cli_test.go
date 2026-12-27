//go:build !windows

package main

// Whole-command benchmarks: process start to exit, the time a user waits.
// The test binary re-runs itself as the CLI through TestMain's
// tuiE2EChildMarker hook, against a local TLS server that plays the API.
// Unix-only because that hook lives in the Unix-only ai_tui_e2e_test.go.

import (
	"bytes"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

type benchmarkCLI struct {
	binary   string
	home     string
	config   string
	specHits atomic.Int64
}

func newBenchmarkCLI(b *testing.B) *benchmarkCLI {
	b.Helper()
	binary, err := os.Executable()
	if err != nil {
		b.Fatal(err)
	}
	home := b.TempDir()
	bench := &benchmarkCLI{binary: binary, home: home, config: filepath.Join(home, "config")}

	var report strings.Builder
	report.WriteString(`{"result":{"schema":[{"name":"service","type":"string"},{"name":"cost","type":"float"}],"rows":[`)
	for i := range 100 {
		if i > 0 {
			report.WriteByte(',')
		}
		fmt.Fprintf(&report, `["Service %d",%d.25]`, i, i)
	}
	report.WriteString("]}}")

	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		switch {
		case strings.HasPrefix(request.URL.Path, "/openapi"):
			bench.specHits.Add(1)
			writer.Header().Set("Content-Type", "application/yaml")
			_, _ = writer.Write(embeddedBetaSpec)
		case strings.HasSuffix(request.URL.Path, "/results"):
			writer.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(writer, report.String())
		default:
			http.NotFound(writer, request)
		}
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	server.StartTLS()
	b.Cleanup(server.Close)

	// ca_cert rather than "insecure": the catalog's own spec download honors
	// only the former.
	caCert := writeServerCAPEM(b, home, server)
	if err := os.MkdirAll(bench.config, 0o700); err != nil {
		b.Fatal(err)
	}
	apis := fmt.Sprintf(`{"dci":{"base":%q,"profiles":{"default":{}},"tls":{"ca_cert":%q}}}`, server.URL, caCert)
	if err := os.WriteFile(filepath.Join(bench.config, "apis.json"), []byte(apis), 0o600); err != nil {
		b.Fatal(err)
	}
	return bench
}

func (bench *benchmarkCLI) run(b *testing.B, cacheDir, want string, args []string) {
	b.Helper()
	command := exec.Command(bench.binary, args...)
	command.Dir = bench.home
	// From scratch, so no credentials or agent markers leak in. The dead
	// proxy blocks everything but loopback, which Go never proxies.
	command.Env = []string{
		"HOME=" + bench.home,
		"PATH=" + os.Getenv("PATH"),
		"TMPDIR=" + os.TempDir(),
		"DCI_CONFIG_DIR=" + bench.config,
		"DCI_CACHE_DIR=" + cacheDir,
		"DCI_API_KEY=benchmark-key",
		"DCI_NO_UPDATE_CHECK=1",
		"DCI_AGENT_MODE=0",
		"HTTP_PROXY=http://127.0.0.1:9",
		"HTTPS_PROXY=http://127.0.0.1:9",
		tuiE2EChildMarker + "=1",
	}
	output, err := command.CombinedOutput()
	if err != nil {
		b.Fatalf("dci %s: %v\n%.2000s", strings.Join(args, " "), err, output)
	}
	if !bytes.Contains(output, []byte(want)) {
		b.Fatalf("dci %s: output is missing %q\n%.2000s", strings.Join(args, " "), want, output)
	}
}

func BenchmarkCLI(b *testing.B) {
	bench := newBenchmarkCLI(b)
	rootHelp := []string{"--help"}
	commandHelp := []string{"get-report-results", "--help"}
	report := []string{"get-report-results", "operation-1", "--output", "table"}

	warmCache := b.TempDir()
	bench.run(b, warmCache, "get-report-results", commandHelp)

	for _, command := range []struct {
		name, want string
		args       []string
		// The catalog commands download the spec on every run, even with a
		// warm cache.
		alwaysFetchesSpec bool
		// cold gives every iteration an empty cache.
		cold bool
	}{
		{name: "version", want: "version", args: []string{"version"}},
		{name: "help", want: "Usage", args: rootHelp},
		{name: "command-help/warm", want: "get-report-results", args: commandHelp},
		{name: "completion", want: "get-report-results", args: []string{"__complete", "dci", "get-"}},
		{name: "report/warm", want: "Service 99", args: report},
		{name: "catalog", want: "get-report-results", args: []string{"commands", "--json"}, alwaysFetchesSpec: true},
		{name: "search", want: "cancel-report-operation", args: []string{"commands", "--search", "cancel a running report"}, alwaysFetchesSpec: true},
		{name: "command-help/cold", want: "get-report-results", args: commandHelp, cold: true},
		{name: "report/cold", want: "Service 99", args: report, cold: true},
	} {
		b.Run(command.name, func(b *testing.B) {
			before := bench.specHits.Load()
			for b.Loop() {
				cache := warmCache
				if command.cold {
					b.StopTimer()
					var err error
					if cache, err = os.MkdirTemp(bench.home, "cold-*"); err != nil {
						b.Fatal(err)
					}
					b.StartTimer()
				}
				bench.run(b, cache, command.want, command.args)
			}
			if fetched := bench.specHits.Load() - before; fetched > 0 && !command.alwaysFetchesSpec && !command.cold {
				b.Fatalf("%d spec requests with a warm cache, want none", fetched)
			}
		})
	}

}
