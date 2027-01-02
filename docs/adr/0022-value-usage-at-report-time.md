# Estimate usage at current original-provider rates

This is a comparison, not a Copilot bill. Value each Turn at report time
using one current accepted `models.dev` snapshot, not historical or reseller
prices. An accepted refresh replaces the prior snapshot as a unit, including
price deletions, rather than patching stale individual rates, so a refresh can
revalue history. Keep prices out of storage and network fetches out of reports.
Exclude ambiguous or incomplete valuations rather than guessing or giving
partial credit.

[Protocol accounting](0024-account-by-protocol-report-by-model.md) determines
token counts, not rates. Match the Reported model to a Pricing model
independently of Surface, Protocol, Transport, Requested model and Model
vendor, and independently of rate availability
([matcher rules](../../internal/usage/modelmatch/doc.go)). Prefer stronger
evidence and stop on ambiguity: never break ties by candidate order or
substitute a priced alternative for an unpriced match. Keep explicit aliases
reviewed and evidence-backed, never operator-configurable, because aliases
revalue existing history. Grok over Responses uses xAI rates even when the
completion reports priority service.

Select context rates per Turn from complete input, not aggregate totals.
Use one cache-write rate regardless of TTL. A Turn cannot be priced when an
omitted cache count leaves complete input or the rate split ambiguous: always
on exclusive-input Protocols (Messages), and on inclusive-input Protocols
(Responses, and Chat Completions once
[implemented](0021-protocol-specific-shim-contracts.md)) whenever the selected
rate vector publishes a rate for that omitted cache category. Check rate
coverage before missing-usage classification, so a Turn whose known counts lack
required rates reports `missing_rate` ahead of `missing_usage`. When an
inclusive-input Turn omits a cache category for which the selected rate vector
publishes no rate, those tokens remain inside complete input and are valued at
the ordinary input rate. An explicitly reported positive count without a
published rate still excludes the Turn as `missing_rate`; a reported zero needs
no cache rate.

Select Fast rates only for an OpenAI Pricing model with an accepted Fast
schedule and a Reported service tier of `fast` or `priority` (ASCII
case-insensitive). Neither request intent nor a `-fast` suffix qualifies.
Otherwise use the normal schedule. If the selected Fast schedule lacks a
required rate, exclude the Turn rather than borrowing normal rates.

On 2026-09-12 Ning Wang [approved](https://github.com/ningw42/copilotd/commit/e14636bf4da871129bddca1f1989d9cc50202ddf)
estimating unpublished Fast context rates, replacing the original prohibition
in [#248](https://github.com/ningw42/copilotd/issues/248). Preserve each
category's Fast premium using only that model and snapshot:
`Fast base × normal context / normal base`. Never borrow a multiplier or round
intermediate results; leave an unrepresentable derived rate unavailable. This
estimates cost, not provider availability, and adds no tier-specific reporting.

Compute exact decimal amounts through aggregation and round only for display.
Fail the report on an unrepresentable aggregate rather than returning a rounded
or saturated total.
