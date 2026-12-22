# HTTP monitors behind a WAF or bot protection

A web application firewall (WAF) or CDN can answer a check itself instead of
passing it to the site. Two answers are easy to misread:

- A **redirect to a block or challenge page on another host**. Redirects are
  followed by default, and the page often returns 200, so the monitor stays Up.
- A **429 or 403** after too many checks from the same address.

## Recommended settings

| Setting | Value | Why |
|---|---|---|
| Down when redirected to a different host | On | A redirect that leaves the host fails the check. Adding or dropping `www.` is allowed. Leave it off if the site redirects elsewhere in normal use, such as to a sign-in host |
| Response body contains keyword | Text only the real page has | Also catches a block page served from the same host |
| Follow redirects | On, or off to test the redirect itself | Off, the check stops at the first response, and a 3xx is Down unless you accept that code |
| Headers | A `User-Agent` and `Accept` the site expects | Some rules refuse unknown clients. Prefer asking the site's owner to allow the probe's address |
| Interval | 60 seconds or more | Every assigned probe checks at this pace, so three probes send three times the requests |
| Max retries and retry interval | A retry interval no shorter than the interval | Fast retries can trip or extend a rate limit |

Only monitor sites you run or have permission to check, and don't use headers to
get past a block the site's owner intends.

## Reading the check message

| Message | Meaning |
|---|---|
| `200 - OK (redirected to different host block.example.net after 1 hop)` | Up, but the answer came from another host |
| `keyword "Welcome" not found in response body (redirected to different host …)` | The keyword is missing because the check landed elsewhere |
| `cross-host redirect not allowed (redirected to different host …)` | The setting above turned the redirect into a failure |
| `unexpected status code: 303 (redirects to host block.example.net)` | Redirects are not followed, and this is where the first one points |

Only the host is shown, never the path, query or user info of the redirect. The
name appears for monitors owned by an administrator and checked by the hub.
Other monitors only say that the host differs. A remote probe reports a fixed
reason instead, such as `http check DOWN: keyword not found, redirected to a
different host`.
