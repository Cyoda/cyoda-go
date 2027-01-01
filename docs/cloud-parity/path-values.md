# Path values: decoded exactly once

Status: implemented in cyoda-go (v0.10.0). Cloud must align.

A value in a request path (a model name, a transition, an id) is the
percent-decoded path segment, decoded exactly once, however the client encoded
it. An encoded slash does not separate segments.

The `{tenant}` segment of the token URL `/tenants/{tenant}/oauth/token` is the
exception: it is taken as written, never decoded, and a path that needs encoding
is refused there with `400 invalid_request`.

| Segment | Value |
|---|---|
| `acme:Order`, `acme%3AOrder` | `acme:Order` |
| `a%2Fb` | `a/b` |
| `a%252Fb` | `a%2Fb` |
| `100%25` | `100%` |
| `a+b`, `a%2Bb` | `a+b` |

Before v0.10.0 a path in its usual encoding was decoded twice: `100%25` was
refused and `a%252Fb` named `a/b`.

The rule that model administration is refused with a transaction token
(`400 MODEL_ADMIN_IN_JOINED_TRANSACTION`) applies to every such name.
