/**
 * @name Container action referenced by a tag
 * @description A container action referenced by a tag can change when its publisher moves the tag.
 * @kind problem
 * @problem.severity recommendation
 * @security-severity 4.5
 * @precision very-high
 * @id acme/docker-image-by-tag
 * @tags security
 *       external/cwe/cwe-829
 */

import actions

from UsesStep step
where
  step.getCalleeNode().getValue().regexpMatch(
    "docker://[^@ \t\r\n]+:[a-zA-Z0-9_][a-zA-Z0-9_.-]*"
  )
select step.getCalleeNode(), "This container action uses a mutable image tag."
