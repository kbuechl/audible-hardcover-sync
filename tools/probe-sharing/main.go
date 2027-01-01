// Command probe-sharing is a development tool, not part of sync-tool or
// its image. It looks, read-only, for the field that marks a book shared
// with an Audible kids profile, which Audible doesn't document. Give it a
// few ASINs you know you shared with a kids profile and it reports which
// library fields set those books apart from the rest. It only sends GET
// requests, and writes nothing to Audible, Hardcover, the database or the
// credentials file. Its report leaves out titles, URLs, IDs and dates.
//
//	DATA_DIR=/path/to/data CREDENTIALS_KEY=... go run ./tools/probe-sharing -asins B0XXXXXXX1,B0XXXXXXX2
//	DATA_DIR=/path/to/data go run ./tools/probe-sharing -titles "dune,ender's"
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
	opt, err := parseFlags(os.Args[1:])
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
	p := &prober{src: client, out: os.Stdout, pause: 300 * time.Millisecond}
	if err := p.run(context.Background(), opt); err != nil {
		fmt.Fprintln(os.Stderr, "probe failed:", err)
		os.Exit(1)
	}
}
