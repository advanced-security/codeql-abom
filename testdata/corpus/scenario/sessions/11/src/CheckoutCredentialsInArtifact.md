# Checkout keeps its credential in an uploaded artifact

## Overview

A checkout normally leaves its credential in `.git/config`. The query reports uploads whose path includes the checkout, rather than only a build directory such as `dist`, and whose action release includes hidden files. Each line in a multiline path is considered separately. The reported message is: "Artifact may expose the persisted checkout credential."

## Recommendation

Upload only build output, such as `dist`, rather than the checkout. Alternatively, set `persist-credentials: false` on the checkout. Current upload-artifact v4 excludes hidden files unless `include-hidden-files: true`; v4.3.2 includes them by default.

## Example

These uploads include the checkout and its hidden files:

```yaml
steps:
  - uses: actions/checkout@v4
  - name: Upload artifact
    uses: actions/upload-artifact@1746f4ab65b179e0ea60a494b83293b640dd5bba # v4.3.2
    with:
      name: file
      path: .
```

```yaml
steps:
  - uses: actions/checkout@v4
  - uses: actions/upload-artifact@v4
    with:
      name: workspace
      path: .
      include-hidden-files: true
```

Uploading only build output does not upload the checkout's `.git` directory:

```yaml
jobs:
  check:
    runs-on: ubuntu-latest
    steps:
      - run: echo check
  publish:
    needs: check
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@a1b2c3d4e5f60718293a4b5c6d7e8f9012345678
      - uses: actions/upload-artifact@v4
        with:
          path: dist
```

## References

- [actions/checkout](https://github.com/actions/checkout)
- [actions/upload-artifact: Uploading hidden files](https://github.com/actions/upload-artifact#uploading-hidden-files)
