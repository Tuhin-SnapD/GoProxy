# Contributing to GoProxy

Thanks for helping. GoProxy is a small, dependency-free Go reverse proxy, so a useful contribution is usually 20-80 lines of code plus a test that fails before it.

## Where to start

- Issues labelled **`good first issue`** are scoped so a single PR can finish them: one file, one behaviour, one test.
- Issues labelled **`help wanted`** need a design call as well as code. Read the issue thread before starting; the discussion is part of the work.
- Comment on the issue before you open a PR. Two people solving the same issue is the most common wasted effort here.

## Development setup

Requires Go 1.21 or newer (`log/slog`). No external modules: `go.mod` has no `require` block, and that is deliberate.

```bash
git clone https://github.com/Tuhin-SnapD/GoProxy.git
cd GoProxy
go build ./...
go vet ./...
go test ./...
go test -race ./...      # needs CGO/GCC
```

Run it end to end:

```bash
go build -tags testserver -o test_server test_server.go
./test_server                              # backend on :8081
go run . -backend http://localhost:8081    # proxy on :8080
curl -i http://localhost:8080/proxy/       # X-Cache: MISS
curl -i http://localhost:8080/proxy/       # X-Cache: HIT
```

## What CI runs

`.github/workflows/central-ci.yml` runs Go build/vet/test, builds both Dockerfiles, and runs a Trivy filesystem scan. PRs need green checks. The Docker jobs are skipped on pull requests, so a Dockerfile change should be built locally before you push.

## Code conventions

- **Standard library only.** A new module dependency needs a reason in the issue first.
- Keep the layering: `proxy` depends on `cache`, `ratelimit` and `metrics`; those three know nothing about HTTP routing.
- Return errors instead of logging and continuing; the proxy maps upstream failures to `502`/`504` in one place.
- Log through `log/slog` with structured fields. `fmt.Println` belongs only in `test_server.go`.
- Tests are table-driven and live in the package they test. A behaviour change needs a test that fails on `main` before the fix.
- If you add a flag or a route, update the README tables in the same PR. If you add a metric, update both `/metrics` and `/metrics.json`.

## Pull requests

- One issue per PR. Reference it with `Fixes #123`.
- Describe the before and after, and paste the command and output that prove it.
- Do not reformat unrelated files or bump unrelated dependencies; that makes the diff unreviewable.

## AI-assisted contributions

Welcome, including agent-written code. Say so in the PR description, make sure you can explain every line you submit, and keep the diff inside the issue's scope. A PR whose author cannot explain its own change will be closed.

## Conduct

Be direct and stay on the technical question. Disagreement is fine; assuming bad faith is not.
