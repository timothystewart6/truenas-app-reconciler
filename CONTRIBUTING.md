# Contributing

Open a focused issue or PR that explains the problem, expected behavior, and relevant evidence. See the [architecture](docs/architecture.md) for the project's boundaries and the [TrueNAS API contract](docs/contract.md) for implementation details.

Use an isolated topic branch from `main` and the Go version in `go.mod`. Use scoped Conventional Commit subjects and PR titles, such as `fix(truenas): handle a missing app`. Keep the description lowercase and the title within 72 characters. Follow the [community guidelines](CODE_OF_CONDUCT.md).

## Test your changes

Run these checks from the repository root for Go changes.

```sh
gofmt -l .
go build ./...
go vet ./...
go test -race ./...
git diff --check
```

The formatting check should produce no output. Add focused regression tests for behavior changes, including relevant failure cases, and keep existing tests intact. Documentation-only changes need whitespace, link, and metadata checks, not a live deployment.

Use offline fixtures by default. Live API tests require an explicitly authorized TrueNAS target and disposable apps, paths, and synthetic data owned by the test. Within that scope, creation, mutation, fault testing, and cleanup of owned resources are allowed. Never touch unrelated workloads or data. Confirm ownership before cleanup. Validate job outcomes and resulting state, not just API acceptance.

Report the exact revision, commands, results, and any limitations. Update the API contract or architecture when changed behavior warrants it. Keep credentials, actual app configuration, private addresses, secret values, raw secret hashes, and transient evidence out of Git. Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).
