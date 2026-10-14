package forage_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"

	"github.com/pigfox/forage"
	"github.com/pigfox/forage/browser"
	"github.com/pigfox/forage/extract"
	"github.com/pigfox/forage/pace"
	"github.com/pigfox/forage/session"
)

// The README's minimal example. It compiles as part of the test suite and
// does not run, because it reaches a real site.
func Example() {
	client, err := forage.New(forage.Config{})
	if err != nil {
		log.Fatal(err)
	}
	res, err := client.Get(context.Background(), "https://example.com/")
	if errors.Is(err, forage.ErrHostBlocked) {
		log.Fatal(err) // the site said no; this client will not ask it again
	}
	if err != nil {
		log.Fatal(err) // no response at all, or robots.txt said no
	}
	fmt.Println(res.Status, res.Outcome, res.Identity.ID, len(res.Body))

	product := extract.Set{Fields: []extract.Field{
		{Name: "title", Required: true, Selectors: []extract.Selector{extract.Text("h1")}},
		{Name: "link", Selectors: []extract.Selector{extract.Attr("a", "href")}},
	}}
	rec, err := product.ExtractHTML(bytes.NewReader(res.Body))
	if errors.Is(err, extract.ErrMissingField) {
		log.Fatal(err) // the markup changed: fail loudly
	}
	fmt.Println(rec["title"], rec["link"])
}

// A fuller setup: your own User-Agent, several identities, a slower pace
// for one host, and headless Chrome for pages that need JavaScript. A host
// that blocks or challenges the client is not asked again.
func Example_configured() {
	if err := configured(context.Background()); err != nil {
		log.Fatal(err)
	}
}

func configured(ctx context.Context) error {
	pool, err := session.NewPool(session.Config{
		Size:     3, // direct connections; pass Proxies to spread over proxies
		Language: "en-GB",
		Timezone: "Europe/London",
	})
	if err != nil {
		return err
	}
	limiter := pace.NewLimiter(1, 1) // one request a second per host
	limiter.SetHost("slow.example", 0.2, 1)

	chrome, err := browser.New(browser.Options{})
	if err != nil {
		return err
	}
	defer chrome.Close()

	client, err := forage.New(forage.Config{
		UserAgent: "examplebot/1.0 (+mailto:ops@example.com)",
		Pool:      pool,
		Limiter:   limiter,
		Browser:   chrome,
		Retry:     pace.Policy{MaxAttempts: 4},
	})
	if err != nil {
		return err
	}
	res, err := client.Get(ctx, "https://example.com/app")
	var blocked *forage.BlockedError
	if errors.As(err, &blocked) {
		// The site said no. This client sends it nothing more; move on.
		fmt.Println("stopped at", blocked.Host, blocked.Outcome)
		return nil
	}
	if err != nil {
		return err
	}
	fmt.Println(res.Via, res.Outcome)
	return nil
}
