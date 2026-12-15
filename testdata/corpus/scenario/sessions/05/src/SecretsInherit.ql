/**
 * @name Reusable workflow call passes secrets: inherit
 * @description Inheriting secrets passes every secret the caller can read to a reusable workflow.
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

from ExternalJobImpl job, ScalarValueImpl secrets
where
  secrets.getNode().eval() = job.getNode().lookup("secrets") and
  secrets.getValue() = "inherit"
select secrets, "Pass only the secrets this reusable workflow needs, by name."
