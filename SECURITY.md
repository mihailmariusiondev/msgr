# Security policy

Report a vulnerability privately through the repository's security advisory form ("Report a vulnerability"), not in a public issue.

- Never paste cookies (`c_user`, `xs`, `datr`), `session.json`, `device.db` or full `--debug` output in an issue or pull request.
- Include the version (`msgr --version`), the command line with ids replaced, the exit code and the `reason` of a `--json` error.
- msgr talks to Meta's private web protocols on your own account. Problems in Messenger itself go to Meta.
