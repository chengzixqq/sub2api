# Local token estimation

The gateway uses local counts when a billable attempt lacks usable upstream counters, and on supported local token-count endpoints. The model declaration observed on the upstream attempt takes precedence over the model sent to that upstream. The billing price, multiplier, discounts and reconciliation between upstream usage reports have independent inputs.

## Estimator inventory

| Entry points and helpers | Consumer | Model and estimator |
|---|---|---|
| `StreamOutputMeter.SnapshotForModel`, `countStreamPrefix`, `estimateWSTurnOutput` | HTTP and WebSocket settlement | Interrupted attempts count all upstream text, thinking, refusal and tool argument deltas, including buffered frames and frames drained after a client disconnect. Each nonempty upstream content event contributes a floor of one token. An accepted attempt with zero observed content and no reported usage meters zero, and settlement applies its one-token minimum. OpenAI successful-response eligibility uses client delivery flags. Its separate WebSocket turn estimate counts content from successful downstream writes. |
| `EstimateFailurePromptTokensForModel`, `estimateClaudePrompt`, `estimateChatPrompt`, `estimateRoutedResponses` | Failure billing and missing-usage settlement | The envelope selects the parser. Claude uses ctok. OpenAI uses the mapped encoding and the existing Responses item and part overheads. Other OpenAI-compatible providers retain the o200k proxy for structured input. |
| `estimateGeminiTextParts`, `estimateClaudeGeminiPrompt`, `estimateFallbackTextWith` | Failure billing | Native Gemini text parts and unparseable envelopes use the calibrated lexical estimator. Mapped Claude and OpenAI models use ctok and tiktoken for native Gemini input, respectively. Raw-text fallback strips long inline base64 runs first. Known Claude and OpenAI model routes count the surviving fallback text with their local vocabulary. |
| `estimateAnthropicCountTokensLocally`, `estimatePreparedInputTokens`, `estimateClaudeResponses` | Client `messages/count_tokens` and `responses/input_tokens` | Claude uses ctok on the original Anthropic envelope when available. Other models retain the existing Responses estimator. |
| `EstimateGrokCountTokens`, `estimateAnthropicWithTiktoken`, `estimateOpenAIInputTokens`, `estimateOpenAIInputTokensForInput[Items]`, `estimateOpenAIInputImageText` | Client count endpoint and structured failure billing | Anthropic-to-Responses conversion, text vocabulary counts and existing item/part overheads. The Grok-only endpoint has no selected account and retains its existing count. |
| `estimateGeminiCountTokens[ForModel]`, `estimateTokensForText` | Client native Gemini `countTokens` | Mapped Claude can use ctok. Gemini retains its existing text-parts estimator. The Antigravity native placeholder still returns zero on other routes. |
| `estimateProbeTextTokens`, `EstimateFailurePromptTokens`, `estimateFallbackText` | Synthetic health-check billing | Arithmetic challenge text and model-free Gemini probe envelopes retain the original text estimator. |
| `tokenInflightEstimate`, `tokenCounts`, `EstimateInflightReservationCost` | In-flight quota reservation | Configured input/output caps, body bytes divided by four and the output limit. Independent of the upstream vocabulary. |
| `writeWebSearchStreamResponse`, `writeWebSearchNonStreamResponse` | Client response usage in search emulation | Summary bytes divided by four. The upstream is a search service, and the returned billing result has empty token usage. |
| `sendMockInterceptStream`, `sendMockInterceptResponse` | Client warmup and probe response usage | Fixed synthetic usage fields. The intercept has no upstream inference attempt. |
| `openAIBinaryBodyEndpointPromptTokens` | Binary or multipart failure routes | Returns zero. A route that explicitly extracts a text prompt can estimate the prompt separately. |

`claudetok.CountText` is the content component. `CountMessage` includes one family frame. `CountTextMax` remains available for callers explicitly asking for a maximum. Billing selects one family with `FamilyForModel`. `GetEstimatedCost` prices token counts supplied by its caller.

## Counting and bounds

* The Claude 3 through 4.6 vocabulary is v3. Opus 4.7 uses v4.7. Opus 4.8 and the 5.x models use v4.8. Unknown Claude versions use v4.8. Opus 5 removes trailing ASCII space, tab, CR, LF, vertical tab and form feed from user/system text. Assistant text retains its trailing whitespace.
* Prompt framing extrapolates the measured single-user frame to each user/assistant message and each system prompt contributing tokens. The per-message frame is 7, 11 or 6 for v3, v4.7 or v4.8. Opus 5.5, Sonnet 5.5, Haiku 5.5 and Fable 5.1 use 8. Tool inputs and each tool definition contribute compact JSON. Tool-result content contributes its text or supported media. Multiple messages, system frames and tool wrappers lack an official parity corpus.
* GPT-4o, GPT-4.1, GPT-5, the o-series, `codex-*` and `chatgpt-*` use o200k. Legacy GPT-3.5 and GPT-4 use cl100k. A snapshot copies the observed prefix under the meter lock, tokenizes it outside the lock and caches the count by byte length and model. Settlement with usable real usage can read just the meter status.
* The per-attempt prefix is at most 128 KiB. The 256 MiB process budget covers both backing arrays during growth. Under budget pressure the meter tries smaller allocations, fills its reserved prefix to a UTF-8 boundary and accumulates lexical counts for the suffix. With at least 4 KiB of Claude prefix, the suffix estimate is rounded to the nearest integer after multiplication by `ctok(prefix) / lexical(prefix)`. Shorter prefixes and other model families use the unscaled suffix count. Attempt reset, request settlement and turn completion release reservations.
* When an Anthropic chat completions or Responses client disconnects, the compatibility forwarder can return a partial usage result after draining the upstream. If the meter observed content and the upstream supplied no usable terminal output, settlement estimates the missing tokens in a billing copy. The probe sees the original usage. Upstream-only billing retains the reported counters.
* Both tiktoken encodings share a bounded counter for billing, stream metering and client token-count endpoints. It splits runs over 1280 bytes at UTF-8 boundaries, including whitespace-free runs and punctuation mixed with whitespace. It reuses the count of consecutive identical chunks within one call. Chunk boundaries may affect token merges in exceptionally long runs. A 1024-byte limit changed the `base64_std` corpus sample in both encodings. The 1280-byte limit preserved all 105 samples in each encoding.
* Failure estimation applies a 64 MiB request gate and an 8 MiB estimable-text gate. Existing image URL/data-URI header contributions and the Anthropic converter's treatment of documents are retained. Binary image bytes are excluded.

## Proxy calibration

The reference is o200k, an offline proxy for providers without a local vocabulary. The 105 samples include prose, scripts, code, JSON, identifiers, whitespace, emoji and five repository files. Sorting sample names and holding out indices divisible by five gives 84 calibration samples and 21 held-out samples. A coordinate search on a 0.05 weight grid minimized the median of `abs(estimate/reference - 1)` on the calibration set. Tied medians were ranked by mean error.

| Feature | Contribution in tokens |
|---|---:|
| Latin alphabetic word, split at a lower-to-upper transition | 0.90 + 0.20 per letter beyond six |
| Uniform-case word of at least 24 letters, or at least seven letters with at most one vowel | 0.55 per letter |
| ASCII punctuation run of length L | 0.325 × (L + 1) |
| Decimal digits | 1 per group of up to three |
| Whitespace | 1 for an initial non-space whitespace character and 1 for the second character of a run |
| BMP code points in U+3000–U+9FFF or U+AC00–U+D7AF | 0.85 each |
| Other non-ASCII, non-space BMP code points | 0.40 each |
| Supplementary code points | 2.25 each |

Integer accumulation uses 200 units per token and rounds once. On the frozen corpus the Go implementation measured median absolute relative errors of 8.99% for calibration, 17.04% for the holdout and 9.27% overall. The regression thresholds are 11%, 20% and 12%, respectively. The worst proxy error was 82.4% on Amharic prose (110 estimated versus 625 o200k). These measurements describe this corpus and proxy.

## Comparison with the previous lexical estimator

Old and new counts use identical fixture input. Repository-file samples are frozen at the baseline. All corpus rows contain one nonempty content event. Ratio quantiles use linear interpolation on sorted new/old ratios and omit zero denominators. Count medians include zeros. The interrupted comparison replays the observed upstream text and reported floor from each baseline fixture through both meters. Five model-free meter fixtures use Claude v3 or GPT-5 according to their protocol. Failure fixtures are deduplicated within test name, platform and body hash (38 observations, 37 distinct rows). Failure fixture names with a declared model use it as the dispatched model. Model-free fixtures retain their supplied platform.

| Population | Samples / ratios | Old median | New median | P10 ratio | Median ratio | P90 ratio | Largest relative decrease | Largest absolute decrease |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| claude-sonnet-4 | 105 / 105 | 570 | 351 | 0.337 | 0.706 | 0.963 | 73.3% (1012 → 270) | 10012 |
| claude-opus-4-7 | 105 / 105 | 570 | 424 | 0.344 | 0.869 | 1.089 | 72.8% (1012 → 275) | 7155 |
| claude-opus-5 | 105 / 105 | 570 | 424 | 0.343 | 0.869 | 1.089 | 72.9% (1012 → 274) | 7155 |
| gpt-4 | 105 / 105 | 570 | 336 | 0.379 | 0.614 | 0.862 | 82.3% (1037 → 184) | 12431 |
| gpt-5 | 105 / 105 | 570 | 261 | 0.204 | 0.542 | 0.817 | 89.3% (1835 → 196) | 12723 |
| gemini-pro | 105 / 105 | 570 | 240 | 0.141 | 0.450 | 0.730 | 87.1% (850 → 110) | 12515 |
| Failed input | 37 / 32 | 26 | 26 | 0.667 | 1.058 | 1.222 | 56.9% (58 → 25) | 55 |
| Interrupted output | 14 / 13 | 4 | 1 | 0.250 | 0.500 | 0.533 | 75.0% (4 → 1) | 10 |

### Corpus token counts

| Sample | Baseline | Claude v3 | Opus 4.7 | Opus 5 | cl100k | o200k | Heuristic |
|---|---:|---:|---:|---:|---:|---:|---:|
| base64 | 374 | 361 | 397 | 396 | 336 | 324 | 240 |
| emoji_zwj | 536 | 305 | 305 | 304 | 344 | 216 | 217 |
| en_prose | 394 | 187 | 337 | 337 | 187 | 187 | 197 |
| file:../../../docs/BILLING_FAILURE_PARITY.md | 4882 | 2074 | 2198 | 2198 | 1958 | 1589 | 1595 |
| file:../../go.mod | 4906 | 4929 | 5814 | 5814 | 3945 | 3965 | 3853 |
| file:../handler/billing_settlement_guard.go | 19415 | 9403 | 12260 | 12260 | 6984 | 6692 | 6900 |
| file:claude_usage_accumulator_test.go | 12202 | 8787 | 11790 | 11790 | 6775 | 6704 | 6799 |
| file:stream_output_meter.go | 5661 | 4182 | 5147 | 5147 | 3220 | 3222 | 3421 |
| go_code | 400 | 319 | 379 | 379 | 200 | 200 | 327 |
| hex | 397 | 228 | 252 | 252 | 228 | 228 | 205 |
| ja_prose | 1062 | 313 | 313 | 312 | 402 | 300 | 301 |
| ko_prose | 658 | 301 | 301 | 300 | 301 | 163 | 188 |
| long_idents | 1037 | 287 | 463 | 463 | 184 | 184 | 180 |
| md_mixed | 410 | 319 | 352 | 351 | 268 | 260 | 242 |
| numbers_csv | 420 | 408 | 432 | 431 | 396 | 396 | 355 |
| path_list | 380 | 223 | 327 | 327 | 168 | 168 | 208 |
| punct | 376 | 224 | 312 | 312 | 200 | 208 | 123 |
| extended:am_prose | 850 | 451 | 451 | 451 | 806 | 625 | 110 |
| extended:ansi_escape | 248 | 207 | 223 | 223 | 200 | 232 | 178 |
| extended:ar_prose | 1685 | 461 | 461 | 461 | 486 | 201 | 227 |
| extended:base32 | 854 | 630 | 770 | 770 | 528 | 515 | 320 |
| extended:base58 | 856 | 699 | 755 | 755 | 590 | 559 | 363 |
| extended:base64_std | 1278 | 1028 | 1122 | 1122 | 862 | 836 | 544 |
| extended:base64_url | 1245 | 1057 | 1152 | 1152 | 863 | 821 | 568 |
| extended:bg_prose | 597 | 231 | 231 | 231 | 301 | 201 | 233 |
| extended:bn_prose | 1362 | 476 | 476 | 476 | 646 | 171 | 185 |
| extended:box_drawing | 1012 | 270 | 275 | 274 | 230 | 225 | 199 |
| extended:camel_snake | 544 | 187 | 337 | 337 | 97 | 109 | 158 |
| extended:cjk_ext_b | 640 | 641 | 641 | 640 | 560 | 580 | 360 |
| extended:cpp_templates | 360 | 264 | 354 | 354 | 195 | 200 | 222 |
| extended:css | 348 | 305 | 383 | 383 | 258 | 258 | 254 |
| extended:de_prose | 577 | 446 | 546 | 546 | 351 | 237 | 229 |
| extended:diff_patch | 755 | 499 | 609 | 609 | 355 | 355 | 329 |
| extended:digits_long | 300 | 301 | 301 | 300 | 300 | 300 | 300 |
| extended:dna | 1300 | 691 | 1058 | 1058 | 617 | 622 | 660 |
| extended:el_prose | 1644 | 456 | 456 | 456 | 586 | 242 | 224 |
| extended:emoji_text | 320 | 258 | 288 | 288 | 211 | 175 | 173 |
| extended:en_contractions | 336 | 187 | 241 | 241 | 181 | 145 | 188 |
| extended:en_short_words | 416 | 209 | 209 | 209 | 209 | 209 | 187 |
| extended:es_prose | 381 | 256 | 331 | 331 | 231 | 181 | 169 |
| extended:fi_prose | 399 | 336 | 421 | 421 | 326 | 241 | 149 |
| extended:flags_keycaps | 536 | 385 | 385 | 384 | 396 | 234 | 235 |
| extended:fr_prose | 445 | 301 | 401 | 401 | 266 | 201 | 205 |
| extended:fullwidth | 480 | 230 | 230 | 230 | 210 | 130 | 69 |
| extended:hangul_jamo | 600 | 602 | 602 | 602 | 440 | 370 | 170 |
| extended:he_prose | 1525 | 436 | 436 | 436 | 580 | 256 | 211 |
| extended:hex_letters | 650 | 331 | 429 | 429 | 266 | 268 | 330 |
| extended:hex_lower | 825 | 454 | 516 | 516 | 442 | 441 | 401 |
| extended:hi_prose | 1835 | 506 | 506 | 506 | 721 | 196 | 245 |
| extended:html | 360 | 254 | 324 | 324 | 225 | 225 | 223 |
| extended:id_prose | 452 | 376 | 496 | 496 | 316 | 245 | 186 |
| extended:js_minified | 432 | 342 | 408 | 408 | 270 | 294 | 315 |
| extended:json_numbers | 384 | 312 | 378 | 378 | 300 | 306 | 280 |
| extended:jwt_like | 922 | 767 | 840 | 840 | 638 | 611 | 403 |
| extended:ka_prose | 1437 | 401 | 401 | 401 | 1020 | 171 | 198 |
| extended:kk_prose | 654 | 416 | 416 | 416 | 551 | 217 | 259 |
| extended:km_prose | 1340 | 491 | 491 | 491 | 780 | 285 | 178 |
| extended:latex | 470 | 399 | 539 | 539 | 375 | 365 | 302 |
| extended:latin_lorem | 386 | 281 | 446 | 446 | 186 | 181 | 170 |
| extended:log_lines | 340 | 335 | 395 | 394 | 275 | 280 | 263 |
| extended:lower_letters | 867 | 510 | 621 | 621 | 428 | 421 | 440 |
| extended:markdown_table | 364 | 349 | 374 | 374 | 305 | 265 | 212 |
| extended:math_unicode | 530 | 559 | 559 | 558 | 332 | 330 | 113 |
| extended:mixed_letters | 867 | 680 | 741 | 741 | 522 | 484 | 222 |
| extended:mn_prose | 690 | 476 | 476 | 476 | 611 | 247 | 269 |
| extended:my_prose | 1630 | 666 | 666 | 666 | 1115 | 301 | 216 |
| extended:nl_prose | 315 | 261 | 351 | 351 | 256 | 151 | 137 |
| extended:partial_json_tool | 490 | 365 | 435 | 435 | 255 | 270 | 284 |
| extended:pinyin | 282 | 256 | 316 | 316 | 271 | 256 | 121 |
| extended:pl_prose | 425 | 246 | 366 | 366 | 261 | 216 | 168 |
| extended:protein | 867 | 499 | 769 | 769 | 466 | 448 | 440 |
| extended:python_code | 540 | 395 | 491 | 491 | 330 | 330 | 322 |
| extended:rand_alnum6 | 1298 | 987 | 1111 | 1111 | 861 | 847 | 547 |
| extended:rand_alnum7nl | 1560 | 1405 | 1549 | 1549 | 1226 | 1187 | 884 |
| extended:rand_words5 | 1046 | 862 | 1068 | 1068 | 742 | 710 | 399 |
| extended:regex | 546 | 425 | 540 | 539 | 396 | 396 | 322 |
| extended:romaji | 329 | 306 | 401 | 401 | 321 | 301 | 157 |
| extended:ru_code_mix | 643 | 404 | 424 | 424 | 295 | 256 | 333 |
| extended:rust_code | 420 | 314 | 409 | 409 | 245 | 245 | 261 |
| extended:sha_list | 833 | 491 | 532 | 531 | 481 | 482 | 440 |
| extended:shell | 410 | 304 | 424 | 424 | 265 | 270 | 224 |
| extended:single_chars_nl | 300 | 299 | 299 | 299 | 300 | 300 | 291 |
| extended:spaces_long | 162 | 71 | 71 | 71 | 48 | 48 | 46 |
| extended:sql | 570 | 419 | 614 | 614 | 330 | 330 | 327 |
| extended:sr_cyr | 740 | 341 | 341 | 341 | 486 | 316 | 291 |
| extended:stack_trace | 581 | 459 | 534 | 534 | 360 | 360 | 367 |
| extended:sw_prose | 357 | 351 | 461 | 461 | 341 | 261 | 161 |
| extended:ta_prose | 1677 | 521 | 521 | 521 | 866 | 226 | 230 |
| extended:tabs_indent | 230 | 160 | 180 | 179 | 150 | 150 | 144 |
| extended:th_prose | 1927 | 591 | 591 | 591 | 625 | 276 | 256 |
| extended:tr_prose | 410 | 281 | 341 | 341 | 266 | 181 | 159 |
| extended:uk_prose | 790 | 381 | 381 | 381 | 506 | 311 | 311 |
| extended:upper_letters | 867 | 504 | 768 | 768 | 471 | 457 | 440 |
| extended:url_list | 303 | 287 | 311 | 311 | 252 | 252 | 240 |
| extended:vi_prose | 638 | 351 | 401 | 401 | 322 | 201 | 290 |
| extended:xml_soap | 422 | 321 | 496 | 496 | 271 | 271 | 265 |
| extended:yaml | 389 | 314 | 384 | 384 | 265 | 265 | 285 |
| extended:zalgo | 945 | 691 | 701 | 701 | 671 | 631 | 201 |
| extended:zh_en_mix | 503 | 231 | 316 | 315 | 175 | 155 | 147 |
| extended:zh_trad | 840 | 286 | 286 | 285 | 410 | 235 | 231 |
| ru_prose | 670 | 295 | 295 | 295 | 343 | 194 | 264 |
| tool_json | 360 | 222 | 330 | 330 | 180 | 186 | 200 |
| uuid_list | 444 | 444 | 444 | 443 | 432 | 432 | 408 |
| whitespace | 184 | 167 | 179 | 179 | 144 | 144 | 154 |
| zh_prose | 1008 | 337 | 337 | 336 | 366 | 210 | 278 |

### Interrupted output fixtures

Accepted-without-output includes the settlement minimum of one. Rejected authentication has zero billable output. The `partial` content in the compatibility handler fixtures uses the original baseline text.

| Fixture | Baseline | New |
|---|---:|---:|
| handler/cc_timeout | 4 | 1 |
| handler/responses_timeout | 4 | 1 |
| handler/cc_error | 4 | 1 |
| handler/responses_error | 4 | 1 |
| handler/cc_zero | 4 | 1 |
| handler/responses_zero | 4 | 1 |
| forward/claude | 20 | 10 |
| forward/accepted | 1 | 1 |
| forward/auth | 0 | 0 |
| zero/claude | 15 | 8 |
| zero/chat | 15 | 8 |
| zero/responses_failed | 15 | 8 |
| partial/chat_input | 15 | 8 |
| partial/chat_output | 15 | 8 |

The disconnect regression sends numbered text deltas (`Observed sample 000. ` onwards) through the chat completions, Responses and native Messages handlers. The streaming client accepts the first delta and its second write fails. The previous-meter column replays the upstream text through the lexical meter that this change replaces. The ledger columns use each handler's actual billing command. A partial prelude reports 12 input tokens and one output token. Each current run also emits exactly one matching usage log.

| Upstream completion | Observed / delivered events | Previous meter | Current ledger, all three | ctok on observed text |
|---|---:|---:|---:|---:|
| Buffered read error, with or without partial usage | 200 / 0 | 1634 | 1201 | 1201 |
| Disconnect, read error, partial prelude | 201 / 1 | 1642 | 1207 | 1207 |
| Disconnect, read error, no usage | 201 / 1 | 1642 | 1207 | 1207 |
| Disconnect, terminal output usage of 7 | 201 / 1 | 1642 | 7 | 1207 |

### Failed input fixtures

The short body digest distinguishes multiple bodies in the same test.

| Fixture | Digest | Baseline | New |
|---|---|---:|---:|
| gemini_body_uses_gemini_estimator | `0862bc` | 3 | 2 |
| unparseable_body_estimates_zero_rather_than_guessing | `7ccfa1` | 0 | 0 |
| empty_body_estimates_zero | `e3b0c4` | 0 | 0 |
| never_returns_negative | `44136f` | 1 | 1 |
| Dispatch/gemini_contents_parts | `0862bc` | 3 | 2 |
| Dispatch/gemini_system_instruction_is_counted | `5eb471` | 3 | 2 |
| Dispatch/gemini_json_without_text_parts_estimates_zero | `266024` | 0 | 0 |
| Dispatch/antigravity_shares_the_gemini_estimator | `0862bc` | 3 | 2 |
| Dispatch/anthropic_shaped_body_uses_the_grok_estimator | `ccc921` | 52 | 55 |
| Dispatch/grok_platform_uses_the_grok_estimator | `1d6b9c` | 52 | 52 |
| Dispatch/openai_shaped_body_falls_back_to_the_text_heuristic | `414bf8` | 14 | 14 |
| Dispatch/unknown_platform_still_estimates | `414bf8` | 14 | 14 |
| Dispatch/unknown_platform_malformed_body_falls_back_to_text_heuristic | `7ccfa1` | 2 | 2 |
| Dispatch/empty_json_object_falls_back_to_text_heuristic | `44136f` | 1 | 1 |
| CountsOnlyMessageContent | `ccc921` | 52 | 55 |
| CountsOnlyMessageContent | `0ac576` | 52 | 55 |
| DoesNotMutateBody | `0862bc` | 3 | 2 |
| StripsInlineBase64Shapes/anthropic_native_source.data_truncated_mid_payload | `577626` | 36 | 46 |
| StripsInlineBase64Shapes/anthropic_native_source.data_without_model | `39a5a5` | 31 | 36 |
| StripsInlineBase64Shapes/uppercase_data_url_scheme | `527c66` | 27 | 33 |
| StripsInlineBase64Shapes/data_url_scheme_in_the_middle_of_a_string | `eb702a` | 21 | 24 |
| StripsInlineBase64Shapes/gemini_inline_data_on_a_non_gemini_platform | `a4162d` | 23 | 26 |
| StripsInlineBase64Shapes/mime_line_wrapped_payload,_escaped_newline | `bc5799` | 27 | 33 |
| StripsInlineBase64Shapes/mime_line_wrapped_payload,_literal_LF_byte | `92618d` | 27 | 33 |
| StripsInlineBase64Shapes/mime_line_wrapped_payload,_literal_CRLF_bytes | `e86800` | 27 | 33 |
| StripsInlineBase64Shapes/mime_line_wrapped_payload,_unicode_escaped_newline | `4db5af` | 27 | 33 |
| StripsInlineBase64Shapes/pem_width_wrapped_payload | `4d46fe` | 27 | 33 |
| StripsInlineBase64Shapes/lowercase_data_url_at_string_start | `88d12b` | 27 | 33 |
| StripsInlineBase64Shapes/lowercase_data_url_truncated_mid_payload | `ae06a3` | 26 | 31 |
| RefusesOversizedBodies/body_over_the_size_cap_is_rejected_before_it_is_copied | `76c513` | 0 | 0 |
| RefusesOversizedBodies/binary_body_that_survives_stripping_estimates_zero | `79fb74` | 0 | 0 |
| RefusesOversizedBodies/a_huge_image_body_still_estimates_its_small_text_prompt | `8fae91` | 27 | 33 |
| RefusesOversizedBodies/non_ascii_text_is_not_mistaken_for_binary | `364aef` | 58 | 25 |
| RefusesOversizedBodies/non_ascii_text_is_not_mistaken_for_binary | `b58599` | 17 | 21 |
| RefusesOversizedBodies/a_truncated_cjk_prompt_is_still_estimated | `4cf06d` | 200 | 145 |
| RefusesOversizedBodies/a_truncated_cjk_prompt_is_still_estimated | `881aa1` | 199 | 145 |
| RefusesOversizedBodies/a_truncated_cjk_prompt_is_still_estimated | `be7460` | 186 | 135 |

## Benchmarks

The append benchmark reads and captures one 83-byte JSON event containing 33 bytes of observed text. The settlement benchmarks count the same 118,784-byte prefix with a warm vocabulary and an empty result cache each iteration. They include the temporary allocations of the tokenizer. The process budget accounts for retained stream buffers separately.

| Operation | Iterations | ns/op | B/op | allocs/op |
|---|---:|---:|---:|---:|
| Append one Claude content event | 1,199,262 | 995.8 | 66 | 0 |
| Settle using Claude Opus 5 | 43 | 26573861 | 10,097,992 | 47 |
| Settle using GPT-5 | 87 | 21926435 | 6,794,478 | 126,987 |
| Settle using the lexical proxy | 1,104 | 1058149 | 122,880 | 1 |

Long-run timings below are milliseconds per operation. Input uses the model-aware failure estimator on an Anthropic message. Output observes one content delta and settles a fresh meter, including the bounded prefix and lexical suffix. The two local count columns exercise the client token-count estimators. The ctok column counts the complete string directly with the v4.8 vocabulary.

| Model | Text | Input | Output | messages/count_tokens | responses/input_tokens | ctok text |
|---|---|---:|---:|---:|---:|---:|
| gpt-5 | 1 MiB of `a` | 27.37 | 10.42 | 22.82 | 9.34 | — |
| gpt-5 | 1 MiB of `-` | 28.96 | 9.85 | 23.81 | 9.05 | — |
| gpt-5 | 1 MiB of `ACGT` | 26.98 | 10.02 | 22.29 | 9.45 | — |
| gpt-5 | 200,000 `[` then 200,000 `]` | 13.15 | 4.46 | 11.40 | 5.51 | — |
| claude-opus-5 | 1 MiB of `a` | 92.90 | 20.77 | 82.53 | 84.83 | 78.25 |
| claude-opus-5 | 1 MiB of `-` | 85.44 | 19.90 | 87.41 | 91.77 | 81.31 |
| claude-opus-5 | 1 MiB of `ACGT` | 101.68 | 20.93 | 92.45 | 98.28 | 94.75 |
| claude-opus-5 | 200,000 `[` then 200,000 `]` | 28.03 | 12.72 | 28.90 | 32.05 | 26.15 |

The same 400,000 brackets supplied as the raw request body took 11.56 ms in the GPT-5 failure estimator and 33.36 ms in the Claude estimator. The GPT-5 threshold trial without adjacent-chunk reuse took 766 ms for 1 MiB of letters, 760 ms for hyphens and 563 ms for repeated ACGT at 1280 bytes.

A separate warm-vocabulary ctok v4.8 sweep of repeated `a` measured 14.28 ms at 128 KiB, 28.08 ms at 256 KiB, 45.46 ms at 512 KiB and 68.01 ms at 1 MiB.

The table benchmarks ran on linux/amd64 with Go 1.27.4 and `go test -tags=unit ./internal/service -run "^$" -bench "^(BenchmarkLongTokenCounts|BenchmarkStreamEstimate)" -benchtime=1s -benchmem -count=1`.
