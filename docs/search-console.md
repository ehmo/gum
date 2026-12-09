---
title: Search Console guide
description: "Read organic search clicks, impressions, generative AI performance, platform properties, rankings, sitemaps, and URL inspection results with gum."
---

# Search Console

Use Search Console to read organic search and generative AI performance across
websites, domain properties, and social/video platform properties, inspect an
indexed URL, or manage sitemaps. For keyword ideas and market search volume,
use [Keyword Planner](keyword-planner.md).

## Set up access and find your property

Register your [Google Desktop OAuth client](auth.md) and enable the Search
Console API. The Google account must have access to the property. See
[Search Console auth setup](auth-guides/search-console.md) for scopes.

```bash
gum login --service searchconsole
gum read searchconsole.sites.list --output json
```

Copy `siteUrl` from that response. Search Console returns three property types:

- Domain properties: `sc-domain:example.com`
- URL-prefix properties: `https://example.com/` (keep the scheme and trailing slash)
- Platform properties (YouTube, Instagram, TikTok, X): `sc-creator-profile:...`

Platform property entries in `searchconsole.sites.list` and
`searchconsole.sites.get` also include a `platformProperty` object with
`platform` (`youtube`, `instagram`, `tiktok`, or `x`) and `handle` when
available. Use the `siteUrl` value returned by `searchconsole.sites.list`
verbatim; gum percent-encodes colons and slashes automatically when calling
Search Console endpoints.

## Read clicks, impressions, CTR, and position

Replace the property and date range below with yours. This example groups rows
by search query:

```bash
gum read searchconsole.searchanalytics.query --args '{"siteUrl":"sc-domain:example.com","startDate":"2026-10-01","endDate":"2026-10-31","dimensions":["query"],"rowLimit":1000}' --output json
```

Change `dimensions` to `["page"]` for landing pages, `["date"]` for a daily
report, `["hour"]` (with `"dataState":"hourly_all"`) for hourly data,
`["brandedClassification"]` for branded vs. non-branded splits, or combine
dimensions such as `["query","page"]`. Run
`gum describe searchconsole.searchanalytics.query` for filters, pagination,
search types, and all choices.

## Read generative AI performance data

Set `"scope":"generativeAi"` on `searchconsole.searchanalytics.query` to pull
clicks, impressions, and CTR from generative AI features (AI Overviews, AI Mode
in Search, and generative AI features in Discover):

```bash
gum read searchconsole.searchanalytics.query --args '{"siteUrl":"sc-domain:example.com","startDate":"2026-11-01","endDate":"2026-11-30","type":"web","scope":"generativeAi","dimensions":["page"],"rowLimit":10}' --output json
```

Notes on `scope: "generativeAi"`:

- Supported `type` values are `"web"`, `"webMultimodal"` (Google Lens, Circle
  to Search, and image uploads), and `"discover"`. The default `scope` is
  `"overall"`.
- Historical generative AI data starts May 18, 2026.
- Average `position` and `query`-level breakdowns are omitted by the Search
  Console API; group or filter by supported dimensions such as `page`,
  `country`, `device`, or `date`.
- If a property has no generative AI impressions in the requested range, the
  response omits `rows`.

## Query platform properties (YouTube, Instagram, TikTok, X)

Pass a platform property's `sc-creator-profile:...` `siteUrl` from
`searchconsole.sites.list` into `searchconsole.sites.get` or
`searchconsole.searchanalytics.query`. Platform properties support Search,
Discover, News, and generative AI queries from the date the property was
verified in Search Console:

```bash
gum read searchconsole.sites.get --args '{"siteUrl":"sc-creator-profile:tiktok.com/user/xyz"}' --output json
gum read searchconsole.searchanalytics.query --args '{"siteUrl":"sc-creator-profile:tiktok.com/user/xyz","startDate":"2026-11-01","endDate":"2026-11-30","type":"web","scope":"generativeAi","dimensions":["page"],"rowLimit":10}' --output json
```

Adding and deleting platform properties through `searchconsole.sites.add` and
`searchconsole.sites.delete` is not supported by the Search Console API.

## Inspect an indexed URL

```bash
gum read searchconsole.urlInspection.index.inspect --args '{"inspectionUrl":"https://example.com/article","siteUrl":"sc-domain:example.com"}' --output json
```

Replace both values with a URL and the property it belongs to.

## List or submit sitemaps

```bash
gum read searchconsole.sitemaps.list --args '{"siteUrl":"sc-domain:example.com"}' --output json
gum write searchconsole.sitemaps.submit --allow-write --args '{"siteUrl":"sc-domain:example.com","feedpath":"https://example.com/sitemap.xml"}'
```

Submitting a sitemap needs the full `webmasters` scope. Read operations use
`webmasters.readonly`. Sitemap deletion and property removal require the
[destructive confirmation flow](safety.md).

## Troubleshooting

- `SCOPE_MISSING`: authorize the scopes named by `gum describe <op_id>`.
- `AUTH_KEYCHAIN_UNAVAILABLE`: gum could not read credentials or the stored
  grant. Unlock the keychain or retry after host load drops. This does not
  establish that a scope is missing. See [Keychain call bounds](paths.md#keychain-call-bounds).
- `PERMISSION_DENIED`: check the signed-in account's access to the property and
  copy the exact `siteUrl` from `searchconsole.sites.list`.

## Related pages

- [All Search Console operations](services/searchconsole.md) for the complete reference.
- [Keyword Planner](keyword-planner.md) for keyword ideas, search volume, and ad forecasts.
- [All services](services/README.md) to find another Google product.
