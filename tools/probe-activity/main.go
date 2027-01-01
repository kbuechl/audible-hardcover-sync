// Command probe-activity is a development tool, not part of sync-tool or
// its image. It checks, read-only, what Audible's last-positions endpoint
// returns for a real library: whether in-progress books have a
// last-listened time, its format, how many fall after a sample start
// date, and how far the position drifts from Audible's percent. It writes
// nothing to Audible, Hardcover, the database or the credentials file.
//
//	DATA_DIR=/path/to/data CREDENTIALS_KEY=... go run ./tools/probe-activity -since 2026-10-01
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	audiblesdk "github.com/mstrhakr/go-audible"

	"github.com/kbuechl/audible-hardcover-sync/internal/audible"
	"github.com/kbuechl/audible-hardcover-sync/internal/config"
)

func main() {
	opt, err := parseProbeFlags(os.Args[1:], time.Now())
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	client := audible.New(audiblesdk.MarketplaceUS)
	client.SetCredentialsKey(os.Getenv("CREDENTIALS_KEY"))
	if err := client.LoadCredentialsFile(config.CredentialsPath()); err != nil {
		fmt.Fprintln(os.Stderr, "probe failed:", err)
		os.Exit(1)
	}
	if err := runProbeActivity(context.Background(), client, opt, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "probe failed:", err)
		os.Exit(1)
	}
}
