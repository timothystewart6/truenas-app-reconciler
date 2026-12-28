# Development

This repository is in early development. The Go module, runnable helper, and CI are being established as implementation work lands. Use the current Go version declared in the module and the checks available on the revision being changed.

## Offline checks

Once a Go module exists, run the following from the repository root for changes to code, tests, dependencies, or executable configuration.

```sh
gofmt -l .
go build ./...
go vet ./...
go test -race ./...
git diff --check
```

The formatting check should report no unformatted Go files. Tests should run without live credentials or a reachable TrueNAS system. If a supported toolchain or platform cannot run race tests, report that limitation and use an appropriate supported environment before qualification.

Use fixture-based unit tests for request payloads, errors, job states, timeouts, and reconciliation decisions. Include negative cases for unsafe paths, conflicting ownership, unsupported API behavior, and incomplete or stale observations.

For documentation-only changes, validate changed Markdown, relative links and anchors, examples, and any issue-form or metadata syntax. Run `git diff --check`. No Go module or live TrueNAS system is required just to validate prose.

## Test environment ownership

Offline synthetic fixtures are the default. Live API qualification requires a separately authorized TrueNAS test target and a positively identified disposable app, dataset path, and test data exclusively owned by that run. Before any mutation or cleanup, verify that the scoped resources are the ones created for the test and that no pre-existing app or data is included.

Within that authorization, contributors may create, modify, redeploy, interrupt, recover, and remove their own disposable fixtures and apps as needed for qualification. If ownership or authorization is unclear, stop and resolve it. Do not use real application data, mutate production or shared apps, or delete unrelated resources. Credentials remain injected, never checked in.

## Live qualification

Confirm the version-matched TrueNAS API contract and necessary permissions, including file transfer, exact app lookup, external Compose include handling, app/container state, and asynchronous job outcomes. Use a disposable app with no unnecessary external exposure. Check observed state, not just API acceptance.

For reconciliation changes, cover the relevant scenarios in the [reconciliation contract](idempotency.md). Verify no-op runs, failed and interrupted applies, and that unrelated apps and data are unchanged. Clean up only positively identified disposable resources.

Record the exact commit, TrueNAS version, commands or test method, observed results, and limitations. Keep sensitive or transient evidence out of Git. See [evidence hygiene](evidence-hygiene.md).
