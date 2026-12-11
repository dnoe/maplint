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

## License

MIT
