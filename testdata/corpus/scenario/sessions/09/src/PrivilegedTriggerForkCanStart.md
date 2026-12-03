# Privileged trigger a fork can start

## Overview

This query reports each `pull_request_target` or `workflow_run` trigger.
These events run in the base repository's privileged context and can be
started by activity originating from a fork. Review how the workflow handles
pull request content: executing or trusting it can expose the token or secrets.
The message is: `A privileged workflow trigger can be started by a fork.`

The query reports these events regardless of filters, permissions, or job
conditions; it does not determine whether untrusted content is actually used.

## Recommendation

Use `pull_request` where the workflow needs no secrets. Keep anything that
reads pull request content away from the token and secrets, and review
privileged `workflow_run` workflows before consuming artifacts or other
untrusted content.

## Example

This workflow uses the privileged `pull_request_target` event:

```yaml
on:
  pull_request_target:
```

Use `pull_request` when secrets are not needed:

```yaml
on:
  push:
  pull_request:
```

## References

- [GitHub Actions events that trigger workflows](https://docs.github.com/en/actions/reference/workflows-and-actions/events-that-trigger-workflows)
- [Secure use of GitHub Actions](https://docs.github.com/en/actions/reference/security/secure-use)
- [CWE-284: Improper Access Control](https://cwe.mitre.org/data/definitions/284.html)
