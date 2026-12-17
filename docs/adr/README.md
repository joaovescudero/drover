# Architecture decision records

Important, non-obvious decisions about drover's code. Code comments are banned
([ADR 0001](0001-no-code-comments.md)), so a "why" that must survive goes here.

Add one as `NNNN-short-title.md` with the next free number and the sections
Context, Decision and Consequences. If a later decision replaces an ADR, mark the
old one `Status: superseded by NNNN` instead of deleting it.

## Index

### Code and docs

- [0001. No code comments](0001-no-code-comments.md)

### Architecture and data

- [0002. Single-writer SQLite store, change log and live stream](0002-sqlite-store-and-change-feed.md)
- [0003. Backward-compatible wire protocol](0003-backward-compatible-wire-protocol.md)
- [0004. Project config reload, last good bundle and server-side settings](0004-project-config-and-settings.md)
- [0005. Config typos fail loading](0005-strict-config-validation.md)
- [0006. External projects source](0006-external-projects-source.md)

### Control plane

- [0007. Task intake, origins and Inbox gating](0007-task-intake-and-origins.md)
- [0008. Task queues are a pure state machine](0008-task-queues.md)
- [0009. Run leasing, OS routing and load balancing](0009-run-leasing-and-routing.md)
- [0010. Worker API status codes, job claims and result delivery](0010-worker-api-and-job-delivery.md)
- [0011. Run state changes, decisions, retry and close](0011-run-state-changes-retry-and-close.md)
- [0012. Autopilot cycles](0012-autopilot-cycles.md)
- [0013. Subscription quotas and usage pings](0013-subscription-quotas-and-pings.md)
- [0014. Usage accounting and the usage report](0014-usage-accounting.md)
- [0015. Automatic error reports for drover's own failures](0015-error-reports.md)

### Worker and engine

- [0016. Worker self-update](0016-worker-self-update.md)
- [0017. Worker run execution, process groups and host resources](0017-worker-run-execution-and-host-resources.md)
- [0018. Step outcomes: work failures, environment failures and drover errors](0018-step-outcome-classification.md)
- [0019. Resumed runs continue the same visit and never repeat side effects](0019-run-resumption.md)
- [0020. Agent slots, quota waits and host check locks](0020-agent-slots-quota-waits-and-host-locks.md)
- [0021. Branch and base policy: rebase only before the first push, then merge](0021-branch-and-base-policy.md)
- [0022. Template data and the spec review gate](0022-templates-and-spec-review.md)
- [0029. External skill sources installed by the worker](0029-external-skill-sources.md)

### Integrations

- [0023. Code-host adapters and GitHub behaviours](0023-code-host-adapters.md)
- [0024. Tracker adapters, external_writes and attachments](0024-tracker-adapters-and-external-writes.md)
- [0025. Push notifications and the APNs client](0025-push-notifications-and-apns.md)
- [0026. Live Activities and the Apple app contract](0026-live-activities-and-app-contract.md)

### Security

- [0027. Per-project, host-local secrets and isolated environments](0027-per-project-secret-isolation.md)
- [0028. Credentials stay out of URLs, logs and errors](0028-credentials-out-of-urls-logs-and-errors.md)
- [0030. Worker pairing, E2E credential transfer and remote Claude login](0030-worker-pairing-e2e-credential-transfer-and-remote-claude-login.md)
