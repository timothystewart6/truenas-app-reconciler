# Contributing

Open a focused issue or PR that explains the problem, expected behavior, and relevant evidence. See the [architecture](docs/architecture.md) for the project's boundaries and the [TrueNAS API contract](docs/contract.md) for implementation details.

Use an isolated topic branch from `main` and the Go version in `go.mod`. Use scoped Conventional Commit subjects and PR titles, such as `fix(truenas): handle a missing app`. Keep the description lowercase and the title within 72 characters. Follow the [community guidelines](CODE_OF_CONDUCT.md).

## Test your changes

Run local CI from the repository root before opening or updating a PR. Fetch the current base branch first.

```sh
git fetch origin main
./scripts/ci.sh
```

The gate checks formatting, builds the Go packages, runs vet and fresh race-enabled tests, and checks both the staged snapshot and the working tree for whitespace errors against the merge base. Use the Go version in `go.mod` and a toolchain that supports the race detector. All checks must pass before submitting a PR for review. Rerun the gate after changes. Use this same command in automated CI.

Add focused tests for new behavior, bug fixes, and regressions, including relevant failure and boundary cases. When practical, show that a regression test fails before the fix and passes afterward. Keep existing tests intact. Explain why no new tests are needed when a change doesn't affect behavior. Documentation-only changes still need local CI and applicable link and metadata checks, not a live deployment.

Use offline fixtures by default. Live API tests require an explicitly authorized TrueNAS target and disposable apps, paths, and synthetic data owned by the test. Within that scope, creation, mutation, fault testing, and cleanup of owned resources are allowed. Never touch unrelated workloads or data. Confirm ownership before cleanup. Validate job outcomes and resulting state, not just API acceptance.

Report the exact revision, commands, results, and any limitations. Update the API contract or architecture when changed behavior warrants it. Keep credentials, actual app configuration, private addresses, secret values, raw secret hashes, and transient evidence out of Git. Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).
