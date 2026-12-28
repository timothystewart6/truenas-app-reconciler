# Contributing

Contributions are welcome. Start with [AGENTS.md](AGENTS.md), the [roadmap](ROADMAP.md), and the relevant guides in the [documentation index](docs/README.md).

## Scope

- Search existing issues before opening one. Describe one problem or desired outcome, its impact, and observable acceptance criteria. Use the [issue forms](.github/ISSUE_TEMPLATE) for bugs and proposed changes.
- Keep changes focused. Preserve the boundary between Git, Doco CD, the helper, and TrueNAS. Raise changes to ownership, supported API contracts, or data safety before broadening scope.
- Report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).

## Develop and test

Work in an isolated topic branch based on current `main`, named `type/short-description`, or a fork where appropriate. Never develop directly on main. Follow the Go version declared in `go.mod` once it exists.

Add focused regression tests for changed behavior, including relevant negative and boundary cases. For bug fixes, demonstrate the failure before the fix and the passing result afterward when safely reproducible. Preserve existing tests and assertions.

Follow the [offline checks](docs/development.md#offline-checks). Changes to middleware requests, job handling, file replacement, redeployment, or runtime drift need appropriate fixture coverage and disposable TrueNAS qualification when the live API contract is involved. Do not use production apps or data. Update affected docs and examples as part of the same change.

## Pull request and commit naming

Use scoped [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/) for commit subjects and PR titles.

- Use `feat`, `fix`, `refactor`, `test`, `docs`, or `chore`.
- Choose a scope that describes the change, such as `truenas`, `reconcile`, `config`, `container`, `security`, `ci`, `repo`, or `deps`.
- Write a lowercase imperative description without a trailing period. Keep the subject at 72 characters or fewer. Use breaking-change notation when applicable.
- Include a blank line before concise commit-body bullets when more detail is helpful.
- Reference related issues when applicable. Use a closing keyword only when merging completes the referenced issue.

Examples: `fix(truenas): reject ambiguous app lookup` and `docs(repo): describe disposable test ownership`.

## Submit a pull request

Use the [PR template](.github/PULL_REQUEST_TEMPLATE.md). Explain the problem, what changed, the verification actually performed, and any compatibility or safety implications. Include exact commands and relevant observed results. Don't claim tests, qualification, or support that isn't demonstrated.

Obtain independent review for safety-critical implementation changes and follow required repository reviews and checks. Resolve blocking findings, rerun affected checks after fixes, and qualify the final revision.

Do not commit tokens, private URLs, real Compose files containing secrets, or raw API captures from other systems. Follow [evidence hygiene](docs/evidence-hygiene.md). Preserve applicable third-party license and copyright notices, and follow the [community guidelines](CODE_OF_CONDUCT.md).
