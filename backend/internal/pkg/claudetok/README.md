# Claude offline tokenizer

This package ports ctok 1.4.0 by Sander Land, commit
`07b303129759284e2cc13369453b69aeb569a278` from
https://github.com/sanderland/ctok, under the MIT license in
[LICENSE](LICENSE). The vocabulary was reduced to the pieces and byte prefixes
needed for counting and is embedded in compressed form. The Go implementation
uses compact reverse tries, generated Unicode property tables, and lazy loading.

The files in `testdata` include ctok's published corpora and recorded counts,
plus supplementary cases generated using ctok 1.4.0. Their provenance is
covered by ctok's license and the respective source corpora as described by
ctok. The `v5` recorded values correspond to Claude Opus 5 and the v4.8 family.

`CountText` returns ctok's content component, which retains ctok's
frame-dependent leading-space, boundary, and trailing-newline behavior.
`CountMessage` adds the family message overhead.

The `v5` observations differ from ctok 1.4.0 on 18 Rosetta documents. The
`testdata/v5_ctok_deltas.json` file records Python's positive differences from
the observed values. The corpus test also reproduces these observations by
trimming trailing ASCII whitespace on Opus 5 user input before counting.

Local estimates select a single vocabulary with `FamilyForModel`. Unknown
Claude versions use v4.8. `MessageRulesForModel` exposes the text correction
by role and the observed single-message frame. Opus, Sonnet and Haiku 5.5
and Fable 5.1 add two tokens to the v4.8 frame.

The Unicode property table follows Python 3.11 Unicode 14.0 category data and
`regex` 2026.12.2 Alphabetic and Mark properties. NFC uses Go's x/text Unicode
normalization tables. Unicode version differences can affect arbitrary input.
