# `maplint`

Zero-float, deterministic **webhook schema mapper, `1 → N` envelope splitter, crosswalk validator, multi-format renderer (`json`, `ndjson`, `csv`, `tsv`, `fixed_width`, `xml`, `form`), and MCP server** — the open-source MIT engine and local CI fixture runner behind **[`maphook.dev`](https://maphook.dev)**.

## Highlights

- **Output-Shaped Configuration (JSON, JSONC, or YAML):** Templates look like the exact payload your downstream ERP or warehouse expects, interpolating `${...}` expressions while preserving native JSON types (`number`, `bool`, `null`, `array`, `object`) on whole-value expressions.
- **Zero `float64` Anywhere:** Enforced at the Go AST level (`nofloat_test.go`). All comparisons, currency scaling (`dec_to_cents`, `cents_to_dec`, `to_minor`), and arithmetic (`dec_add`, `dec_sub`, `dec_mul`, `dec_div`, `dec_round`, `dec_fmt`) execute on bounded `*big.Rat` rationals with explicit rounding (`half_up`, `half_even`, `floor`, `ceil`, `trunc`).
- **6 Built-In Output Formats:** `json`, `ndjson`, `csv` (configurable delimiter `,` / `|` / `;` / `\t` and `crlf` line endings), `fixed_width` (with `header_columns`, detail `columns`, `trailer_columns` + `$row_count`, alignment, padding, and overflow safety), `xml` (`@attr` attributes, `#text`, deterministic tag order), and `form` (`application/x-www-form-urlencoded`).
- **Tier 1 & Tier 2 Crosswalk Lookups:** Inline route `maps` and shared dictionary catalogs with scalar or structured object rows and explicit miss policies (`lookup`, `lookup_or`, `lookup_pass`).
- **`1 → N` Envelope Splitting & `switch` + `tee` Routing:** Burst multi-transaction EDI/batch envelopes via `split: "$.transactions[*]"` (rebinding `$` to each item while `$root` preserves the outer envelope) and dispatch to primary + best-effort `tee` targets with dynamically computed `X-Hook-Dedupe-Key` and `X-Hook-Ordering-Key` headers.

## CLI Quickstart

```sh
# Validate a mapping program (JSON, JSONC, or YAML)
maplint validate order-map.yaml

# Evaluate against a sample webhook event locally
maplint eval --map order-map.yaml --in sample-x12-850.json --raw

# Run a golden fixture test suite in CI
maplint test conformance-suite.yaml

# Run as a stdio Model Context Protocol (MCP) server
maplint mcp
```

## GitHub Action (Offline CI/CD)

Validate mapping programs and run golden fixture suites directly in pull requests — **100% offline** in the GitHub runner using a SHA-256 verified static binary (no API keys, no network egress, zero payload data leaves your runner).

```yaml
name: Validate MapHook Programs
on: [pull_request]

jobs:
  maplint:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v4

      - name: Validate mapping programs
        uses: dnoe/maplint@v0
        with:
          files: "mappings/**/*.yaml"
          command: validate

      - name: Run golden fixture test suites
        uses: dnoe/maplint@v0
        with:
          files: "tests/suites/*.yaml"
          command: test
```

Failed files emit inline GitHub PR `::error file=...::` annotations and a Markdown status table in the Job Summary (`GITHUB_STEP_SUMMARY`).

| Input | Default | Description |
| --- | --- | --- |
| `files` | *(required)* | Newline- or space-separated file paths, directories, or glob patterns. |
| `command` | `validate` | Subcommand to run: `validate` (mapping programs) or `test` (golden fixture suites). |
| `require-target-url` | `false` | Require `target_url` on every output (applies when `command: validate`). |
| `extra-args` | `""` | Additional CLI flags passed to `maplint`. |
| `version` | `latest` | Release tag (e.g. `v0.1.0`), `latest`, or `source`. |

**Outputs:** `checked` (number of files evaluated) and `failed` (number of failing files).

## Offline CLI & Action vs. Hosted Production API

| Capability | `maplint` (MIT CLI / Action / MCP, `$0`) | [`maphook.dev`](https://maphook.dev) Hosted Production API |
| --- | --- | --- |
| Best for | Offline mapping validation, local `eval`, golden fixture CI gates, and AI agent MCP tooling | Managed production webhook ingestion, live schema mapping, `1 → N` fan-out, and downstream delivery |
| Execution | 100% local / in-runner static binary (zero egress) | Managed edge ingress with HMAC verification, versioned mapping routes, and Tier 2 shared crosswalk dictionaries |
| Observability & Replay | Local stdout / JSON / GitHub Job Summary | Live dispatch traces, dead-letter inspection, and instant rollback across route revisions |

## Composable Webhook Pipeline & Related Tools

`maplint` / [`maphook.dev`](https://maphook.dev) is designed to compose cleanly with companion webhook pipeline mix-ins:

- **Filter & Deduplicate:** [`sievehook.dev`](https://sievehook.dev) / [`sievelint`](https://github.com/dnoe/sievelint) — zero-float webhook filter AST evaluation and composite JSONPath deduplication.
- **Durable Delivery & Replay:** [`spoolhook.dev`](https://spoolhook.dev) / `spoolctl` — durable webhook queuing, exponential backoff, and dead-letter replay.

Part of the [`isomerica.net`](https://isomerica.net) suite of deterministic protocol & document parsers:

- **Supply Chain & EDI:** [`x12hook.dev`](https://x12hook.dev) · [`edifacthook.dev`](https://edifacthook.dev) · [`cxmlhook.dev`](https://cxmlhook.dev) · [`cargohook.dev`](https://cargohook.dev) · [`as2hook.dev`](https://as2hook.dev)
- **Treasury, Legal & E-Invoicing:** [`record88.dev`](https://record88.dev) · [`ledeshook.dev`](https://ledeshook.dev) · [`zughook.dev`](https://zughook.dev)
- **Project Controls & EV Charging:** [`xerhook.dev`](https://xerhook.dev) · [`ocpphook.dev`](https://ocpphook.dev)

## License

MIT
