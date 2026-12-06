# Security Policy

## Scope

This policy covers the code in this repository:

- The operator and its manager process.
- The CRDs in the `valkey.ostendorf.cloud` API group.
- The RBAC the operator needs.

It does not cover Valkey itself, Kubernetes, cert-manager or the Prometheus operator.
Report a flaw in one of those to its own project.

## Supported versions

The project is at 0.x and has no LTS branches.
Only the latest 0.x release gets security fixes.
The API is `v1alpha1` and may change between 0.x releases.

## Reporting a vulnerability

The preferred channel is a private GitHub security advisory.
Use the "Report a vulnerability" button under this repository's Security tab, where enabled.

When private reporting is unavailable or unsuitable, report to `security@ostendorf.cloud`.
Start the subject with "Security", because the same mailbox receives conduct reports.

Do not open a public issue for a vulnerability that is not yet patched.

## What to expect

- An acknowledgement within 7 days.
- The fix is prepared in a private advisory or on a private branch.
- No public issue opened before a fix is available.
- Credit in the fix's changelog entry once resolved, if you want to be credited.
