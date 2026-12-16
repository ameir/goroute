# Web Search, Web Fetch & Web Map

GoRoute ships three keyless web endpoints — **search**, **fetch**, and **map** —
in addition to the LLM gateway routes. They need **no API key and no dashboard
session**: `/v1/...` paths are exempt from dashboard auth, and the handlers do
not check virtual API keys. (If your client always sends
`Authorization: Bearer <key>`, that is fine too — it is simply ignored here.)

Every route is registered twice, once under `/v1/...` and once under
`/api/v1/...`; both forms behave identically.

| Endpoint | Method | Purpose |
| :--- | :--- | :--- |
| `/v1/search` | `GET`, `POST` | Multi-engine web search |
| `/v1/web/fetch` | `POST` | Fetch a URL and return cleaned readable text |
| `/v1/web/map` | `POST` | List the links on a page |

Default port: `8128` (examples below use `http://localhost:8128`).

---

## Search — `POST /v1/search`

### Request

| Field | Type | Required | Notes |
| :--- | :--- | :--- | :--- |
| `query` | string | yes | Search terms. Empty/missing on POST → HTTP 400 `query parameter is required`. |
| `provider` | string | no | Engine selection (see below). |
| `max_results` | int | no | Default `10`; values `<= 0` or `> 50` fall back to the default `10` (effective maximum `50`). |

```bash
curl -s -X POST http://localhost:8128/v1/search \
  -H "Content-Type: application/json" \
  -d '{"query":"opencode ai","max_results":3}'
```

### GET form

```bash
curl -s "http://localhost:8128/v1/search?q=opencode+ai&max_results=3"
```

Query parameters: `q` (or `query`), `max_results`, `provider` — same semantics
as the JSON fields.

### Response

```json
{
  "query": "opencode ai",
  "provider": "yahoo,yandex",
  "results": [
    {
      "title": "OpenCode — The AI coding agent built for the terminal",
      "url": "https://opencode.ai/",
      "snippet": "OpenCode is an open source AI coding agent…",
      "content": "…"
    }
  ],
  "total": 1
}
```

`provider` in the response lists, in engine-selection order, **only the engines
that actually contributed results** — e.g. `"yahoo"` if Yandex returned nothing,
or `"yahoo,yandex"` in the normal case. `total` is the number of results
returned (after ranking and the `max_results` cap).

### Engines

| `provider` value | Behaviour |
| :--- | :--- |
| omitted, `auto`, `all` | Default engine set: **`yahoo,yandex`** |
| `yahoo` / `yandex` / `bing` | That single engine |
| `yahoo,bing` (comma list) | Those engines, in the given order |

Any other name fails the request with HTTP 400:
`unknown provider "<name>" (want yahoo, yandex or bing)`.

How it works:

- Selected engines are queried **in parallel**, each with an **8-second
  timeout**.
- Yahoo and Yandex are fetched through GoRoute's uTLS browser-fingerprint
  transport (the same TLS impersonation used for the OpenCode free lane),
  because those engines block plain HTTP clients. Bing uses a plain client and
  is selectable, but is **not** in the default set: from datacenter IPs Bing
  returns largely irrelevant results for low-result queries.
- Results are merged, deduped by exact URL (first occurrence wins), then
  ranked ddgs-style: Wikipedia URLs first, then results whose **title and
  snippet both contain a query token**, then title-only, then snippet-only,
  then neither. Ranking is stable within each bucket, and the list is finally
  capped at `max_results`.

### Failure contract (loud errors, never an empty 200)

- **HTTP 400** — invalid JSON body; a GET with no `q`/`query`
  (`q parameter is required`); a POST with missing/empty `query`
  (`query parameter is required`); or an unknown `provider`.
- **HTTP 500** — every selected engine failed (the error message lists
  each engine's failure); or all engines returned no parsed results. Search
  never returns a successful-but-empty response.
- **Partial failure still succeeds** — if one engine fails and another returns
  results, you get the working engine's results, and GoRoute logs
  `[GoRoute] websearch: engine <name> failed: ...` for each failed engine.

No API keys or environment variables are required for search.

---

## Web Fetch — `POST /v1/web/fetch`

### Request

| Field | Type | Required | Notes |
| :--- | :--- | :--- | :--- |
| `url` | string | yes | Must be `http`/`https`. |
| `format` | string | no | `text` (default), `markdown`, or `html`. `text` and `markdown` return the same cleaned readable text; `html` returns the raw page HTML. |

(The request struct also accepts `include_metadata`, `depth`, and
`wait_for_selector` fields, but they are currently unused — don't rely on them.)

### Behaviour

Fetches the URL with a **15-second timeout** and a **2 MB** response-body cap,
extracts `<title>` and the meta description, converts the HTML to clean
readable text (stripping `script`/`style`/`svg`/`noscript` and other clutter),
and extracts outbound links.

### Response

```json
{
  "provider": "direct",
  "url": "https://example.com",
  "content": "Example Domain …",
  "links": ["https://www.iana.org/domains/example"],
  "metadata": {
    "title": "Example Domain",
    "description": "…",
    "statusCode": 200
  }
}
```

### Errors

HTTP 400 for an invalid body, a bad/missing URL, or a fetch failure.

```bash
curl -s -X POST http://localhost:8128/v1/web/fetch \
  -H "Content-Type: application/json" \
  -d '{"url":"https://example.com","format":"text"}'
```

---

## Web Map — `POST /v1/web/map`

### Request

| Field | Type | Required | Notes |
| :--- | :--- | :--- | :--- |
| `url` | string | yes | Page to list links from. |
| `limit` | int | no | Max links returned. Default `100`, maximum `1000`. |
| `search` | string | no | Substring filter — only links containing it are returned. |
| `includeSubdomains` | bool | no | Default: only same-host links. `true` skips the host filter entirely, so links to any host (subdomains and third parties) are returned. |
| `ignoreQueryParameters` | bool | no | Strip `?…` query strings from returned links. |

(The request struct also accepts a `sitemap` field, but it is unused: Web Map
does **not** crawl a sitemap. It fetches the page HTML and lists the links it
contains.)

### Response

```json
{"success": true, "links": ["https://example.com/docs", "https://example.com/blog"]}
```

`links` may be `null` when nothing matched. Errors return HTTP 400.

```bash
curl -s -X POST http://localhost:8128/v1/web/map \
  -H "Content-Type: application/json" \
  -d '{"url":"https://example.com","limit":20,"search":"docs"}'
```

---

## Using search from OpenCode

GoRoute's built-in `websearch` higher-level tool runs in the **client harness**
(OpenCode), not in the gateway. To make OpenCode's built-in `websearch` tool
use GoRoute instead of OpenCode's credit-based hosted search, install a small
local plugin that registers a `goroute` websearch provider backed by GoRoute's
`POST /v1/search`, then select it in `opencode.jsonc`:

1. Save `~/.config/opencode/plugins/goroute-search.js`:

```js
// GoRoute web search provider for OpenCode.
// Routes the built-in `websearch` tool to GoRoute's keyless search (/v1/search)
// instead of OpenCode's credit-based hosted search.
const SEARCH_URL = process.env.GOROUTE_SEARCH_URL ?? "http://localhost:8128/v1/search"

export default {
  id: "goroute-search",
  async setup(ctx) {
    await ctx.websearch.transform((editor) => {
      editor.add({
        id: "goroute",
        name: "GoRoute Search",
        async execute(input) {
          const res = await fetch(SEARCH_URL, {
            method: "POST",
            headers: { "content-type": "application/json" },
            body: JSON.stringify({ query: input.query, max_results: 5 }),
          })
          if (!res.ok) throw new Error("goroute search failed: " + res.status)
          const data = await res.json()
          return (data.results || []).map((r) => ({
            url: r.url,
            title: r.title,
            content: r.snippet,
            time: {},
          }))
        },
      })
      editor.default.set("goroute")
    })
  },
}
```

2. In `~/.config/opencode/opencode.jsonc` add `"websearch": { "provider": "goroute" }`
   (omitting the key also works — the plugin sets itself as the default).
3. Reload with `opencode reload`, then verify:

```bash
opencode api websearch.query --data '{"query":"opencode ai"}'
# → providerID: "goroute"
```

- `GOROUTE_SEARCH_URL` overrides the endpoint — e.g. point it at a remote
  GoRoute VPS: `http://<host>:8128/v1/search`.
- In OpenCode's config schema `websearch` is
  `false | { provider: "random" | "<id>" }`. Note that
  `"websearch": false` **disables** web search (it hides the tool; calling it
  then fails with `No tool named "websearch" is currently available`) — it
  does not enable it.
