# Security policy

The project is in early development and doesn't have a stable release yet.

Report vulnerabilities privately through GitHub's Security tab if private reporting is enabled, or contact the maintainer through an available private channel on the [maintainer's profile](https://github.com/timothystewart6). If needed, open an issue asking for a private contact without disclosing the vulnerability.

Include the affected revision, TrueNAS version, impact, and a safe reproduction using synthetic configuration. Don't share credentials, real app configuration, private endpoints, or exploit details publicly.

File transfer on TrueNAS SCALE 25.10 requires a privileged credential. Treat unauthorized file or app mutations, credential leaks, and unintended data loss as security concerns. Stop reconciliation and preserve evidence if a failure may have affected other resources.
