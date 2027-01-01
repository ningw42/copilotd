package reportcli_test

import (
	"go/build"
	"testing"
)

func TestReportCLIProductionImports(t *testing.T) {
	ctx := build.Default
	ctx.UseAllFiles = true // Check platform-specific sources even on other hosts.
	pkg, err := ctx.ImportDir(".", build.IgnoreVendor)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range pkg.Imports {
		switch path {
		case "net/http", "database/sql", "modernc.org/sqlite",
			"github.com/ningw42/copilotd/internal/usage/reporthttp",
			"github.com/ningw42/copilotd/internal/usage/sqlitestore":
			t.Errorf("forbidden production import %s; use Client", path)
		}
	}
}
