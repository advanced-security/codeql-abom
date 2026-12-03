# Workflow or job grants write-all

## Overview

This query reports workflow- or job-level `permissions: write-all`. It grants
the `GITHUB_TOKEN` write access to all available permissions, potentially
allowing steps to modify repository contents, packages, and deployments. The
query reports: `Workflow or job grants write-all permissions.`

## Recommendation

Name only the permissions the workflow or job needs, such as `contents: read`.
Use job-level permissions to limit each job independently.

## Example

This job grants every available permission:

```yaml
jobs:
  test:
    permissions: write-all
    runs-on: ubuntu-latest
    steps:
      - run: echo test
```

Grant only the access the job needs instead:

```yaml
jobs:
  package:
    needs: build
    runs-on: ubuntu-latest
    permissions:
      contents: read
    steps:
      - run: echo package
```

## References

- [GitHub Actions workflow permissions](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#permissions)
- [CWE-250: Execution with Unnecessary Privileges](https://cwe.mitre.org/data/definitions/250.html)
