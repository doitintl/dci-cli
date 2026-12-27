package main

// In-process benchmarks for the CLI's data path: rendering, report
// transforms, name matching, pagination, and the command catalog. Everything
// is synthetic and offline. Whole-command timings live in
// benchmark_cli_test.go; bench/compare.sh compares both between revisions.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/rest-sh/restish/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

var benchmarkSizes = []int{100, 1000, 10000}

// benchmarkSettingKeys are the settings the render and transform paths read
// or write. The pivot stores its own column list in table-columns, which the
// next run would mistake for a user selection, so these are reset between
// iterations as well as at the end.
var benchmarkSettingKeys = []string{
	"rsh-output-format", "table-width", "table-mode", "table-max-col-width",
	"table-columns", "table-columns-auto", "table-color", "heatmap", "chart",
	"pivot-rows", "flat-rows", "pivot-active", "pivot-total-rows",
	"money-columns", "report-hourly", "report-currency", "max-rows",
}

func applyBenchmarkSettings(settings map[string]any) {
	for _, key := range benchmarkSettingKeys {
		viper.Set(key, settings[key])
	}
}

func useBenchmarkSettings(b *testing.B, settings map[string]any) {
	b.Helper()
	previous := make(map[string]any, len(benchmarkSettingKeys))
	for _, key := range benchmarkSettingKeys {
		previous[key] = viper.Get(key)
	}
	oldAgentMode := agentMode
	agentMode = false
	b.Cleanup(func() {
		agentMode = oldAgentMode
		applyBenchmarkSettings(previous)
	})
	applyBenchmarkSettings(settings)
}

func benchmarkListBody(count int) map[string]any {
	rows := make([]any, count)
	for i := range rows {
		rows[i] = map[string]any{
			"id":         fmt.Sprintf("budget-%06d", i),
			"name":       fmt.Sprintf("Synthetic budget %d", i),
			"amount":     float64(i) * 1.37,
			"currency":   "USD",
			"createTime": float64(1788220800000 + i*60000),
			"owner":      "user@example.com",
		}
	}
	return map[string]any{"rowCount": float64(count), "budgets": rows}
}

// benchmarkReportJSON is a monthly cost report: twelve months per service, in
// reverse order so the transform's sort has work to do.
func benchmarkReportJSON(b *testing.B, count int) []byte {
	b.Helper()
	rows := make([]any, count)
	for i := range rows {
		reversed := count - 1 - i
		rows[i] = []any{
			fmt.Sprintf("service-%05d", reversed/12),
			"2026",
			fmt.Sprintf("%02d", reversed%12+1),
			float64(reversed) + 0.25,
		}
	}
	data, err := json.Marshal(map[string]any{"result": map[string]any{
		"schema": []any{
			map[string]any{"name": "service_description", "type": "string"},
			map[string]any{"name": "year", "type": "string"},
			map[string]any{"name": "month", "type": "string"},
			map[string]any{"name": "cost", "type": "float"},
		},
		"rows": rows,
	}})
	if err != nil {
		b.Fatal(err)
	}
	return data
}

func BenchmarkRender(b *testing.B) {
	formats := []struct {
		name    string
		marshal func(any) ([]byte, error)
	}{
		{"table", dciTableContentType{}.Marshal},
		{"toon", dciToonContentType{}.Marshal},
		{"csv", dciCSVContentType{}.Marshal},
	}
	for _, format := range formats {
		for _, size := range benchmarkSizes {
			b.Run(fmt.Sprintf("%s/rows=%d", format.name, size), func(b *testing.B) {
				useBenchmarkSettings(b, map[string]any{"rsh-output-format": format.name, "table-width": 160})
				body := benchmarkListBody(size)
				out, err := format.marshal(body)
				if err != nil {
					b.Fatal(err)
				}
				if last := fmt.Sprintf("budget-%06d", size-1); !bytes.Contains(out, []byte(last)) {
					b.Fatalf("output is missing the last row %q", last)
				}
				b.ReportAllocs()
				for b.Loop() {
					if _, err := format.marshal(body); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}

func BenchmarkTransformReport(b *testing.B) {
	for _, view := range []struct {
		name, format string
		pivots       bool
	}{
		{"flat", "json", false},
		{"pivot", "table", true},
	} {
		for _, size := range benchmarkSizes {
			b.Run(fmt.Sprintf("%s/rows=%d", view.name, size), func(b *testing.B) {
				settings := map[string]any{"rsh-output-format": view.format, "table-width": 160}
				useBenchmarkSettings(b, settings)
				data := benchmarkReportJSON(b, size)
				// The transform sorts and rewrites the body in place, so each
				// iteration needs its own copy.
				decode := func() any {
					var body any
					if err := json.Unmarshal(data, &body); err != nil {
						b.Fatal(err)
					}
					return body
				}
				transformSuccessBody(decode())
				if got := viper.GetBool("pivot-active"); got != view.pivots {
					b.Fatalf("pivot-active = %v, want %v", got, view.pivots)
				}
				b.ReportAllocs()
				for b.Loop() {
					b.StopTimer()
					body := decode()
					applyBenchmarkSettings(settings)
					b.StartTimer()
					transformSuccessBody(body)
				}
			})
		}
	}
}

func BenchmarkMatchNames(b *testing.B) {
	for _, lookup := range []struct{ name, input string }{
		{"exact", "Monthly report 57"},
		{"fuzzy", "Montly reprt 57"},
	} {
		for _, size := range benchmarkSizes {
			b.Run(fmt.Sprintf("%s/names=%d", lookup.name, size), func(b *testing.B) {
				entries := make([]nameCacheEntry, size)
				for i := range entries {
					entries[i] = nameCacheEntry{ID: fmt.Sprintf("report-%06d", i), Name: fmt.Sprintf("Monthly report %d", i)}
				}
				matches := matchNameCandidates(lookup.input, entries)
				if len(matches) != 1 || matches[0].ID != "report-000057" {
					b.Fatalf("matches = %v, want only report-000057", matches)
				}
				b.ReportAllocs()
				for b.Loop() {
					matchNameCandidates(lookup.input, entries)
				}
			})
		}
	}
}

func BenchmarkPaginate(b *testing.B) {
	const rowsPerPage = 100
	for _, pageCount := range []int{1, 10, allPagesMaxPages} {
		b.Run(fmt.Sprintf("json/pages=%d", pageCount), func(b *testing.B) {
			b.Setenv("DCI_API_BASE_URL", "https://api.doit.com")
			activateAllPages(b, 0)
			pages := make([]string, pageCount)
			for i := range pages {
				body := benchmarkListBody(rowsPerPage)
				if i < pageCount-1 {
					body["pageToken"] = fmt.Sprintf("page-%d", i+2)
				}
				data, err := json.Marshal(body)
				if err != nil {
					b.Fatal(err)
				}
				pages[i] = string(data)
			}
			request := apiGetRequest(b)
			fetch := func() []byte {
				transport := paginatingTransport{next: &scriptedTransport{responses: pages}}
				response, err := transport.RoundTrip(request)
				if err != nil {
					b.Fatal(err)
				}
				body, err := io.ReadAll(response.Body)
				if err != nil {
					b.Fatal(err)
				}
				return body
			}
			var merged struct {
				Budgets []any `json:"budgets"`
			}
			if err := json.Unmarshal(fetch(), &merged); err != nil {
				b.Fatal(err)
			}
			if want := pageCount * rowsPerPage; len(merged.Budgets) != want {
				b.Fatalf("merged rows = %d, want %d", len(merged.Budgets), want)
			}
			b.ReportAllocs()
			for b.Loop() {
				fetch()
			}
		})
	}

	b.Run("csv/pages=10", func(b *testing.B) {
		const csvRows = 1000
		pages := make([][]byte, 10)
		for page := range pages {
			var out strings.Builder
			// A page-specific column makes the header union do real work.
			fmt.Fprintf(&out, "id,service,cost,label_%d\n", page)
			for row := range csvRows {
				fmt.Fprintf(&out, "event-%d-%d,service-%d,%d.25,value\n", page, row, row%20, row)
			}
			pages[page] = []byte(out.String())
		}
		if _, rows, err := mergeCSVExportPages(pages); err != nil || rows != len(pages)*csvRows {
			b.Fatalf("merged rows = %d, err = %v", rows, err)
		}
		b.ReportAllocs()
		for b.Loop() {
			if _, _, err := mergeCSVExportPages(pages); err != nil {
				b.Fatal(err)
			}
		}
	})
}

// BenchmarkCatalog runs on the embedded beta spec, which is far smaller than
// the production one: it catches code regressions, not growth of the API.
func BenchmarkCatalog(b *testing.B) {
	b.Setenv("DCI_API_BASE_URL", "https://api.doit.com")
	oldRoot := cli.Root
	cli.Root = &cobra.Command{Use: "dci"}
	b.Cleanup(func() { cli.Root = oldRoot })

	api, err := loadBetaAPI()
	if err != nil {
		b.Fatal(err)
	}
	catalog := buildCommandCatalog(api)
	const query = "cancel a running report"
	results, err := searchCommandCatalog(catalog.Commands, query, commandSearchDefaultLimit)
	if err != nil || len(results) == 0 {
		b.Fatalf("search results = %v, err = %v", results, err)
	}

	b.Run("parse-spec", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := loadBetaAPI(); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("build", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			buildCommandCatalog(api)
		}
	})
	b.Run("search", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := searchCommandCatalog(catalog.Commands, query, commandSearchDefaultLimit); err != nil {
				b.Fatal(err)
			}
		}
	})
}
