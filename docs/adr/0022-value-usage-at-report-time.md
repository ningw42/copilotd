# Estimate usage at current original-provider rates

This is a comparison, not a Copilot bill. Value each Turn at report time
using one current accepted models.dev snapshot, not historical or reseller
prices. A refresh can revalue history. Keep prices out of storage and network
fetches out of reports. Exclude ambiguous or incomplete valuations rather
than guessing or giving partial credit.

[Protocol accounting](0024-account-by-protocol-report-by-model.md) determines token counts,
not rates. Match the Reported model to a Pricing model independently of
Surface, Protocol, Transport, Requested model and Model vendor. Grok over
Responses uses xAI rates even when the completion reports priority service.

Select context rates per Turn from complete input, not aggregate totals.
Use one cache-write rate regardless of TTL. Exclude a Turn for missing usage
whenever an omitted cache count leaves complete input or the rate split
ambiguous: always on exclusive-input Protocols (Messages), and on
inclusive-input Protocols (Responses, Chat Completions) whenever the selected
rate vector publishes a rate for that omitted cache category. When an
inclusive-input Turn omits a cache category for which the selected rate vector
publishes no rate, those tokens remain inside complete input and are valued at
the ordinary input rate. An explicitly reported positive count without a
published rate still excludes the Turn as missing rate; a reported zero needs
no cache rate. Use Fast rates only for an OpenAI Pricing model with an accepted
Fast schedule and a Reported service tier of `fast` or `priority` (observed on
Responses or Chat Completions). Neither request intent nor a `-fast` suffix
qualifies.

On 2026-09-12 Ning Wang [approved](https://github.com/ningw42/copilotd/commit/e14636bf4da871129bddca1f1989d9cc50202ddf)
estimating unpublished Fast context rates, replacing the original prohibition
in [#248](https://github.com/ningw42/copilotd/issues/248). Preserve each
category's Fast premium using only that model and snapshot:
`Fast base × normal context / normal base`. Never borrow a multiplier or round
intermediate results. This estimates cost, not provider availability, and adds
no tier-specific reporting.
