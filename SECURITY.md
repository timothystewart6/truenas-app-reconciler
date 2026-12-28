# Security policy

This project is in early development. No stable release or long-term support schedule has been established. Include the exact commit, TrueNAS SCALE version, and relevant helper version when reporting a problem.

## Report a vulnerability

Use the repository's GitHub Security tab and private vulnerability reporting if available. Otherwise, contact the maintainer privately through a channel on the [maintainer's GitHub profile](https://github.com/timothystewart6). If no private channel is available, open an issue asking for one without disclosing vulnerability details.

Include the affected version, impact, sanitized configuration, and a minimal reproduction using synthetic data or an authorized disposable app. Never post credentials, secret values, private infrastructure details, or exploit details in public issues or PRs.

## Project-specific risks

The helper is intended to change files and app state through TrueNAS middleware. Treat unauthorized app or path selection, privilege escalation, disabled TLS verification, credential leakage, unsafe file replacement, overlapping mutations, unwanted redeployments, and app or data loss as security or data-integrity concerns.

Do not test against production or someone else's TrueNAS system. If unexpected mutations occur, pause reconciliation and preserve sanitized evidence rather than repeating the operation. See [operations](docs/operations.md) and [evidence hygiene](docs/evidence-hygiene.md).

No response-time guarantee, bug bounty, or supported production deployment is promised. Coordinate disclosure with the maintainer.
