# Checkout keeps its credential in an uploaded artifact

## Overview

A checkout normally leaves its credential in `.git/config`. Uploading the checkout with an artifact action that includes hidden files exposes that credential to anyone who can download the artifact. The query reports the upload step with the message: "Artifact may expose the persisted checkout credential."

## Recommendation

Set `persist-credentials: false` on the checkout, or upload only the build output rather than the workspace.

## Example

This upload includes hidden files by default in v4.3.2:

```yaml
steps:
  - uses: actions/checkout@v4
  - uses: actions/upload-artifact@v4.3.2
    with:
      path: .
```

Disable persisted credentials, or use a current release that excludes hidden files by default:

```yaml
steps:
  - uses: actions/checkout@v4
    with:
      persist-credentials: false
  - uses: actions/upload-artifact@v4.3.2
    with:
      path: .
```

```yaml
steps:
  - uses: actions/checkout@v4
  - uses: actions/upload-artifact@v4
    with:
      path: .
```

## References

- [actions/checkout](https://github.com/actions/checkout)
- [actions/upload-artifact: Uploading hidden files](https://github.com/actions/upload-artifact#uploading-hidden-files)
