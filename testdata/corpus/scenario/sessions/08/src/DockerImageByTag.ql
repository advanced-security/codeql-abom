/**
 * @name Container action referenced by a tag
 * @description Container actions referenced by a tag can change when the tag is moved.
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
where step.getCalleeNode().getValue().regexpMatch("docker://[^@${} \t\r\n]+")
select step.getCalleeNode(), "Pin this container action to an image digest."
