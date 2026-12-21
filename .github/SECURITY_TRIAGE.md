# Security Triage Guide

## Required security checks

Configure branch protection for `main` (and `master` if used) to require the
checks produced by the pull-request workflows:

- CodeQL analysis (`Analyze (go)` in the current workflow matrix)
- Secret scanning (`Gitleaks`)

Select the exact check names shown on a recent pull request. A workflow title
and its job's check name are not necessarily identical.

`govulncheck / Scan dependencies and code` currently runs weekly and through
`workflow_dispatch`, not on pull requests. Review its scheduled results, and
restore a `pull_request` trigger in the workflow before making it a required
PR check. Otherwise branch protection can wait indefinitely for a check that
no pull-request event schedules.

## Alert triage process

1. Confirm reproducibility and affected versions.
2. Assign severity:
   - **Critical**: remote code execution, auth bypass, or active exploitation.
   - **High**: significant confidentiality/integrity/availability impact.
   - **Medium**: constrained impact requiring unusual preconditions.
   - **Low**: minor impact or hard-to-exploit weakness.
3. Open or link a tracking issue/PR.
4. Apply fix and backport if needed.
5. Close alerts with rationale.

## Target response times

- **Critical**: same day
- **High**: within 3 days
- **Medium**: within 14 days
- **Low**: next normal maintenance cycle
