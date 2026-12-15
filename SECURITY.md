# Security policy

drover runs AI coding agents with access to your repositories, tracker and
credentials (PATs, API tokens), and it can merge pull requests on its own. We
take reports about it seriously.

## Reporting a vulnerability

Do not open a public issue. Report it privately through GitHub's
[security advisories](https://github.com/joaovescudero/drover/security/advisories/new)
("Report a vulnerability").

Please include:

- what an attacker can do, and what they need first (network access to the
  control plane, a worker token, the ability to open an issue or comment, etc.);
- the steps to reproduce it, with versions and the relevant config;
- any idea you have for a fix.

You should get an answer within 7 days. Once a fix ships, the advisory is
published with credit to you, unless you prefer otherwise.

## Scope

In scope: the control plane (`drover server`), the worker (`drover worker`),
the CLI, the REST API and the example configs (the web dashboard and the Apple app are in drover-ui). Of special
interest:

- secrets leaving the worker host (the control plane must never see them);
- one project reading another project's secrets, workspace or AI login;
- authentication and authorization of the REST API, worker tokens and the
  self-update channel;
- prompt injection from tracker content (issues, comments, PR reviews) that
  leads an agent to act outside its project or exfiltrate credentials.

Out of scope: vulnerabilities in Claude Code, GitHub, Jira, Bitbucket or other
third-party services themselves, and attacks that need someone who already
controls the worker host.
