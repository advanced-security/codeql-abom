/**
 * @name Workflow or job grants write-all
 * @description Granting all write permissions allows the token to modify repository resources.
 * @kind problem
 * @problem.severity warning
 * @security-severity 5.0
 * @precision very-high
 * @id acme/write-all-permissions
 * @tags security
 *       external/cwe/cwe-250
 */

import actions

from Permissions permissions, ScalarValue value
where
  (permissions = any(Workflow workflow).getPermissions() or
    permissions = any(Job job).getPermissions()) and
  value = permissions.getAChildNode() and
  value.getValue() = "write-all"
select value, "Workflow or job grants write-all permissions."
