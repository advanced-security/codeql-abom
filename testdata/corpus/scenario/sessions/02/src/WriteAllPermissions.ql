/**
 * @name Workflow or job grants write-all
 * @description Granting all available token permissions gives workflow steps broad write access.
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
  value.getLocation() = permissions.getLocation() and
  value.getValue() = "write-all"
select value, "Permissions grant write access to all available scopes."
