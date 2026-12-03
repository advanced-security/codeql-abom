/**
 * @name Reusable workflow call passes secrets: inherit
 * @description Reusable workflow calls that inherit secrets expose every available secret to the called workflow.
 * @kind problem
 * @problem.severity recommendation
 * @security-severity 4.0
 * @precision very-high
 * @id acme/secrets-inherit
 * @tags security
 *       external/cwe/cwe-200
 */

import actions
import codeql.actions.ast.internal.Ast
import codeql.actions.ast.internal.Yaml

from ExternalJob job, ScalarValue value
where
  job.(JobImpl).getNode().(YamlMapping).lookup("secrets") =
    value.(ScalarValueImpl).getNode() and
  value.getValue() = "inherit"
select value, "Reusable workflow call passes all available secrets using inherit."
