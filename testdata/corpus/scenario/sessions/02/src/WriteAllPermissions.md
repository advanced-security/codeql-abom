# Workflow or job grants write-all

## Overview

Reports `permissions: write-all` at workflow or job level as "Permissions grant write access to all available scopes." This grants the token broad write access, potentially including repository contents, packages, and deployments.

## Recommendation

Replace `write-all` with only the permissions needed, such as `contents: read`. Set permissions at the job level when different jobs need different access.

## Example

Non-compliant:

```yaml
jobs:
  test:
    permissions: write-all
    runs-on: ubuntu-latest
    steps:
      - run: echo test
```

Compliant:

```yaml
jobs:
  package:
    runs-on: ubuntu-latest
    permissions:
      contents: read
    steps:
      - run: echo package
```

## References

- [GitHub Actions workflow permissions](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#permissions)
