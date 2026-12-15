# Privileged trigger a fork can start

## Overview

This query reports each `pull_request_target` or `workflow_run` trigger. A fork can cause these events, and the resulting workflow can access the base repository's token and secrets. Review how it handles pull request content, even when event filters or permissions are configured. The result message is: "Privileged workflow trigger can be caused by a fork."

## Recommendation

Use `pull_request` where the workflow needs no secrets. Keep anything that reads pull request content away from the token and secrets, and review any privileged workflow that must retain these triggers.

## Example

This trigger runs in the base repository's privileged context:

```yaml
on:
  pull_request_target:
```

Use unprivileged pull request and push triggers when secrets are not needed:

```yaml
on:
  push:
  pull_request:
```

## References

- [GitHub: Events that trigger workflows](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows)
- [GitHub: Secure use of GitHub Actions](https://docs.github.com/en/actions/reference/security/secure-use)
