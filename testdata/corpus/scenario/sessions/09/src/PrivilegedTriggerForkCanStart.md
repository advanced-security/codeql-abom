# Privileged trigger a fork can start

## Overview

Reports "This privileged trigger can be caused by a fork; review how the workflow handles pull request content." on each `pull_request_target` or `workflow_run` event. These workflows can access the base repository's token and secrets even when a fork can cause them to run. Events are reported regardless of filters, permissions, or job conditions; an alert does not establish that the workflow is vulnerable or that a fork can actually trigger it.

## Recommendation

Use `pull_request` where the workflow needs no secrets. Keep anything that reads the pull request's content away from the token and secrets, and review privileged workflows and artifacts from untrusted runs.

## Example

A privileged pull request trigger needs review:

```yaml
on:
  pull_request_target:
```

Use unprivileged pull request events when secrets are not needed:

```yaml
on:
  push:
  pull_request:
```

## References

- [GitHub Actions: secure use reference](https://docs.github.com/en/actions/reference/security/secure-use)
- [GitHub Actions: events that trigger workflows](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows)
- [CWE-284: Improper Access Control](https://cwe.mitre.org/data/definitions/284.html)
