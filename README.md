# forage

A reusable scraping engine for Go. Forage fetches pages the way a careful
browser user would, and tells you what it got. Parsing a particular site is
up to the application that imports it.

- **Browser-grade HTTP.** The TLS handshake is done with
  [uTLS](https://github.com/refraction-networking/utls), so the ClientHello
  matches Chrome, Firefox or Safari, and each request carries the headers
  that browser sends. HTTP/2 is used when the server offers it. Bodies
  compressed with gzip, deflate, Brotli or zstd are decoded. Each request
  can name its own proxy (http or socks5).
- **Headless Chrome fallback.** Pages that need JavaScript are rendered with
  [chromedp](https://github.com/chromedp/chromedp). The browser implements
  the same `Fetcher` interface as the HTTP client, so callers never need to
  know which path ran.
- **Identities with health scores.** Each identity in a pool is a proxy, a
  browser profile, a cookie jar, a language and a timezone. Each block puts
  that identity on a cooldown that doubles every time. After N blocks in a
  row it is retired. With no proxies, the pool uses direct connections.
- **Pacing.** Each host gets its own token bucket. Retries use jittered
  exponential backoff and honor `Retry-After`. 429s, 5xx responses, network
  errors and blocks are retried; a 404 never is. robots.txt is checked by
  default.
- **Detection.** Every page is classified as ok, blocked, captcha or empty.
  Generic detectors are built in, and you add your own.
- **Extraction that fails loudly.** Each field lists selectors, best first,
  and later ones are fallbacks. When no selector matches a required field,
  you get a typed error that names the field, not a record full of empty
  strings.
- **A job queue.** It runs in memory, or in Postgres with
  `FOR UPDATE SKIP LOCKED`, attempt counts and dead-lettering.
- **Metrics hooks.** Requests, blocks, captchas and parse failures are
  counted per host and per identity.

Go only. Forage's own code reads no environment variables and no files.
Proxies, credentials and all other settings are passed in code. In
particular, the HTTP client ignores `HTTP_PROXY` and similar variables.

## Install

```sh
go get github.com/pigfox/forage@v0.1.0
```

Requires Go 1.27. Chrome or Chromium is needed only if you use the `browser`
package.

## Minimal example

```go
client, err := forage.New(forage.Config{})
if err != nil {
	log.Fatal(err)
}
res, err := client.Get(context.Background(), "https://example.com/")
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
```

With the zero `Config` you get one direct Chrome-profile identity, one
request per second per host, three attempts, the robots.txt check and the
generic detectors. `Get` returns a `Result` whenever any attempt got a
response, including a blocked one, so check `Outcome` and `Status`. It
returns an error only when no attempt got a response, when robots.txt
forbids the URL, or when the context ends.

`example_test.go` has a fuller setup: an identity pool, a slower pace for one
host, and Chrome used both for JavaScript pages and as a second try after a
block. Both examples are compiled by `go test`.

## Packages

| Package   | What it does |
|-----------|--------------|
| `forage`  | `Client`: identity, robots.txt, pacing, fetch, detect, retry, browser fallback, metrics |
| `fetch`   | HTTP client with uTLS fingerprints, browser header profiles, HTTP/2, cookie jars, proxies, decoding |
| `browser` | Headless Chrome behind the same `fetch.Fetcher` interface |
| `session` | Identity pool with health scores, cooldowns and retirement |
| `pace`    | Per-host token buckets, backoff, retry policy, robots.txt |
| `detect`  | `Detector` interface and the generic ok / blocked / captcha / empty detectors |
| `extract` | goquery selector sets with ordered fallbacks and required-field errors |
| `queue`   | `Queue` interface with in-memory and Postgres implementations |
| `metrics` | `Hook` interface, plus no-op and in-memory implementations |

The subpackages can be used on their own. The root package does not import
`browser`, so a program that never renders JavaScript does not link
chromedp.

### Site-specific detection

```go
myDetector := detect.Chain{
	detect.Func(func(p detect.Page) detect.Outcome {
		if bytes.Contains(p.Body, []byte(`id="geo-blocked"`)) {
			return detect.Blocked
		}
		return detect.OK
	}),
	detect.Default(),
}
client, _ := forage.New(forage.Config{Detector: myDetector})
```

### Postgres queue

```go
pool, _ := pgxpool.New(ctx, dsn)
q, _ := queue.NewPostgres(pool, queue.PostgresOptions{})
_ = q.Migrate(ctx) // creates forage_jobs if it does not exist

id, _ := q.Enqueue(ctx, queue.Job{URL: "https://example.com/item/1"})
job, err := q.Dequeue(ctx) // queue.ErrEmpty when nothing is ready
// ... fetch job.URL ...
dead, err := q.Fail(ctx, job, err, time.Minute) // or q.Complete(ctx, job)
```

A worker that stalls past its lease loses the job to another worker. Its
late `Complete` or `Fail` then returns `queue.ErrLeaseLost`, so it cannot
overwrite the other worker's result.

## What it does not do

- It does not solve captchas. It detects them, backs off and changes
  identity.
- The header profiles match each browser's header values, but Go's HTTP
  stack sends headers in its own order. The HTTP/2 SETTINGS frame is Go's,
  not the browser's. Sites that fingerprint either will still tell the
  difference.
- The built-in profiles are snapshots of one browser version each. Build your
  own `fetch.Profile` when you need another.

## Tests

```sh
./scripts/test.sh
```

This runs `go vet` and then every test with `-race`, showing coverage per
package. If Docker is available, it starts a throwaway `postgres:16-alpine`
for the queue tests and removes it on exit. The browser tests run when Chrome
or Chromium is installed. CI runs `go test -short`, which skips both groups
and runs the rest. With the full suite, every package is at 100% statement
coverage.

## Responsible use

You are responsible for how you use this library. Follow each site's terms
of service and its robots.txt, keep your request rate low, and respect the
law where you and the site operate. The robots.txt check is on by default
and the default rate is one request per second per host. Turning either off
is your decision, and so is the responsibility that comes with it.

## License

MIT. See [LICENSE](LICENSE).
