# Evidence hygiene and redaction

Use synthetic fixtures for checked-in regressions. Keep transient test evidence out of the repository. Before staging files or sharing logs, remove tokens, API keys, authorization headers, secret values and raw secret hashes, private endpoints, dataset and host paths that identify an operator's environment, and real app configuration or data.

Replace credential-shaped values with a complete placeholder such as `<redacted>`. Simplify derived API fixtures to the fields needed for the test. Review staged changes and any screenshots, captures, and generated files for sensitive material.

Report commands, version information, error codes, and observed behavior when relevant, but do not include real credentials or secret-bearing response bodies. If sensitive information was committed or exposed, treat it as compromised and report it privately through [SECURITY.md](../SECURITY.md). Merely deleting it from a later commit is not sufficient.
