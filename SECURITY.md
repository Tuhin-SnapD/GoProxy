# Security policy

## Reporting a vulnerability

Please do not open a public issue for a security problem. Use GitHub's private reporting:

https://github.com/Tuhin-SnapD/GoProxy/security/advisories/new

Include the affected commit, a reproduction (a `curl` transcript or a Go test is ideal), and the impact you see. You will get an acknowledgement, and a fix or an explanation of why the behaviour is intended.

## In scope

- Shared-cache mistakes: one client receiving another client's response, cache poisoning through headers.
- Rate-limit bypass, or a spoofable client IP affecting limits or logs.
- Header handling around `X-Forwarded-*`, hop-by-hop headers, and request IDs.
- SSRF or backend-credential leakage through `-backend`.
- Dashboard cross-site scripting, or admin endpoints reachable when they should not be.

## Out of scope

- The absence of a TLS listener. Terminate TLS in front of GoProxy; this is documented.
- Running with `-trust-proxy` on a network where clients can set their own forwarding headers.
- Resource exhaustion on a deployment with no rate limit configured and no fronting proxy.

## Supported versions

`main` is the supported branch. Fixes land there and are not backported to older commits.
