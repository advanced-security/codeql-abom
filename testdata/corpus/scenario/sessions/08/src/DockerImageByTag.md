# Container action referenced by a tag

## Overview

A `docker://` step that identifies an image by tag can run different code if
the publisher moves the tag. The query checks workflow and composite-action
steps with an explicit image tag, but not untagged images or job containers.
References that also specify a digest are not reported. It reports:
`This container action uses a mutable image tag.`

## Recommendation

Name the image by its sha256 digest.

## Example

A tag can be moved to a different image:

```yaml
steps:
  - uses: docker://alpine:3.20
```

Pin the image to its SHA-256 digest instead:

```yaml
steps:
  - uses: docker://alpine@sha256:4bcff63911fcb4448bd4fdacec207030997caf25e9bea4045fa6c8c44de311d1
```

## References

- [GitHub Actions: Docker container actions](https://docs.github.com/en/actions/reference/workflows-and-actions/workflow-syntax#jobsjob_idstepsuses)
- [Docker: Pull an image by digest](https://docs.docker.com/reference/cli/docker/image/pull/#pull-an-image-by-digest-immutable-identifier)
- [CWE-829: Inclusion of Functionality from Untrusted Control Sphere](https://cwe.mitre.org/data/definitions/829.html)
