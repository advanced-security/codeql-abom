# Checkout keeps its credential in an uploaded artifact

## Overview

An artifact upload can expose a checkout's persisted credential when it includes
the checkout's `.git` directory. This query reports an upload following a
checkout in the same job when the checkout has not disabled credential
persistence and a statically recognizable upload path includes the checkout's
`.git` directory or files within it. It reports:
`The uploaded artifact can contain persisted checkout credentials.`

The query recognizes literal workspace-relative paths and trailing `/**`
patterns. It does not verify whether the upload action version includes hidden
files or whether a later step removes the credential. Other glob patterns,
dynamic paths and expressions are not resolved.

## Recommendation

Set `persist-credentials: false` on the checkout, or upload only the build
output rather than the workspace. Excluding `.git` from the artifact also
prevents it from being uploaded.

## Example

The following upload selects the checkout with persisted credentials:

```yaml
steps:
  - uses: actions/checkout@v4
  - uses: actions/upload-artifact@1746f4ab65b179e0ea60a494b83293b640dd5bba
    with:
      path: .
```

Upload only the build output to avoid including the checkout:

```yaml
steps:
  - uses: actions/checkout@v4
  - uses: actions/upload-artifact@v4
    with:
      path: dist
```

## References

- [actions/checkout](https://github.com/actions/checkout)
- [actions/upload-artifact](https://github.com/actions/upload-artifact)
- [CWE-522: Insufficiently Protected Credentials](https://cwe.mitre.org/data/definitions/522.html)
