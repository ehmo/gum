# Search Console

For search performance and URL inspection examples, use the
[Search Console guide](../search-console.md).

Enable the Search Console API in Google Cloud. The Google account must have
access to the target Search Console property.

Scopes:

- `https://www.googleapis.com/auth/webmasters.readonly`
- `https://www.googleapis.com/auth/webmasters`

Setup:

```shell
gum login --service searchconsole
gum read searchconsole.sites.list
```

Use verified property identifiers returned by `searchconsole.sites.list`:
domain properties (`sc-domain:example.com`), URL-prefix properties
(`https://example.com/`), or platform properties (`sc-creator-profile:...` for
YouTube, Instagram, TikTok, and X). Write operations such as sitemap
submit/delete and website/domain site add/delete need the full `webmasters`
scope (adding and deleting platform properties is not supported by the Search
Console API).
